package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

// The CI wait (07-review.md, "The CI wait"): the engine itself reads the
// forge's status of the candidate of each release in ci_wait, about once a
// minute, until it is green, red or out of time. Green is final: the
// release is not read again.

// releaseCIEvery is about how often one release's CI is read.
const releaseCIEvery = time.Minute

// releaseOutcomeTimeout ends a release whose CI was not green in time, and
// is the outcome of the release_ci that records it.
const releaseOutcomeTimeout = "ci_timeout"

// releaseAwaitingCISQL selects the releases that wait for a CI answer:
// outside removed projects, and not the ones whose CI is already green,
// which are the gate's (releaseUngatedSQL).
const releaseAwaitingCISQL = `FROM releases r JOIN projects p ON p.id = r.project_id
	WHERE r.state = '` + releaseStateCIWait + `' AND r.ci_result <> '` + ciGreen + `' AND p.archived_at IS NULL`

// roleIDsTx reads the ids a query selects.
func roleIDsTx(tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// releaseCIPoller is the CI reads that run in the background, one at most
// for each release, so a slow forge holds up no sweep, no caller and no
// other project's release. It holds nothing a restart may not lose: the
// wait itself is on the release's row.
type releaseCIPoller struct {
	ctx  context.Context // ends with StopReleaseCI
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	running map[int64]bool
	last    map[int64]time.Time // when each release's last read began
}

// pollReleaseCI starts the CI read of each release that waits for one and
// was not read for about releaseCIEvery, and returns without waiting. The
// periodic Sweep alone calls it, outside any transaction, and it returns
// no error: a read that fails is tried again by a later round.
func (e *Engine) pollReleaseCI(ctx context.Context) {
	var waiting []int64
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		waiting, err = roleIDsTx(tx, "SELECT r.id "+releaseAwaitingCISQL+" ORDER BY r.id")
		return err
	})
	if err != nil {
		e.cfg.Warnf("release CI: list the releases in ci_wait: %v", err)
		return
	}
	now := e.cfg.Now()
	// Half a tick of slack keeps a read on the tick nearest its minute.
	every := releaseCIEvery - e.cfg.SweepInterval/2
	p := &e.ci
	p.mu.Lock()
	defer p.mu.Unlock()
	last := map[int64]time.Time{}
	for _, id := range waiting {
		at, read := p.last[id]
		if since := now.Sub(at); p.ctx.Err() != nil || p.running[id] || (read && since >= 0 && since < every) {
			if read {
				last[id] = at
			}
			continue
		}
		last[id] = now
		p.running[id] = true
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			if err := e.readReleaseCI(p.ctx, id); err != nil && p.ctx.Err() == nil {
				e.cfg.Warnf("release CI: release %d: %v", id, err)
			}
			p.mu.Lock()
			delete(p.running, id)
			p.mu.Unlock()
		}()
	}
	p.last = last
}

// WaitReleaseCI blocks until the CI reads in flight have ended; tests call
// it after a Sweep.
func (e *Engine) WaitReleaseCI() { e.ci.wg.Wait() }

// StopReleaseCI cuts off the CI reads in flight, waits for them and lets no
// further one start: a stopping engine calls it before closing the store.
func (e *Engine) StopReleaseCI() {
	// Under the lock a round starts its reads under, so none is added to
	// the group once the wait began.
	e.ci.mu.Lock()
	e.ci.stop()
	e.ci.mu.Unlock()
	e.ci.wg.Wait()
}

// releaseCIWait is a release that waits for a CI answer, with what a read
// of it takes: the last answer stored and the project's present settings.
type releaseCIWait struct {
	id, project    int64
	sha, candidate string
	started        time.Time // zero for a row an older build moved to ci_wait
	last           ciAnswer
	repo           string
	tracker        trackerSetting
	limit          time.Duration
	required       []string
}

