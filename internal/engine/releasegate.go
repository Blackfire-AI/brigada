package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The gate of a release (07-review.md, "The gate and approvals"):
// gate_release is read when CI turns green and again before each push
// attempt. It queues the push, or holds the release for the user's
// approve or reject, with release_held and a needs-you entry.

// Why a release is held, as release_held, status and, for the gate's
// change, the needs-you line say it.
const (
	releaseHeldAsk   = "gate_release is ask"
	releaseHeldNever = "gate_release is now never"
)

// releaseUngatedSQL selects the releases whose CI is green and on which
// the gate has not acted: each one the gate takes leaves ci_wait. Only a
// build before the gate left such a row. Removed projects are left out.
const releaseUngatedSQL = `FROM releases r JOIN projects p ON p.id = r.project_id
	WHERE r.state = '` + releaseStateCIWait + `' AND r.ci_result = '` + ciGreen + `' AND p.archived_at IS NULL`

// gateGreenReleaseTx is the one place the gate answers green CI. auto
// queues the push. ask holds a release whose stored requester is not the
// user — a historical role row — and lets the user's own go on. never
// refuses requests, so it was set after this one was accepted: it holds
// the user's own too, until a yes given after the change. Either
// way the release leaves ci_wait.
func (e *Engine) gateGreenReleaseTx(tx *sql.Tx, release int64, now time.Time) error {
	r, err := releaseRowTx(tx, release)
	if err != nil || r == nil || r.state != releaseStateCIWait {
		return err
	}
	s, err := projectApprovalTx(tx, r.project)
	if err != nil {
		return err
	}
	switch {
	case s.GateRelease == GateNever:
		return holdReleaseTx(tx, r, 0, releaseHeldNever, now)
	case s.GateRelease == GateAsk && r.requester != releaseByUser:
		return holdReleaseTx(tx, r, 0, releaseHeldAsk, now)
	}
	return e.startReleasePushTx(tx, r, now)
}

// startReleasePushTx moves a release to pushing and queues its push of the
// stored candidate, leasable at once.
func (e *Engine) startReleasePushTx(tx *sql.Tx, r *releaseRow, now time.Time) error {
	if _, err := tx.Exec("UPDATE releases SET state = ?, updated_at = ? WHERE id = ?", releaseStatePushing, fmtTime(now), r.id); err != nil {
		return fmt.Errorf("move release %d to its push: %w", r.id, err)
	}
	return e.queueReleaseJobTx(tx, r.project, r.id, ReleasePhasePush, time.Time{}, now)
}

// holdReleaseTx holds a release for the user's decision and records why;
// job is the push the hold ended, 0 when none was queued. push_unclear
// stays as it is.
func holdReleaseTx(tx *sql.Tx, r *releaseRow, job int64, reason string, now time.Time) error {
	if _, err := tx.Exec("UPDATE releases SET state = ?, updated_at = ? WHERE id = ?", releaseStateHeld, fmtTime(now), r.id); err != nil {
		return fmt.Errorf("hold release %d: %w", r.id, err)
	}
	_, err := appendEventTx(tx, evReleaseHeld, r.project, 0, job, eventPayload{
		Release: r.id, SHA: r.resolved, Commit: r.candidate, LandTarget: r.landTarget, DefaultBranch: r.defaultBranch,
		CIURL: r.ciURL, Reason: reason, PushUnclear: r.pushUnclear}, now)
	return err
}

// sweepUngatedReleasesTx puts each green release the gate has not acted on
// through it, once: an older build stored green and left it there.
func (e *Engine) sweepUngatedReleasesTx(tx *sql.Tx, now time.Time) error {
	ids, err := roleIDsTx(tx, "SELECT r.id "+releaseUngatedSQL+" ORDER BY r.id")
	if err != nil {
		return fmt.Errorf("sweep the green releases: %w", err)
	}
	for _, id := range ids {
		if err := e.gateGreenReleaseTx(tx, id, now); err != nil {
			return err
		}
	}
	return nil
}

// approvedUnderNever says whether the user approved the release while the
// gate was never, the one yes that stands under it. An empty text is that
// gate unset, as an older build stored it; NULL is no approval at all.
func (r *releaseRow) approvedUnderNever() bool {
	return r.approvedGate.Valid && (r.approvedGate.String == GateNever || r.approvedGate.String == "")
}

