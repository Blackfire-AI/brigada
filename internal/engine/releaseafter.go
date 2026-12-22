package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The after phase (07-review.md, "after_release"): the job that runs the
// project's after_release command once the default branch holds the
// candidate. Its release settles as released whatever becomes of the
// command, with the command's result on the row. The command may be a
// deploy, so it runs at most once: a job that was leased is never queued
// again, and a lost result is recorded as unknown.

// How an after_release command ended, as ReleaseAfterRecord says it.
const (
	ReleaseAfterPassed   = "passed"
	ReleaseAfterFailed   = "failed"
	ReleaseAfterTimedOut = "timed_out"
)

// ReleaseAfterRecord is the payload an after phase's completion carries.
// Ran says in so many words that the command ran: the engine takes no
// other answer for a result. The commit and the branches are the grant's.
type ReleaseAfterRecord struct {
	Ran           bool   `json:"ran"`
	Ended         string `json:"ended"`
	Commit        string `json:"commit"`
	LandTarget    string `json:"land_target"`
	DefaultBranch string `json:"default_branch"`
	Reason        string `json:"reason,omitempty"` // a failure's or timeout's words
}

const (
	// releaseAfterNotRun is the result when the user cleared the setting
	// before the job was leased: neither a failure nor unknown.
	releaseAfterNotRun = "not run (after_release is no longer set)"
	// maxReleaseAfter bounds a result's words, so that the settlement's
	// reason has room for the branch and the commit before them.
	maxReleaseAfter = 1200
	// releaseAfterKeep is how long a failed or unknown result stays in the
	// needs-you queue when no later release of the project settles.
	releaseAfterKeep = 7 * 24 * time.Hour
)

// startAfterReleaseTx is the one place a pushed release enters the state
// after_release, with the job that runs the command.
func (e *Engine) startAfterReleaseTx(tx *sql.Tx, r *releaseRow, now time.Time) error {
	if _, err := tx.Exec("UPDATE releases SET state = ?, updated_at = ? WHERE id = ?", releaseStateAfter, fmtTime(now), r.id); err != nil {
		return fmt.Errorf("move release %d to after_release: %w", r.id, err)
	}
	return e.queueReleaseJobTx(tx, r.project, r.id, ReleasePhaseAfter, time.Time{}, now)
}

// releasedText says that the release reached the default branch.
func releasedText(r *releaseRow) string {
	return fmt.Sprintf("the default branch %s now holds %s", r.defaultBranch, r.candidate)
}

// finishAfterReleaseTx records the command's result, on the row and as
// release_after, and settles the release as released. A settled release is
// left alone.
func (e *Engine) finishAfterReleaseTx(tx *sql.Tx, release, job int64, result string, now time.Time) error {
	r, err := releaseRowTx(tx, release)
	if err != nil || r == nil || r.state == releaseStateSettled {
		return err
	}
	result = repoLine(result, maxReleaseAfter)
	if _, err := tx.Exec("UPDATE releases SET after_release = ? WHERE id = ?", result, r.id); err != nil {
		return fmt.Errorf("record the after_release result of release %d: %w", r.id, err)
	}
	if _, err := appendEventTx(tx, evReleaseAfter, r.project, 0, job, eventPayload{
		Release: r.id, SHA: r.resolved, Commit: r.candidate, LandTarget: r.landTarget, DefaultBranch: r.defaultBranch,
		AfterRelease: result}, now); err != nil {
		return err
	}
	return e.settleReleaseTx(tx, r.id, releaseSettlement{outcome: ReleaseReleased, job: job,
		reason: releasedText(r) + "; after_release: " + result}, now)
}

// releaseAfterCompletedTx applies an after phase's completion. Only a
// record that says the command ran, at the release's own commit, is a
// result; an error and any other answer end the release as unknown.
func (e *Engine) releaseAfterCompletedTx(tx *sql.Tx, job *jobRow, r *releaseRow, c Completion, now time.Time) error {
	if c.Error != "" {
		return e.settleLostAfterReleaseTx(tx, job.ID, c.Error, now)
	}
	var rec ReleaseAfterRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		return e.settleLostAfterReleaseTx(tx, job.ID, "unreadable after_release record", now)
	}
	if !rec.Ran {
		return e.settleLostAfterReleaseTx(tx, job.ID, "the completion does not say that the command ran", now)
	}
	if rec.Commit != r.candidate || rec.LandTarget != r.landTarget || rec.DefaultBranch != r.defaultBranch {
		return e.settleLostAfterReleaseTx(tx, job.ID, "the completion does not name the release's commit and branches", now)
	}
	result := ReleaseAfterPassed
	switch rec.Ended {
	case ReleaseAfterPassed:
	case ReleaseAfterFailed, ReleaseAfterTimedOut:
		result = ReleaseAfterFailed
		if rec.Reason != "" {
			result += ": " + rec.Reason
		} else if rec.Ended == ReleaseAfterTimedOut {
			result += ": timed out"
		}
	default:
		return e.settleLostAfterReleaseTx(tx, job.ID, fmt.Sprintf("the completion has the unknown ending %q", oneLine(rec.Ended, 80)), now)
	}
	return e.finishAfterReleaseTx(tx, r.id, job.ID, result, now)
}