// releaseCIWaitTx reads release as one that waits for a CI answer; nil when
// it does not, or no longer does.
func releaseCIWaitTx(tx *sql.Tx, release int64) (*releaseCIWait, error) {
	w := &releaseCIWait{id: release}
	var started string
	err := tx.QueryRow(`SELECT r.project_id, r.resolved_sha, r.candidate_commit, COALESCE(r.ci_wait_started_at, ''),
			r.ci_result, r.ci_url, r.ci_reason, p.repo_url `+releaseAwaitingCISQL+" AND r.id = ?", release).
		Scan(&w.project, &w.sha, &w.candidate, &started, &w.last.result, &w.last.url, &w.last.reason, &w.repo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the CI wait: %w", err)
	}
	if started != "" {
		if w.started, err = parseTime(started); err != nil {
			return nil, fmt.Errorf("read the start of the CI wait: %w", err)
		}
	}
	if w.tracker, err = projectTrackerTx(tx, w.project); err != nil {
		return nil, err
	}
	s, err := projectApprovalTx(tx, w.project)
	if err != nil {
		return nil, err
	}
	w.required = s.ReleaseRequiredChk
	w.limit = defaultReleaseCITimeoutMins * time.Minute
	if s.ReleaseCITimeout != nil {
		w.limit = time.Duration(*s.ReleaseCITimeout) * time.Minute
	}
	return w, nil
}

// spent says whether the wait has lasted its limit at now.
func (w *releaseCIWait) spent(now time.Time) bool {
	return !w.started.IsZero() && now.Sub(w.started) >= w.limit
}

// readReleaseCI is one CI read of a release: the row in a view, the forge
// outside any transaction, and the answer in a write of its own, which an
// answer that changes nothing does without.
func (e *Engine) readReleaseCI(ctx context.Context, release int64) error {
	var w *releaseCIWait
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		w, err = releaseCIWaitTx(tx, release)
		return err
	})
	if err != nil || w == nil {
		return err
	}
	a := e.releaseCIAnswer(ctx, w)
	if ctx.Err() != nil {
		return nil // the engine stops: the failure is its own, not the forge's
	}
	if !w.started.IsZero() && !w.spent(e.cfg.Now()) && sameCIAnswer(w.last, a) {
		return nil
	}
	return retryBusyTx(ctx, writeDeadline, func(ctx context.Context) error {
		return e.store.Update(ctx, func(tx *sql.Tx) error {
			now := e.cfg.Now()
			// The sweep comes first, as in every write: a host that slept
			// during the read has its wait moved past the sleep here, before
			// the wait is judged (shiftReleaseCIWaitsTx).
			if _, err := e.sweepTx(tx, now); err != nil {
				return err
			}
			return e.storeReleaseCITx(tx, release, w.candidate, a, now)
		})
	})
}

// releaseCIAnswer reads the forge the project's tracker names.
func (e *Engine) releaseCIAnswer(ctx context.Context, w *releaseCIWait) ciAnswer {
	if why := releaseCIUnreadable(w.tracker.Kind, repoOnGitHub(w.repo)); why != nil {
		return ciAnswer{result: ciError, reason: "CI cannot be read: " + why.Error()}
	}
	host := w.tracker.Host()
	if host == "" {
		return ciAnswer{result: ciError, reason: fmt.Sprintf("CI cannot be read: the project's %s setting is %s but %s is unset", SettingTracker, TrackerGitea, SettingTrackerURL)}
	}
	token, _, err := e.trackerToken(host)
	if err != nil {
		// ResolveTrackerToken names the key and the reference, never a value.
		return ciAnswer{result: ciError, reason: fmt.Sprintf("the token of tracker.%s.token could not be read: %s", host, boundNote(err.Error()))}
	}
	return newGiteaReader(e.trackerClient(), w.tracker.URL, token).giteaCommitCI(ctx, w.repo, w.candidate, w.required)
}

// storeReleaseCITx stores the answer a read gave for candidate, at now, and
// does what it calls for. It reads the release again: an answer that
// arrives once the release left ci_wait, its project was removed or its CI
// was green changes nothing.
func (e *Engine) storeReleaseCITx(tx *sql.Tx, release int64, candidate string, a ciAnswer, now time.Time) error {
	w, err := releaseCIWaitTx(tx, release)
	if err != nil || w == nil || w.candidate != candidate {
		return err
	}
	if w.started.IsZero() {
		w.started = now
	}
	if _, err := tx.Exec(`UPDATE releases SET ci_wait_started_at = ?, ci_result = ?, ci_url = ?, ci_reason = ?, updated_at = ? WHERE id = ?`,
		fmtTime(w.started), a.result, a.url, a.reason, fmtTime(now), w.id); err != nil {
		return fmt.Errorf("store the CI answer: %w", err)
	}
	switch {
	case a.result == ciGreen:
		return e.releaseGreenTx(tx, w, a, now)
	case a.result == ciRed:
		if err := releaseCIEventTx(tx, w, ciRed, a.url, a.reason, now); err != nil {
			return err
		}
		return e.settleReleaseTx(tx, w.id, releaseSettlement{outcome: ciRed, reason: "CI is red: " + a.reason}, now)
	case w.spent(now):
		reason := fmt.Sprintf("CI was not green within %s; the last answer: %s", capText(w.limit), a.reason)
		if err := releaseCIEventTx(tx, w, releaseOutcomeTimeout, a.url, reason, now); err != nil {
			return err
		}
		return e.settleReleaseTx(tx, w.id, releaseSettlement{outcome: releaseOutcomeTimeout, reason: reason}, now)
	case a.result == ciError:
		known, err := lastCIFaultTx(tx, w)
		if err != nil || (known != "" && sameCIFault(known, a.reason)) {
			return err
		}
		return releaseCIEventTx(tx, w, ciError, a.url, a.reason, now)
	}
	return nil
}