// refuseReleasePushTx reads the gate again for a queued push about to be
// leased: while it is never, and no yes was given under it, the job is
// cancelled and the release held, whoever asked for it and whatever was
// approved before the change. A retry and a job requeued after a lost
// lease come through here too, so nothing is pushed without a yes given
// after the change.
func (e *Engine) refuseReleasePushTx(tx *sql.Tx, j *jobRow, now time.Time) (bool, error) {
	p := releasePayloadOf(j.Prompt)
	if p.Phase != ReleasePhasePush {
		return false, nil
	}
	s, err := projectApprovalTx(tx, j.ProjectID)
	if err != nil || s.GateRelease != GateNever {
		return false, err
	}
	r, err := releaseRowTx(tx, p.Release)
	if err != nil || r == nil || r.approvedUnderNever() {
		return false, err
	}
	if _, err := e.cancelTx(tx, j, releaseHeldNever, now); err != nil {
		return false, err
	}
	return true, holdReleaseTx(tx, r, j.ID, releaseHeldNever, now)
}

// releaseApprovedAtTx is when the user last approved the release, as its
// newest release_approved says; "" when nobody has.
func releaseApprovedAtTx(tx *sql.Tx, project, release int64) (string, error) {
	var at string
	err := tx.QueryRow(`SELECT created_at FROM events
		WHERE kind = ? AND project_id = ? AND json_extract(payload, '$.release') = ?
		ORDER BY id DESC LIMIT 1`, evReleaseApproved, project, release).Scan(&at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read the approval of release %d: %w", release, err)
	}
	return at, nil
}

// releaseHeldReasonTx is why a held release is held, as its newest
// release_held says.
func releaseHeldReasonTx(tx *sql.Tx, r *releaseRow) (string, error) {
	var reason string
	err := tx.QueryRow(`SELECT COALESCE(json_extract(payload, '$.reason'), '') FROM events
		WHERE kind = ? AND project_id = ? AND json_extract(payload, '$.release') = ?
		ORDER BY id DESC LIMIT 1`, evReleaseHeld, r.project, r.id).Scan(&reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read why release %d is held: %w", r.id, err)
	}
	return reason, nil
}

// StatusRelease is one live release as status shows it (§7.1, §10).
type StatusRelease struct {
	ID        int64  `json:"id"`
	ProjectID int64  `json:"project_id"`
	State     string `json:"state"` // requested, ci_wait, held, pushing or after_release
	// Reason is why a held release is held; empty in any other state.
	Reason string `json:"reason,omitempty"`
	// SHA is 12 digits of the commit to release, or the digits as asked
	// until phase 1 resolved them.
	SHA           string `json:"sha"`
	LandTarget    string `json:"land_target"`
	DefaultBranch string `json:"default_branch"`
	// Commit is the candidate M, empty until it is made, and PushUnclear
	// says that the default branch may already hold it.
	Commit      string `json:"commit,omitempty"`
	PushUnclear bool   `json:"push_unclear,omitempty"`
}

// ReleaseLine is a live release's line in the status text.
func ReleaseLine(r StatusRelease) string {
	line := fmt.Sprintf("release %d (project #%d): %s, %s@%s -> %s", r.ID, r.ProjectID, r.State, r.LandTarget, r.SHA, r.DefaultBranch)
	if r.Reason != "" {
		line += ": " + r.Reason
	}
	return line
}

// shownSHA is the commit of the release as a line shows it.
func (r *releaseRow) shownSHA() string {
	if r.resolved != "" {
		return ShortReleaseSHA(r.resolved)
	}
	return ShortReleaseSHA(r.sha)
}