// settleLostAfterReleaseTx settles the live release whose after job ended
// without a result: released, with the result unknown. A job that was
// never leased says that it never ran. Any other job, and the job of a
// settled release, changes nothing, so every path that ends a job may call
// it.
func (e *Engine) settleLostAfterReleaseTx(tx *sql.Tx, job int64, why string, now time.Time) error {
	var release int64
	var leased bool
	err := tx.QueryRow(`SELECT r.id, j.first_leased IS NOT NULL FROM releases r JOIN jobs j ON j.id = r.after_release_job
		WHERE j.id = ? AND r.state <> ?`, job, releaseStateSettled).Scan(&release, &leased)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the release of after job %d: %w", job, err)
	}
	result := fmt.Sprintf("unknown (job %d never ran)", job)
	if leased {
		result = fmt.Sprintf("unknown (job %d ended without a result)", job)
	}
	if why != "" {
		result += ": " + why
	}
	return e.finishAfterReleaseTx(tx, release, job, result, now)
}

// endAfterReleaseJobTx ends a leased after job whose lease is over without
// an answer, where any other job goes back to the queue: the command may
// have run, and a second run may deploy twice. It reports false, having
// done nothing, for any other job. The lease id stays on the job, so a
// late heartbeat or completion hears that the job is gone. ended is when
// the lease ended.
func (e *Engine) endAfterReleaseJobTx(tx *sql.Tx, job *jobRow, why string, ended, now time.Time) (bool, error) {
	if job.Kind != KindRelease || releasePayloadOf(job.Prompt).Phase != ReleasePhaseAfter {
		return false, nil
	}
	if err := failJobTx(tx, job.ID, why, accrualFrom(job.LastLeased, ended), ended, now); err != nil {
		return false, err
	}
	if _, err := appendEventTx(tx, evJobCompleted, job.ProjectID, 0, job.ID,
		eventPayload{Status: statusFailed, Reason: why, Lease: leasePrefix(job.LeaseID)}, now); err != nil {
		return false, err
	}
	return true, e.settleLostAfterReleaseTx(tx, job.ID, why, now)
}

// refuseReleaseAfterTx reads the command again for a queued after job about
// to be leased: one that is no longer set is the user's own change, so the
// release settles as not run and the job ends.
func (e *Engine) refuseReleaseAfterTx(tx *sql.Tx, j *jobRow, now time.Time) (bool, error) {
	p := releasePayloadOf(j.Prompt)
	if p.Phase != ReleasePhaseAfter {
		return false, nil
	}
	s, err := projectApprovalTx(tx, j.ProjectID)
	if err != nil || s.AfterRelease != "" {
		return false, err
	}
	// Settled first: the cancel below records unknown for a live release.
	if err := e.finishAfterReleaseTx(tx, p.Release, j.ID, releaseAfterNotRun, now); err != nil {
		return false, err
	}
	if _, err := e.cancelTx(tx, j, "after_release is no longer set", now); err != nil {
		return false, err
	}
	return true, nil
}

// statusReleaseAfterTx lists the failed and unknown after_release results
// as needs-you entries. An entry is raised when its release settles and
// goes when the project's next release settles, or releaseAfterKeep later;
// both are read here, so nothing sweeps it. A removed project has none.
func statusReleaseAfterTx(tx *sql.Tx, project int64, now time.Time) ([]NeedsYouItem, error) {
	rows, err := tx.Query(`SELECT r.id, p.repo_url, r.after_release FROM releases r JOIN projects p ON p.id = r.project_id
		WHERE r.state = ? AND (r.after_release LIKE 'failed%' OR r.after_release LIKE 'unknown%') AND r.settled_at > ?
		AND p.archived_at IS NULL AND (? = 0 OR r.project_id = ?)
		AND NOT EXISTS (SELECT 1 FROM releases n WHERE n.project_id = r.project_id AND n.id > r.id AND n.state = r.state)
		ORDER BY r.id`, releaseStateSettled, fmtTime(now.Add(-releaseAfterKeep)), project, project)
	if err != nil {
		return nil, fmt.Errorf("list the failed after_release results: %w", err)
	}
	defer rows.Close()
	var items []NeedsYouItem
	for rows.Next() {
		var id int64
		var repo, result string
		if err := rows.Scan(&id, &repo, &result); err != nil {
			return nil, fmt.Errorf("list the failed after_release results: %w", err)
		}
		items = append(items, NeedsYouItem{Kind: needsYouRelease, ID: id, State: releaseStateSettled, Title: RedactRepoURL(repo),
			Reason: oneLine(fmt.Sprintf("release %d: after_release %s", id, result), needsYouReasonLimit)})
	}
	return items, rows.Err()
}
