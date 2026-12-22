package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// abandonedDrainAfter is how long the engine's own pause of origin drain
// stands with no job leased or running before it is abandoned (§8.3): a
// live `stop --engine --drain` would have stopped the engine right after
// the drain. Fixed, not a setting.
const abandonedDrainAfter = 5 * time.Minute

// The needs-you entry of an abandoned drain (§8.3, §10): the engine's
// own, of no project, its ID the pause's.
const (
	needsYouEngine         = "engine"
	needsYouAbandonedDrain = "abandoned_drain"
)

// jobLeaseEndedTx restarts the abandoned drain's clock (§8.3) when job id
// stops being leased or running at ended. Every path that takes a job out
// of those two states calls it before its own UPDATE: it reads the status
// the job still has, so a job that was only queued restarts nothing. The
// moment is stored on the engine's live pause, if one stands, so a job
// that leased and ended between two sweeps counts too; a moment before
// the stored one never moves it back.
func jobLeaseEndedTx(tx *sql.Tx, id int64, ended time.Time) error {
	at := fmtTime(ended)
	if _, err := tx.Exec(`UPDATE pauses SET last_job_ended_at = ?
		WHERE ended_at IS NULL AND project_id IS NULL AND COALESCE(last_job_ended_at, '') < ?
		AND EXISTS (SELECT 1 FROM jobs WHERE id = ? AND status IN ('leased', 'running'))`, at, at, id); err != nil {
		return fmt.Errorf("note the end of job %d on the engine's pause: %w", id, err)
	}
	return nil
}

// sweepAbandonedDrainTx is the sweep's last round (§8.3 "An abandoned
// drain"): the engine's live pause of origin drain, with no job of the
// whole store leased or running for abandonedDrainAfter, gets its
// needs-you entry, and the first time its one drain_abandoned event, in
// no inbox and waking nothing. The time runs from the latest of the
// pause's start, the end of the last leased or running job and this
// engine's own start. An entry already raised is left standing, whatever
// leases through the pause since; the pause itself is never lifted here.
func sweepAbandonedDrainTx(tx *sql.Tx, now time.Time) error {
	var id int64
	var started, jobEnded, abandoned, raised, engineStarted string
	err := tx.QueryRow(`SELECT p.id, p.started_at, COALESCE(p.last_job_ended_at, ''), COALESCE(p.abandoned_at, ''),
			COALESCE(p.abandoned_raised_at, ''), COALESCE((SELECT engine_started_at FROM meta WHERE id = 1), '')
		FROM pauses p WHERE p.ended_at IS NULL AND p.project_id IS NULL AND p.origin = ?`, PauseOriginDrain).
		Scan(&id, &started, &jobEnded, &abandoned, &raised, &engineStarted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the engine's drain pause: %w", err)
	}
	if raised != "" {
		return nil
	}
	// Every job of the store, jobs of no project included: the same jobs
	// the status' view of the engine's pause (livePausesViewTx) drains.
	var live bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM jobs WHERE status IN ('leased', 'running'))").Scan(&live); err != nil {
		return fmt.Errorf("look for a job under the engine's drain pause: %w", err)
	}
	if live {
		return nil
	}
	since, err := parseTime(started)
	if err != nil {
		return nil // a corrupt start must not fail every sweep
	}
	for _, at := range []string{jobEnded, engineStarted} {
		// Empty while no job ended under it or no engine recorded itself.
		if t, err := parseTime(at); err == nil && t.After(since) {
			since = t
		}
	}
	if now.Sub(since) < abandonedDrainAfter {
		return nil
	}
	nowStr := fmtTime(now)
	if _, err := tx.Exec(`UPDATE pauses SET abandoned_at = COALESCE(abandoned_at, ?), abandoned_raised_at = ? WHERE id = ?`,
		nowStr, nowStr, id); err != nil {
		return fmt.Errorf("mark the engine's drain pause abandoned: %w", err)
	}
	if abandoned != "" {
		return nil // an earlier engine appended the pause's one event
	}
	held, err := heldJobsTx(tx)
	if err != nil {
		return err
	}
	_, err = appendEventTx(tx, evDrainAbandoned, 0, 0, 0,
		eventPayload{Since: started, Count: held, Reason: abandonedDrainReason(started, held)}, now)
	return err
}

// heldJobsTx counts the queued jobs a pause holds in the whole store, a
// job of no project included (§8.3).
func heldJobsTx(tx *sql.Tx) (int64, error) {
	var n int64
	if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE status = 'queued' AND " + heldByPauseSQL("jobs")).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the jobs the engine's pause holds: %w", err)
	}
	return n, nil
}

// abandonedDrainReason words the entry, its event and its notification
// alike (§8.3): the pause's start, the queued jobs held and both ways out.
// It never says that nothing runs: the entry stands while a turn leased
// through the pause does.
func abandonedDrainReason(started string, held int64) string {
	jobs := "jobs"
	if held == 1 {
		jobs = "job"
	}
	return fmt.Sprintf("a drain paused the engine at %s and never stopped it; %d queued %s held: `brigada start` or `brigada resume`",
		started, held, jobs)
}

// abandonedDrainItemsTx is the abandoned drain's needs-you entry, or none
// (§8.3, §10): it stands from the sweep that raised it until the pause is
// lifted, becomes the user's, or another engine starts. Its count of held
// jobs is the current one.
func abandonedDrainItemsTx(tx *sql.Tx) ([]NeedsYouItem, error) {
	var id int64
	var started string
	err := tx.QueryRow(`SELECT id, started_at FROM pauses
		WHERE ended_at IS NULL AND project_id IS NULL AND origin = ? AND abandoned_raised_at IS NOT NULL`, PauseOriginDrain).
		Scan(&id, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the abandoned drain: %w", err)
	}
	held, err := heldJobsTx(tx)
	if err != nil {
		return nil, err
	}
	return []NeedsYouItem{{
		Kind: needsYouEngine, ID: id, State: needsYouAbandonedDrain, Title: "the engine",
		Reason: abandonedDrainReason(started, held),
	}}, nil
}
