package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// releaseSettlement is how a release ends: its outcome, the outcome's
// words, the job that ended it (0 for the user's decision) and, for a
// conflict, the files.
type releaseSettlement struct {
	outcome, reason string
	job             int64
	files           []string
	filesLeftOut    int
}

// settleReleaseTx ends a live release, once: every settling goes through
// it. It writes the outcome and its words on the row and records
// release_settled from the row. A settled release is left alone, with no
// second event.
func (e *Engine) settleReleaseTx(tx *sql.Tx, release int64, s releaseSettlement, now time.Time) error {
	r, err := releaseRowTx(tx, release)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("settle release %d: the release is gone", release)
	}
	if r.state == releaseStateSettled {
		return nil
	}
	// The words that the branch may hold M are never cut: the bound takes
	// from the reason before them.
	var tail string
	if r.pushUnclear && (s.outcome == ReleaseError || s.outcome == releaseOutcomeRejected) {
		tail = "; " + oneLine(pushUnclearText(r), maxReleaseReason/2)
	}
	s.reason = oneLine(s.reason, maxReleaseReason-len(tail)) + tail
	res, err := tx.Exec(`UPDATE releases SET state = ?, outcome = ?, reason = ?, updated_at = ?, settled_at = ?
		WHERE id = ? AND state <> ?`, releaseStateSettled, s.outcome, s.reason, fmtTime(now), fmtTime(now), release, releaseStateSettled)
	if err != nil {
		return fmt.Errorf("settle release %d: %w", release, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	p := eventPayload{
		Release: r.id, SHA: r.sha, Caller: r.requester, RoleID: r.roleID, From: r.address,
		Outcome: s.outcome, Reason: s.reason, Commit: r.candidate,
		LandTarget: r.landTarget, DefaultBranch: r.defaultBranch, PushUnclear: r.pushUnclear,
		Files: s.files, FilesLeftOut: int64(s.filesLeftOut),
		CIResult: r.ciResult, CIURL: r.ciURL, AfterRelease: r.afterRelease,
	}
	if r.resolved != "" {
		p.SHA = r.resolved
	}
	if err := json.Unmarshal([]byte(r.issues), &p.IssueNumbers); err != nil {
		return fmt.Errorf("read the issues of release %d: %w", release, err)
	}
	issues := parseReleaseIssues(r.commitIssues)
	p.CommitIssues = &issues
	_, err = appendEventTx(tx, evReleaseSettled, r.project, 0, s.job, p, now)
	return err
}

// endedReleaseJobsSQL selects the live releases whose current job is in a
// terminal status: the release, the phase, and the job with its status and
// stored result. A removed project's are included: its removal cancelled
// the job.
func endedReleaseJobsSQL() string {
	var parts []string
	for _, p := range releasePhases {
		parts = append(parts, fmt.Sprintf(`SELECT r.id, '%s', j.id, j.status, COALESCE(j.result, ''), j.attempts
			FROM releases r JOIN jobs j ON j.id = r.%s
			WHERE r.state = '%s' AND j.status NOT IN ('queued', 'leased', 'running')`, p.name, p.column, p.state))
	}
	return strings.Join(parts, " UNION ALL ")
}

// sweepEndedReleasesTx settles the releases whose phase's job ended
// without a completion: cancelled, failed by the queue TTL or out of
// lease attempts. A job with no task has nothing else to answer such an
// end, and the release would stay live and refuse every later request.
// A held release is left alone: its push job was ended by the hold, and the
// state is no longer that job's.
// An after job's release is pushed already: it settles as released with the
// result unknown, never as error.
// The end is not retried, and nothing is queued.
func (e *Engine) sweepEndedReleasesTx(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query(endedReleaseJobsSQL())
	if err != nil {
		return fmt.Errorf("sweep the ended release jobs: %w", err)
	}
	type ended struct {
		release, job, attempts int64
		phase, status, result  string
	}
	var all []ended
	for rows.Next() {
		var x ended
		if err := rows.Scan(&x.release, &x.phase, &x.job, &x.status, &x.result, &x.attempts); err != nil {
			rows.Close()
			return fmt.Errorf("sweep the ended release jobs: %w", err)
		}
		all = append(all, x)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("sweep the ended release jobs: %w", err)
	}
	for _, x := range all {
		// The queue TTL and spent attempts store their words on the job; a
		// cancel stores none.
		reason := jobErrorText(x.result)
		switch {
		case x.status == statusCancelled:
			reason = fmt.Sprintf("the %s job %d was cancelled", x.phase, x.job)
		case reason == "":
			reason = fmt.Sprintf("the %s job %d ended %s without a result", x.phase, x.job, x.status)
		}
		if x.phase == ReleasePhaseAfter {
			if err := e.settleLostAfterReleaseTx(tx, x.job, reason, now); err != nil {
				return err
			}
			continue
		}
		// A leased push may have reached the remote before its lease ended;
		// one never leased says nothing about the default branch.
		if x.phase == ReleasePhasePush && x.attempts > 0 {
			if _, err := tx.Exec("UPDATE releases SET push_unclear = 1 WHERE id = ?", x.release); err != nil {
				return fmt.Errorf("remember the unclear push of release %d: %w", x.release, err)
			}
		}
		if err := e.settleReleaseTx(tx, x.release, releaseSettlement{outcome: ReleaseError, reason: reason, job: x.job}, now); err != nil {
			return err
		}
	}
	return nil
}