// liveReleasesTx reads the live releases of one project, or of every one
// with 0, removed projects left out.
func liveReleasesTx(tx *sql.Tx, project int64) ([]*releaseRow, error) {
	ids, err := roleIDsTx(tx, `SELECT r.id FROM releases r JOIN projects p ON p.id = r.project_id
		WHERE r.state <> ? AND p.archived_at IS NULL AND (? = 0 OR r.project_id = ?) ORDER BY r.id`,
		releaseStateSettled, project, project)
	if err != nil {
		return nil, fmt.Errorf("list the live releases: %w", err)
	}
	out := make([]*releaseRow, 0, len(ids))
	for _, id := range ids {
		r, err := releaseRowTx(tx, id)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// statusReleasesTx lists the live releases in scope; nil when none is.
func statusReleasesTx(tx *sql.Tx, project int64) ([]StatusRelease, error) {
	live, err := liveReleasesTx(tx, project)
	if err != nil {
		return nil, err
	}
	var out []StatusRelease
	for _, r := range live {
		s := StatusRelease{ID: r.id, ProjectID: r.project, State: r.state, SHA: r.shownSHA(),
			LandTarget: r.landTarget, DefaultBranch: r.defaultBranch, Commit: r.candidate, PushUnclear: r.pushUnclear}
		if r.state == releaseStateHeld {
			if s.Reason, err = releaseHeldReasonTx(tx, r); err != nil {
				return nil, err
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// needsYouRelease is the kind of a release's needs-you entry, a held one's
// and a failed or unknown after_release's (statusReleaseAfterTx), whose
// Reason is the whole line.
const needsYouRelease = "release"

// statusReleaseHoldsTx lists the held releases as needs-you entries: the
// user's decision, whoever asked.
func statusReleaseHoldsTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	live, err := liveReleasesTx(tx, project)
	if err != nil {
		return nil, err
	}
	var items []NeedsYouItem
	for _, r := range live {
		if r.state != releaseStateHeld {
			continue
		}
		reason, err := releaseHeldReasonTx(tx, r)
		if err != nil {
			return nil, err
		}
		var repo string
		if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", r.project).Scan(&repo); err != nil {
			return nil, fmt.Errorf("read the repository of release %d: %w", r.id, err)
		}
		line, err := releaseHeldLine(r, reason)
		if err != nil {
			return nil, err
		}
		items = append(items, NeedsYouItem{Kind: needsYouRelease, ID: r.id, State: releaseStateHeld,
			Title: RedactRepoURL(repo), Reason: line})
	}
	return items, nil
}

// releaseLineLimit is the most a held release's line carries, in bytes.
// needsYouReasonLimit cannot hold it: the commands alone take half of
// that, and the CI page most of the rest. releaseNameLimit is the most of
// each branch name and of the requester once the names must give way.
const (
	releaseLineLimit = 3 * needsYouReasonLimit
	releaseNameLimit = 40
)

// releaseHeldLine is the needs-you line of a held release. The reason, the
// words of an unclear push and both commands are always whole. What gives
// way to the limit is, in this order, the issues, the CI page and the tail
// of a long branch name or address.
func releaseHeldLine(r *releaseRow, reason string) (string, error) {
	issues, err := r.issueNumbers()
	if err != nil {
		return "", err
	}
	if reason == releaseHeldAsk {
		reason = "" // the line asks; only a changed gate is news
	}
	by := r.address
	if by == "" {
		by = "the user"
	}
	line := func(page string, named, max int) string {
		name := func(s string) string {
			if len(s) > max {
				return cutRune(s, max) + "…"
			}
			return s
		}
		s := fmt.Sprintf("release %d: %s@%s -> %s, CI green", r.id, name(r.landTarget), r.shownSHA(), name(r.defaultBranch))
		if page != "" {
			s += " " + page
		}
		switch {
		case len(issues) == 0:
		case named == 0:
			s += fmt.Sprintf(", %d issues", len(issues))
		case named < len(issues):
			s += fmt.Sprintf(", issues %s and %d more", joinInts(issues[:named]), len(issues)-named)
		default:
			s += ", issues " + joinInts(issues)
		}
		s += ", requested by " + name(by)
		if reason != "" {
			s += "; " + reason
		}
		if r.pushUnclear {
			s += "; " + name(r.defaultBranch) + " may already hold " + r.candidate
		}
		return s + fmt.Sprintf("; release: brigada release approve %d; reject: brigada release reject %d", r.id, r.id)
	}
	const whole = 1 << 20
	for named := len(issues); named >= 0; named-- {
		if s := line(r.ciURL, named, whole); len(s) <= releaseLineLimit {
			return s, nil
		}
	}
	if s := line("", 0, whole); len(s) <= releaseLineLimit {
		return s, nil
	}
	return line("", 0, releaseNameLimit), nil
}

// issueNumbers are the issues of the release: those the request names,
// then the further ones its commits name.
func (r *releaseRow) issueNumbers() ([]int, error) {
	var named []int
	if err := json.Unmarshal([]byte(r.issues), &named); err != nil {
		return nil, fmt.Errorf("read the issues of release %d: %w", r.id, err)
	}
	for _, i := range parseReleaseIssues(r.commitIssues).Issues {
		named = append(named, i.Number)
	}
	return distinctInts(named), nil
}

// joinInts is nums in decimal, a comma between them.
func joinInts(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ", ")
}
