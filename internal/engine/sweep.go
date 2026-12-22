package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SweepReport names the jobs the sweep dealt with, so a caller (and a
// test) can tell an expiry that opens a revive window from a failure.
type SweepReport struct {
	Expired       []int64 // leases that lapsed; back to queued, keeping their lease ids
	HardCapped    []int64 // live jobs failed past their hard cap
	QueueTimedOut []int64 // queued jobs that waited past the queue TTL without a lease
}

// Sweep runs the engine's maintenance pass by hand. Every engine call
// that writes runs it first, but for the retries of a lease or events
// long poll, which sweep only when a lease lapsed or an event is pending
// (§12.2, §12.3); the read paths (status, history and the other reads,
// sweptView) sweep only when statusSweepDueTx says a sweep is due, in a
// short write of their own, and read a read-only snapshot; the exported form is for tests and for an idle engine
// keeping the store honest without leasing anything (§13). The exported
// form alone, the lifecycle tick's, also wakes the foremen whose usage
// limit or spent wake budget ended (resumeForemen), and starts the due CI
// reads of the releases in ci_wait (pollReleaseCI). A configured
// retention (§9) rides along: the sweep prunes what aged out of its
// window, messages and artifacts, leaving the event log whole.
func (e *Engine) Sweep(ctx context.Context) (SweepReport, error) {
	var rep SweepReport
	// A sweep that began is finished on a context of its own, like a
	// heartbeat: a caller that gives up mid-sweep must not roll the
	// transaction back under its statements' feet, and the bounded busy
	// retry rides out a store whose write lock a heavier writer held past
	// the busy timeout. The maintenance transaction is its own retry
	// unit: the prune below retries apart from it (Prune), so a prune
	// refused busy never re-runs a maintenance pass that already
	// committed.
	err := retryBusyTx(ctx, writeDeadline, func(ctx context.Context) error {
		// A retried sweep starts clean: the failed attempt rolled back,
		// its report with it, so only the committed attempt's report
		// returns.
		rep = SweepReport{}
		return e.store.Update(ctx, func(tx *sql.Tx) error {
			var err error
			rep, err = e.sweepTx(tx, e.cfg.Now())
			if err != nil {
				return err
			}
			return e.faultBusy()
		})
	})
	if err != nil {
		return SweepReport{}, fmt.Errorf("sweep: %w", err)
	}
	// The foreman's resume round (§4.3, §4.4) runs in a transaction of its
	// own and returns no error.
	e.resumeForemen(ctx)
	// The CI wait's round (§7.1) starts the reads that are due and does
	// not wait for them: a slow forge holds up no sweep.
	e.pollReleaseCI(ctx)
	if e.cfg.Retention > 0 {
		if _, err := e.Prune(ctx, e.cfg.Now().Add(-e.cfg.Retention)); err != nil {
			return rep, fmt.Errorf("sweep: %w", err)
		}
	}
	return rep, nil
}

// sweepTx is the maintenance pass, in eight rounds:
//
//  1. an expired lease goes back to queued keeping its lease id, so its
//     holder can still revive or complete it — only a re-lease, which
//     stamps a fresh id, locks them out (§12.3); its queue-TTL clock
//     restarts at the requeue (§8.1). A release's after job is the
//     exception: it ends, and its release settles with the result
//     unknown (§7.1, endAfterReleaseJobTx);
//  2. a live job past its own hard cap (jobHardCap: its kind's, and for
//     a work or fix job the setup and the check its lease carried on
//     top) from last_leased — the
//     current lease, so a job that lost a lease and was requeued runs
//     its next lease with the whole cap again — fails with
//     the cap named in the error (§5.6); a job with a task parks the task
//     at needs_foreman with a task_failed event naming the cap, and the
//     foreman is woken (needsForemanTx does both);
//  3. a queued job nobody leased within the queue TTL fails, so it
//     cannot wedge its key — unless a runner keeps finding it held by a
//     full cap layer, which restarts the clock (§8.1); a job with a task
//     parks the task at needs_foreman with a task_failed event naming the
//     TTL, and the foreman is woken, as in round 2; a job of a paused
//     scope is never read by it (§8.3), and its lift shifts the clock;
//  4. an expired attach hold returns its delivered events to pending
//     uncounted, revokes its token, and re-evaluates the wake (§4.2
//     item 1);
//  5. the agents of a runner unseen past the stale window are marked
//     broken("runner stale") (§8 "Health");
//  6. the engine's own drain pause that stood 5 minutes with no job
//     leased or running is found abandoned (§8.3, sweepAbandonedDrainTx);
//  7. a live release whose phase's job ended without a completion —
//     cancelled, failed by round 3 or out of lease attempts — settles as
//     error, or, past its push, as released with the after_release result
//     unknown (§7.1, sweepEndedReleasesTx). It runs after round 3, so one
//     sweep does both;
//  8. a release whose CI is green and on which the gate has not acted, as
//     an older build left it, goes through the gate (§7.1,
//     sweepUngatedReleasesTx).
//
// Leased wall time is banked wherever a lease ends: expiry at the
// expiry itself, a cap at the cap moment, never past them.
func (e *Engine) sweepTx(tx *sql.Tx, now time.Time) (SweepReport, error) {
	return e.sweepPolledTx(tx, now, 0)
}

// suspensionFactor is how many sweep intervals a gap between two sweep
// ticks must exceed to count as a suspension (§13): the wall clock
// jumped minutes or hours in one gap, so the host slept — "far larger
// than the tick interval", as one number.
const suspensionFactor = 4

// suspensionGap is the gap the sweep reads as a suspension (§13): a few
// sweep intervals. Tests drive the injected clock past it to play a host
// sleep, and short of it to play a wakeful engine's deadlines.
func suspensionGap(interval time.Duration) time.Duration {
	return suspensionFactor * interval
}

// sweepGap reads the wall-clock gap from the previous sweep tick (§13)
// without recording this one. The first tick has no gap to measure.
func (e *Engine) sweepGap(now time.Time) (gap time.Duration, suspended bool) {
	e.sweepMu.Lock()
	defer e.sweepMu.Unlock()
	if e.lastSweep.IsZero() {
		return 0, false
	}
	gap = now.Sub(e.lastSweep)
	return gap, gap > suspensionGap(e.cfg.SweepInterval)
}

// stageSweep stages now as the sweep tick of tx, the transaction running
// the sweep: the tick is measured but not yet real, for the transaction
// may still roll back. sweepGap keeps reading the last committed tick
// until the commit lands.
func (e *Engine) stageSweep(tx *sql.Tx, now time.Time) {
	e.sweepMu.Lock()
	e.stagedTx, e.stagedSweep = tx, now
	e.sweepMu.Unlock()
}

// lockSweepTx takes the write transactions' serialization (sweepTxSem)
// for ctx's caller, giving up with the context instead of waiting
// without bound: the call's own deadline still bounds its whole wait.
func (e *Engine) lockSweepTx(ctx context.Context) error {
	select {
	case e.sweepTxSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unlockSweepTx returns the write transactions' serialization.
func (e *Engine) unlockSweepTx() {
	<-e.sweepTxSem
}

// commitStagedSweep records the tick tx staged, when the staging is still
// its: the commit is what makes a sweep's work — its tick included —
// real. The whole check-and-record sits under one hold of sweepMu, and
// the write transactions themselves serialize through their settlement
// (mirroredStore.Update holds sweepTxSem over the transaction and its
// settlement), so no later sweep's tick can slip between the commit and
// this recording and be lost to it, and no older tick can overwrite a
// newer one: each committed tick lands in order, and a sweep that rolls
// back — busy at COMMIT, an error in the caller's own later steps of the
// same transaction — does not consume the gap. The retry still sees the
// pre-sleep jump and re-detects the suspension. A nil tx (the begin
// itself failed) staged nothing.
func (e *Engine) commitStagedSweep(tx *sql.Tx) {
	if tx == nil {
		return
	}
	e.sweepMu.Lock()
	defer e.sweepMu.Unlock()
	if e.stagedTx != tx {
		return
	}
	e.lastSweep = e.stagedSweep
	e.stagedTx, e.stagedSweep = nil, time.Time{}
}

// dropStagedSweep drops the tick tx staged: the transaction rolled back,
// so its sweep never happened and the gap it measured is still open for
// the retry to read.
func (e *Engine) dropStagedSweep(tx *sql.Tx) {
	e.sweepMu.Lock()
	if e.stagedTx == tx {
		e.stagedTx, e.stagedSweep = nil, time.Time{}
	}
	e.sweepMu.Unlock()
}

// restartDeadlinesTx restarts the wall-clock deadlines the sweep acts on
// (§13): after a suspension the engine's own wall clock jumped, so a
// deadline that lapsed during the gap means nothing about the runner or
// the client — they slept too. Each deadline moves to now plus its
// window (or past the gap), and no expiry, stale, attach-expiry, hard-cap
// or queue-TTL event is written for the gap. gap is how far the wall
// clock jumped between the sweep ticks, the best measure of the sleep.
func (e *Engine) restartDeadlinesTx(tx *sql.Tx, now time.Time, gap time.Duration) error {
	nowStr := fmtTime(now)
	leaseExpiry := fmtTime(now.Add(e.cfg.LeaseTTL))
	// Live leases: the runner slept with the engine, so its lease is
	// restarted, not requeued (§13). The lease-scoped foreman token moves
	// with the lease.
	if _, err := tx.Exec(`UPDATE jobs SET lease_expires_at = ?, updated_at = ?
		WHERE status IN ('leased', 'running') AND lease_expires_at IS NOT NULL`,
		leaseExpiry, nowStr); err != nil {
		return fmt.Errorf("restart the lease deadlines: %w", err)
	}
	if _, err := tx.Exec(`UPDATE lease_tokens SET expires_at = ?
		WHERE job_id IN (SELECT id FROM jobs WHERE status IN ('leased', 'running') AND lease_expires_at IS NOT NULL)`,
		leaseExpiry); err != nil {
		return fmt.Errorf("restart the lease-token deadlines: %w", err)
	}
	// The hard-cap round reads every non-terminal job with last_leased
	// set — a live lease — so the cap clock must shift past the gap for
	// that set, or the first wakeful tick (or the holder's first
	// heartbeat) would hard-cap a job the sleep never ran (§5.6). first_leased shifts with it so the job's first lease also
	// stays past the sleep; last_leased's NULL stays NULL (a queued job
	// has no lease running, and its cap starts at its next lease).
	rows, err := tx.Query(`SELECT id, first_leased, last_leased
		FROM jobs WHERE status IN ('queued', 'leased', 'running') AND first_leased IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("read the hard-cap clocks to restart them: %w", err)
	}
	type clockShift struct {
		id    int64
		first string
		last  sql.NullString
	}
	var shifts []clockShift
	for rows.Next() {
		var s clockShift
		if err := rows.Scan(&s.id, &s.first, &s.last); err != nil {
			rows.Close()
			return fmt.Errorf("read the hard-cap clocks to restart them: %w", err)
		}
		shifts = append(shifts, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read the hard-cap clocks to restart them: %w", err)
	}
	rows.Close()
	for _, s := range shifts {
		first := s.first
		if t, err := parseTime(first); err == nil {
			first = fmtTime(t.Add(gap))
		}
		var last any
		if s.last.Valid {
			if t, err := parseTime(s.last.String); err == nil {
				last = fmtTime(t.Add(gap))
			} else {
				last = s.last.String
			}
		}
		if _, err := tx.Exec(`UPDATE jobs SET first_leased = ?, last_leased = ? WHERE id = ?`,
			first, last, s.id); err != nil {
			return fmt.Errorf("restart the hard-cap and accrual clocks of job %d: %w", s.id, err)
		}
	}
	// Queued jobs: the wait during the gap was not a wait at all (§8.1).
	if err := restartQueueClocksTx(tx, now); err != nil {
		return err
	}
	// Attach holds: a terminal that slept with the engine keeps its hold,
	// and its hold-scoped token moves with it.
	holdExpiry := fmtTime(now.Add(attachHoldTTL))
	if _, err := tx.Exec(`UPDATE attach_holds SET expires_at = ? WHERE state = 'live'`, holdExpiry); err != nil {
		return fmt.Errorf("restart the attach-hold deadlines: %w", err)
	}
	if _, err := tx.Exec(`UPDATE hold_tokens SET expires_at = ?
		WHERE hold_id IN (SELECT id FROM attach_holds WHERE state = 'live')`, holdExpiry); err != nil {
		return fmt.Errorf("restart the hold-token deadlines: %w", err)
	}
	// Runners: a missing heartbeat while the engine slept proves nothing
	// (§8 "Health"), so the stale window restarts from now.
	if _, err := tx.Exec(`UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, nowStr); err != nil {
		return fmt.Errorf("restart the runner-stale clocks: %w", err)
	}
	return shiftReleaseCIWaitsTx(tx, now, gap)
}

// restartQueueClocksTx restarts the queue-TTL clocks of waiting jobs
// (§8.1): queued_at and the hold stamp cap_held_at together, and a
// cooling hold's bound clock too. The wait before the restart was not a
// wait at all — only a running engine leases jobs out — whether the
// engine slept through a suspension's gap (§13) or was down before this,
// its first sweep.
func restartQueueClocksTx(tx *sql.Tx, now time.Time) error {
	nowStr := fmtTime(now)
	if _, err := tx.Exec(`UPDATE jobs SET queued_at = ?, cap_held_at = ?, updated_at = ?
		WHERE status = 'queued'`, nowStr, nowStr, nowStr); err != nil {
		return fmt.Errorf("restart the queue-TTL clocks: %w", err)
	}
	if _, err := tx.Exec(`UPDATE jobs SET cooling_since = ?
		WHERE status = 'queued' AND cooling_since IS NOT NULL`, nowStr); err != nil {
		return fmt.Errorf("restart the cooling-wait clocks: %w", err)
	}
	return nil
}

// firstSweepTick reports whether this engine has committed no sweep tick
// yet: the sweep about to run is its start-up one (§13).
func (e *Engine) firstSweepTick() bool {
	e.sweepMu.Lock()
	defer e.sweepMu.Unlock()
	return e.lastSweep.IsZero()
}

// sweepPolledTx is sweepTx run for a lease poll by runner polling (0 for
// any other call): a runner asking for work has a free slot, which the
// busy-runner rule of the queue TTL takes into account.
func (e *Engine) sweepPolledTx(tx *sql.Tx, now time.Time, polling int64) (rep SweepReport, err error) {
	nowStr := fmtTime(now)

	// Stage the tick, and let the commit record it: a sweep that rolls
	// back after this point — busy at COMMIT, an error in the caller's
	// later steps of the same transaction — must not consume the
	// suspension gap, so the retry still sees the pre-sleep jump and
	// re-detects the suspension (§13). Every sweepTx/sweepPolledTx caller
	// shares this: the staging settles with the transaction it rode in
	// (mirroredStore.Update).
	e.stageSweep(tx, now)

	// A suspension (§13): the wall clock jumped far past the sweep
	// interval between ticks, so the engine itself slept. Deadlines are
	// restarted from now instead of acted on, and one event records the
	// detection.
	if gap, suspended := e.sweepGap(now); suspended {
		if err := e.restartDeadlinesTx(tx, now, gap); err != nil {
			return rep, err
		}
		if _, err := appendEventTx(tx, evEngineSuspended, 0, 0, 0,
			eventPayload{SuspendedFor: int64(gap / time.Second)}, now); err != nil {
			return rep, err
		}
		return rep, nil
	}

	// The start-up sweep (§13): a crash, a reboot or a stop without a
	// drain left jobs waiting, and this engine has no earlier tick to
	// measure the downtime from, so the suspension rule above cannot see
	// it. The queue clocks begin again from now, as after a suspension;
	// leases and runner sightings stay as they are, so an expired lease
	// is requeued below and a runner unseen past the stale window found.
	if e.firstSweepTick() {
		if err := restartQueueClocksTx(tx, now); err != nil {
			return rep, err
		}
	}

	// Any link whose awaited task ended by a path that wrote no wait_over
	// of its own gets it here (§6.1).
	if err := e.waitOverTx(tx, 0, now); err != nil {
		return rep, err
	}

	rows, err := tx.Query(`SELECT id, COALESCE(project_id, 0), COALESCE(task_id, 0), kind, COALESCE(lease_id, ''),
		COALESCE(last_leased, ''), COALESCE(lease_expires_at, '')
		FROM jobs
		WHERE status IN ('leased', 'running') AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?`, nowStr)
	if err != nil {
		return rep, fmt.Errorf("sweep expired leases: %w", err)
	}
	type lapsed struct {
		id            int64
		project, task int64
		kind          Kind
		lease         string
		last, expires string
	}
	var lapsedAll []lapsed
	for rows.Next() {
		var x lapsed
		if err := rows.Scan(&x.id, &x.project, &x.task, &x.kind, &x.lease, &x.last, &x.expires); err != nil {
			rows.Close()
			return rep, fmt.Errorf("sweep expired leases: %w", err)
		}
		lapsedAll = append(lapsedAll, x)
	}
	if err := rows.Err(); err != nil {
		return rep, fmt.Errorf("sweep expired leases: %w", err)
	}
	rows.Close()
	for _, x := range lapsedAll {
		if x.kind == KindRelease {
			// An after_release job never goes back to the queue (§7.1): its
			// command may have run.
			job, err := loadJobTx(tx, x.id)
			if err != nil {
				return rep, err
			}
			expired, err := parseTime(x.expires)
			if err != nil {
				expired = now
			}
			if ended, err := e.endAfterReleaseJobTx(tx, job, "the lease expired", expired, now); err != nil {
				return rep, err
			} else if ended {
				continue
			}
		}
		if err := markReleasePushLeaseEndedTx(tx, x.id); err != nil {
			return rep, err
		}
		if x.kind == KindForeman {
			job, err := loadJobTx(tx, x.id)
			if err != nil {
				return rep, err
			}
			if err := requeueForemanTurnTx(tx, job, now); err != nil {
				return rep, err
			}
		}
		var accrue int64
		ended := now
		if expired, err := parseTime(x.expires); err == nil {
			accrue = accrualFrom(x.last, expired)
			ended = expired
		}
		// The expiry, not this sweep, ended the lease.
		if err := jobLeaseEndedTx(tx, x.id, ended); err != nil {
			return rep, err
		}
		// The queue-TTL clock restarts at the requeue the sweep observes:
		// a leased job was being served, and the gap from the expiry to
		// now (a host sleep) is not queue wait, because only the engine
		// leases jobs out (§8.1). The lease id survives (see above).
		if _, err := tx.Exec(`UPDATE jobs SET status = 'queued', queued_at = ?, last_leased = NULL,
			lease_expires_at = NULL, leased_seconds = leased_seconds + ?, updated_at = ?
			WHERE id = ?`, nowStr, accrue, nowStr, x.id); err != nil {
			return rep, fmt.Errorf("requeue expired job %d: %w", x.id, err)
		}
		if x.kind == KindForeman {
			// A turn requeued after a harness switch opens a fresh session.
			if err := e.refreshQueuedForemanTurnsTx(tx, x.project, now); err != nil {
				return rep, err
			}
		}
		// The lapsed lease's foreman token is dead at its expiry; a
		// later revive may bring the lease back, but not the token —
		// the next lease of the job mints a fresh one (§12.1).
		if err := revokeLeaseTokensTx(tx, x.id); err != nil {
			return rep, err
		}
		if _, err := appendEventTx(tx, evLeaseRequeued, x.project, x.task, x.id,
			eventPayload{Lease: leasePrefix(x.lease)}, now); err != nil {
			return rep, err
		}
		rep.Expired = append(rep.Expired, x.id)
	}

	for _, kind := range hardCapKinds {
		cappedAll, err := e.hardCappedTx(tx, kind, now)
		if err != nil {
			return rep, fmt.Errorf("sweep hard caps: %w", err)
		}
		for _, x := range cappedAll {
			var accrue int64
			ended := now
			if last, err := parseTime(x.last); err == nil {
				// the cap, not its discovery, ends the lease
				ended = last.Add(x.cap.limit)
				accrue = accrualFrom(x.last, ended)
			}
			reason := capError(kind, x.cap)
			if err := failJobTx(tx, x.id, reason, accrue, ended, now); err != nil {
				return rep, err
			}
			if _, err := appendEventTx(tx, evJobHardCapped, x.project, x.task, x.id,
				eventPayload{Status: statusFailed, Reason: reason}, now); err != nil {
				return rep, err
			}
			if err := e.sweptForemanFinishedTx(tx, x.id, x.project, now); err != nil {
				return rep, err
			}
			if kind == KindPlanReview {
				// A plan review past its cap (§6.2) never gives a
				// verdict: the plan proceeds as approve would take it,
				// instead of waiting in reviewing with no live job.
				j, err := loadJobTx(tx, x.id)
				if err != nil {
					return rep, err
				}
				if err := e.planReviewUnrunnableTx(tx, x.project, planReviewOfJobTx(j), reason, now); err != nil {
					return rep, err
				}
			}
			if x.task != 0 {
				if err := e.needsForemanTx(tx, &jobRow{ID: x.id, ProjectID: x.project, TaskID: x.task},
					evTaskFailed, eventPayload{Reason: boundNote(reason)}, now); err != nil {
					return rep, err
				}
			}
			rep.HardCapped = append(rep.HardCapped, x.id)
		}
	}

	// A queued review no agent could ever take is flagged before the TTL
	// reads it, so the notification precedes the park.
	if err := flagUnservableReviewsTx(tx, e.cfg.Review.Family, now); err != nil {
		return rep, err
	}

	// A foreman turn whose harness/model pair no registered agent offers
	// waits for one to register, however long that takes; it is not an
	// unserved job the TTL may fail. It is stamped whether or not the TTL
	// is on, so the status always names the wait, and it runs before the
	// other holds so a hold the pair's registration made stale is lifted
	// before they read it. A pair whose agents are all broken is the next
	// call's hold; one that is merely busy or cooling is the later holds'.
	if err := e.holdNoPairTx(tx, now); err != nil {
		return rep, err
	}
	if err := e.holdBrokenTx(tx, now); err != nil {
		return rep, err
	}
	// A retro's job waits, held, while no registered runner advertises
	// retro (§14.3): it is no unserved job the TTL may fail either.
	if err := e.holdNoRetroTx(tx, now); err != nil {
		return rep, err
	}

	if e.cfg.QueueTTL > 0 {
		// A job whose every candidate runner is at capacity or draining
		// is waiting for a slot or for the drain to end, not unserved:
		// stamp it before the TTL reads it.
		if err := e.holdBusyRunnersTx(tx, now, polling); err != nil {
			return rep, err
		}
		// A job whose every qualifying agent is cooling waits for the
		// cooling to end. It runs after the runner rule: see holdCoolingTx
		// for which hold wins.
		if err := e.holdCoolingTx(tx, now); err != nil {
			return rep, err
		}
		// A cooling hold is bounded: the sweep parks a task job whose
		// reset lies beyond CoolingWait, and any job that has waited past
		// it, so a quota reset days away is a visible park, not a silent
		// hold (§8.1). It runs after the hold, so only a job still held
		// is read.
		if err := e.parkCoolingBoundTx(tx, now); err != nil {
			return rep, err
		}
		// The TTL is for jobs no runner can serve (§8.1); a job held only
		// by a full cap layer, or waiting for its cooling agent, waits as
		// long as it takes, so the clock counts from the later of
		// queued_at and the last hold. A job waiting out its own retry
		// backoff (§3, §5.1) is the same: not_before is a hold the
		// engine itself placed, so the clock counts from it too. A job of
		// a paused scope is not read at all (§8.3 "Clocks"): while the
		// pause lasts the TTL never fails or parks it, and the lift that
		// frees it shifts these three clocks by its held time
		// (shiftFreedJobsTx), so the time it was paused never elapses.
		rows, err := tx.Query(`SELECT id, COALESCE(project_id, 0), COALESCE(task_id, 0), kind, COALESCE(require_agent, 0) FROM jobs
			WHERE status = 'queued' AND queued_at IS NOT NULL
			AND max(queued_at, COALESCE(cap_held_at, queued_at), COALESCE(not_before, queued_at)) <= ?
			AND `+notPausedSQL("jobs"), fmtTime(now.Add(-e.cfg.QueueTTL)))
		if err != nil {
			return rep, fmt.Errorf("sweep queue TTL: %w", err)
		}
		type waiting struct {
			id            int64
			project, task int64
			kind          string
			requireAgent  int64
		}
		var waitingAll []waiting
		for rows.Next() {
			var x waiting
			if err := rows.Scan(&x.id, &x.project, &x.task, &x.kind, &x.requireAgent); err != nil {
				rows.Close()
				return rep, fmt.Errorf("sweep queue TTL: %w", err)
			}
			waitingAll = append(waitingAll, x)
		}
		if err := rows.Err(); err != nil {
			return rep, fmt.Errorf("sweep queue TTL: %w", err)
		}
		rows.Close()
		for _, x := range waitingAll {
			reason := fmt.Sprintf("queue TTL exceeded: no runner leased the job within %s", capText(e.cfg.QueueTTL))
			if x.requireAgent != 0 {
				// A pin on a broken agent has no end in sight, so it is not
				// held (a cooling one is, see holdCoolingTx); the park names
				// the pin and the state instead of blaming the runners. A pin
				// on an agent capped at exactly 0 is the same: it never
				// takes the job, so it is no candidate and holds nothing
				// (issue #195), and the park names the pin and the layer.
				var harness, model, account, health, why string
				err := tx.QueryRow("SELECT harness, model, account, health, health_reason FROM agents WHERE id = ?", x.requireAgent).
					Scan(&harness, &model, &account, &health, &why)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return rep, fmt.Errorf("read the pinned agent %d: %w", x.requireAgent, err)
				}
				state := ""
				if err == nil && health == "broken" {
					state = "broken"
					if why != "" {
						state += ": " + why
					}
				} else if err == nil {
					foreman, ferr := foremanAccountSetTx(tx, e.cfg.Caps, x.project)
					if ferr != nil {
						return rep, ferr
					}
					if layer := zeroCapLayer(e.cfg.Caps, foreman, Kind(x.kind), account, model); layer != "" {
						state = "capped at 0 at the " + layer + " layer"
					}
				}
				if state != "" {
					reason = fmt.Sprintf("queue TTL exceeded: job pinned to %s/%s (%s); no runner leased the job within %s",
						harness, model, state, capText(e.cfg.QueueTTL))
				}
			}
			if x.kind == string(KindForeman) {
				// A turn tied to a runner that has no registered agent
				// of its pair can never run — the tie hides it from every
				// other runner and the tied runner offers no agent to
				// take it — so the park says so, naming the runner, the
				// pair and what ties the turn. An agent of the pair that
				// is merely broken is a different wait (the broken hold
				// above), and an untied turn keeps today's text.
				j, err := loadJobTx(tx, x.id)
				if err != nil {
					return rep, err
				}
				runner, tie, tied, err := sessionTieTx(tx, j)
				if err != nil {
					return rep, err
				}
				if tied {
					pair, err := foremanPairTx(tx, j)
					if err != nil {
						return rep, err
					}
					if pair.ok() {
						var agents int
						if err := tx.QueryRow("SELECT COUNT(*) FROM agents WHERE runner_id = ? AND harness = ? AND model = ?",
							runner, pair.harness, pair.model).Scan(&agents); err != nil {
							return rep, fmt.Errorf("count the agents of runner %d: %w", runner, err)
						}
						if agents == 0 {
							reason = fmt.Sprintf("queue TTL exceeded: turn tied to runner %d for %s (%s); the tied runner has no registered agent for the pair; no runner leased the job within %s",
								runner, pair.String(), tie, capText(e.cfg.QueueTTL))
						}
					}
				}
			}
			if x.task != 0 && x.requireAgent == 0 && x.kind != string(KindLand) {
				j, err := loadJobTx(tx, x.id)
				if err != nil {
					return rep, err
				}
				agents, _, err := eligibleAgentsTx(tx, &e.cfg, nil, 0, j, kindClass(j.Kind), nowStr)
				if err != nil {
					return rep, err
				}
				if len(agents) == 0 {
					asked, err := jobTierTx(tx, e.cfg.Review, j)
					if err != nil {
						return rep, err
					}
					if asked != "" {
						reason += fmt.Sprintf("; no agent of tier %s or above offers %s", asked, kindClass(j.Kind))
					}
				}
			}
			if x.kind == string(KindReview) {
				// A review no agent could ever take says so, not the bare TTL.
				j, err := loadJobTx(tx, x.id)
				if err != nil {
					return rep, err
				}
				bad, err := reviewUnservableTx(tx, e.cfg.Review.Family, j)
				if err != nil {
					return rep, err
				}
				if bad {
					reason, err = noReviewerReasonTx(tx, e.cfg.Review.Family, j, false)
					if err != nil {
						return rep, err
					}
				}
			}
			if err := failJobTx(tx, x.id, reason, 0, now, now); err != nil {
				return rep, err
			}
			if _, err := appendEventTx(tx, evJobQueueTimedOut, x.project, x.task, x.id,
				eventPayload{Status: statusFailed, Reason: reason}, now); err != nil {
				return rep, err
			}
			if err := e.sweptForemanFinishedTx(tx, x.id, x.project, now); err != nil {
				return rep, err
			}
			if x.kind == string(KindPlanReview) {
				// A plan review no runner ever took (§6.2): the
				// reviewer cannot be run, and the plan proceeds through
				// the same evaluation as approve instead of waiting in
				// reviewing forever.
				j, err := loadJobTx(tx, x.id)
				if err != nil {
					return rep, err
				}
				if err := e.planReviewUnrunnableTx(tx, x.project, planReviewOfJobTx(j), reason, now); err != nil {
					return rep, err
				}
			}
			if x.task != 0 {
				if err := e.needsForemanTx(tx, &jobRow{ID: x.id, ProjectID: x.project, TaskID: x.task},
					evTaskFailed, eventPayload{Reason: boundNote(reason)}, now); err != nil {
					return rep, err
				}
			}
			rep.QueueTimedOut = append(rep.QueueTimedOut, x.id)
		}
	}

	rows, err = tx.Query(`SELECT id, COALESCE(project_id, 0) FROM attach_holds WHERE role_id IS NULL AND state = 'live' AND expires_at <= ?`, nowStr)
	if err != nil {
		return rep, fmt.Errorf("sweep expired attach holds: %w", err)
	}
	type lapsedHold struct {
		id, project int64
	}
	var holds []lapsedHold
	for rows.Next() {
		var h lapsedHold
		if err := rows.Scan(&h.id, &h.project); err != nil {
			rows.Close()
			return rep, fmt.Errorf("sweep expired attach holds: %w", err)
		}
		holds = append(holds, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, fmt.Errorf("sweep expired attach holds: %w", err)
	}
	rows.Close()
	for _, h := range holds {
		if err := e.expireAttachHoldTx(tx, h.id, h.project, now); err != nil {
			return rep, err
		}
	}

	// A runner unseen past the stale window loses its agents' health (§8).
	if err := e.sweepStaleRunnersTx(tx, now); err != nil {
		return rep, err
	}

	// A batch land job that ended without its completion — cancelled, or
	// failed by the queue TTL above — releases its members, and the
	// landings still ready form the next batch (§7.1).
	if err := e.sweepLandBatchesTx(tx, now); err != nil {
		return rep, err
	}

	// A release whose job ended the same way settles (§7.1).
	if err := e.sweepEndedReleasesTx(tx, now); err != nil {
		return rep, err
	}

	// A green release the gate never acted on goes through it (§7.1).
	if err := e.sweepUngatedReleasesTx(tx, now); err != nil {
		return rep, err
	}

	// Last, so it reads the jobs as the rounds above left them.
	if err := sweepAbandonedDrainTx(tx, now); err != nil {
		return rep, err
	}

	return rep, nil
}

// sweptForemanFinishedTx settles a foreman turn the sweep just failed
// (§4.2): its delivered events return to pending and the next wake is
// evaluated, in the sweep's own transaction. Jobs of other kinds, and a
// job that is not a failed foreman turn, are a no-op.
func (e *Engine) sweptForemanFinishedTx(tx *sql.Tx, id, project int64, now time.Time) error {
	var kind Kind
	var status string
	if err := tx.QueryRow("SELECT kind, status FROM jobs WHERE id = ?", id).Scan(&kind, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read job %d for the foreman inbox: %w", id, err)
	}
	if kind != KindForeman || status != statusFailed {
		return nil
	}
	return e.foremanFinishedTx(tx, &jobRow{ID: id, ProjectID: project, Kind: kind}, status, now)
}