// releaseGreenTx is the one place a release's CI turns green, once: the
// answer is on the row already, and the gate acts on it in the same
// transaction, for nothing reads the release again.
func (e *Engine) releaseGreenTx(tx *sql.Tx, w *releaseCIWait, a ciAnswer, now time.Time) error {
	if err := releaseCIEventTx(tx, w, ciGreen, a.url, a.reason, now); err != nil {
		return err
	}
	return e.gateGreenReleaseTx(tx, w.id, now)
}

func releaseCIEventTx(tx *sql.Tx, w *releaseCIWait, outcome, page, reason string, now time.Time) error {
	_, err := appendEventTx(tx, evReleaseCI, w.project, 0, 0, eventPayload{
		Release: w.id, SHA: w.sha, Commit: w.candidate, Outcome: outcome, CIURL: page, Reason: oneLine(reason, maxReleaseReason)}, now)
	return err
}

// lastCIFaultTx is the reason of the last forge error recorded for the
// release, "" for none. The events are read, not the row's last answer, so
// a forge that fails every other read records its one error once.
func lastCIFaultTx(tx *sql.Tx, w *releaseCIWait) (string, error) {
	var reason string
	err := tx.QueryRow(`SELECT COALESCE(json_extract(payload, '$.reason'), '') FROM events
		WHERE kind = ? AND project_id = ? AND json_extract(payload, '$.release') = ? AND json_extract(payload, '$.outcome') = ?
		ORDER BY id DESC LIMIT 1`, evReleaseCI, w.project, w.id, ciError).Scan(&reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read the last CI error: %w", err)
	}
	return reason, nil
}

func sameCIAnswer(a, b ciAnswer) bool {
	return a == b || (a.result == ciError && b.result == ciError && sameCIFault(a.reason, b.reason))
}

var ciDigits = regexp.MustCompile(`[0-9]+`)

// sameCIFault compares two errors' words past their digits: a port or a
// clock time in them makes no new error. Two HTTP statuses still differ,
// by their names.
func sameCIFault(a, b string) bool {
	return ciDigits.ReplaceAllString(oneLine(a, maxReleaseReason), "0") == ciDigits.ReplaceAllString(oneLine(b, maxReleaseReason), "0")
}

// shiftReleaseCIWaitsTx moves the start of every CI wait past a suspension
// (§13): the engine read no status while it slept, so the sleep is not
// part of the wait.
func shiftReleaseCIWaitsTx(tx *sql.Tx, now time.Time, gap time.Duration) error {
	ids, err := roleIDsTx(tx, "SELECT id FROM releases WHERE state = ? AND ci_wait_started_at IS NOT NULL", releaseStateCIWait)
	if err != nil {
		return fmt.Errorf("read the CI waits to restart them: %w", err)
	}
	for _, id := range ids {
		var stored string
		if err := tx.QueryRow("SELECT ci_wait_started_at FROM releases WHERE id = ?", id).Scan(&stored); err != nil {
			return fmt.Errorf("read the CI wait of release %d: %w", id, err)
		}
		started, err := parseTime(stored)
		if err != nil {
			continue
		}
		// The gap runs from the last tick, which a wait may have begun after.
		if started = started.Add(gap); started.After(now) {
			started = now
		}
		if _, err := tx.Exec("UPDATE releases SET ci_wait_started_at = ? WHERE id = ?", fmtTime(started), id); err != nil {
			return fmt.Errorf("restart the CI wait of release %d: %w", id, err)
		}
	}
	return nil
}
