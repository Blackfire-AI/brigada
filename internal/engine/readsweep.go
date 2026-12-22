package engine

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// hardCapKinds are the job kinds the sweep's hard-cap round reads, in
// its order (§5.6); the read paths' due check walks the same list.
var hardCapKinds = []Kind{KindWork, KindFix, KindReview, KindForeman, KindPlanReview}

// statusSweepDueTx reports whether a store-wide sweep is due before a
// read path builds its view (§13): whether any round of sweepTx could
// act now. It reads, on the caller's read-only snapshot, the very
// columns the rounds act on and compares them as the rounds do, so a
// round that could fire trips it and a store with nothing to sweep
// leaves the read off the write lock. A sweep is due when:
//
//	(a) no sweep tick has committed yet, or the gap since the last one
//	    reads as a suspension (sweepGap): the suspension round, which
//	    restarts the deadlines instead of acting on them;
//	(b) the last committed tick is older than cfg.SweepInterval: the
//	    rounds with no single deadline column — the role requests, the
//	    wait_over links, the unsent messages, the no-pair, no-retro,
//	    busy-runner and cooling holds, the cooling bound, the land
//	    batches and the abandoned drain — are bounded to one sweep
//	    interval, as the idle engine's ticker already bounds them;
//	(c) a time deadline has passed in the store, matching the rounds'
//	    own WHERE clauses: a lease past its expiry (round 1), a live
//	    job past its own hard cap from last_leased (round 2), with
//	    a queue TTL a queued job of an unpaused scope past it (round
//	    3), a live attach hold past its expiry (round 4), a ready
//	    agent's runner unseen past the stale window (round 5);
//	(d) a live release's current job ended without a completion, in a
//	    phase sweepEndedReleasesTx settles (round 7), or a green release
//	    waits for the gate (round 8).
//
// A skipped sweep records no tick — only a committed sweep does
// (commitStagedSweep) — so a suspension's gap stays open for the next
// sweep to detect, whichever call runs it.
func (e *Engine) statusSweepDueTx(tx *sql.Tx, now time.Time) (bool, error) {
	e.sweepMu.Lock()
	last := e.lastSweep
	e.sweepMu.Unlock()
	if last.IsZero() {
		return true, nil // (a): no committed tick to measure from
	}
	if _, suspended := e.sweepGap(now); suspended {
		return true, nil // (a): the suspension round
	}
	if now.Sub(last) >= e.cfg.SweepInterval {
		return true, nil // (b): the rounds with no deadline column
	}
	nowStr := fmtTime(now)
	exists := func(what, query string, args ...any) (bool, error) {
		var hit bool
		if err := tx.QueryRow("SELECT EXISTS ("+query+")", args...).Scan(&hit); err != nil {
			return false, fmt.Errorf("check the sweep's %s: %w", what, err)
		}
		return hit, nil
	}
	// (c), round 1: a lapsed lease.
	if hit, err := exists("expired leases", `SELECT 1 FROM jobs
		WHERE status IN ('leased', 'running') AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?`, nowStr); err != nil || hit {
		return hit, err
	}
	// (c), round 2: a live job past its hard cap, read as the round does.
	for _, kind := range hardCapKinds {
		capped, err := e.hardCappedTx(tx, kind, now)
		if err != nil {
			return false, fmt.Errorf("check the sweep's hard caps: %w", err)
		}
		if len(capped) > 0 {
			return true, nil
		}
	}
	// (c), round 3: a queued job of an unpaused scope past the queue TTL.
	if e.cfg.QueueTTL > 0 {
		if hit, err := exists("queue TTL", `SELECT 1 FROM jobs
			WHERE status = 'queued' AND queued_at IS NOT NULL
			AND max(queued_at, COALESCE(cap_held_at, queued_at), COALESCE(not_before, queued_at)) <= ?
			AND `+notPausedSQL("jobs"), fmtTime(now.Add(-e.cfg.QueueTTL))); err != nil || hit {
			return hit, err
		}
	}
	// (c), round 4: a live attach hold past its expiry.
	if hit, err := exists("expired attach holds", `SELECT 1 FROM attach_holds
		WHERE state = 'live' AND expires_at <= ?`, nowStr); err != nil || hit {
		return hit, err
	}
	// (c), round 5: a ready agent whose runner went unseen past the
	// stale window, as sweepStaleRunnersTx reads it.
	if hit, err := exists("stale runners", `SELECT 1 FROM agents a JOIN runners r ON r.id = a.runner_id
		WHERE a.health = 'ready' AND r.last_seen_at IS NOT NULL AND r.last_seen_at <= ?`,
		fmtTime(now.Add(-e.cfg.RunnerStale))); err != nil || hit {
		return hit, err
	}
	// (d), round 7: a release whose phase's job ended without a completion.
	if hit, err := exists("ended release jobs", endedReleaseJobsSQL()); err != nil || hit {
		return hit, err
	}
	// (d), round 8: a green release the gate has not acted on.
	return exists("green releases", "SELECT 1 "+releaseUngatedSQL)
}

// sweepIfDue runs the store-wide sweep for a read path only when
// statusSweepDueTx says one is due: the check reads a deferred,
// read-only snapshot, and only a due sweep opens a write transaction —
// its own short one, finished on a context of its own under the bounded
// busy retry within writeDeadline, as Job's is, so a reader that gives
// up mid-sweep never rolls it back and a lock a heavier writer held is
// ridden out instead of failing the read.
func (e *Engine) sweepIfDue(ctx context.Context) error {
	var due bool
	if err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		due, err = e.statusSweepDueTx(tx, e.cfg.Now())
		return err
	}); err != nil {
		return err
	}
	if !due {
		return nil
	}
	return retryBusyTx(ctx, writeDeadline, func(ctx context.Context) error {
		return e.store.Update(ctx, func(tx *sql.Tx) error {
			if _, err := e.sweepTx(tx, e.cfg.Now()); err != nil {
				return err
			}
			return e.faultBusy()
		})
	})
}

// sweptView is a read path's transaction (§13): the sweep when one is
// due (sweepIfDue), then fn on a deferred, read-only snapshot of the
// store, so the read itself never holds the write lock however long it
// takes to build its view. fn must only read.
func (e *Engine) sweptView(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := e.sweepIfDue(ctx); err != nil {
		return err
	}
	return e.store.View(ctx, fn)
}
