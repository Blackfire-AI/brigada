package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A release request (07-review.md, "The release job"): the user asks for
// the land target at a commit to be released to the default branch. An
// accepted request is one row in releases, one release_requested event and
// the job of its merge phase (releasejob.go); a refused one records nothing.

// The states of a release (releases.state, §11). A release is live until
// it is settled, and a project has at most one live release.
const (
	releaseStateRequested = "requested" // accepted; no candidate commit yet
	releaseStateSettled   = "settled"   // over; releases.outcome says how
)

// The word of releases.requester, and of a release_requested's caller.
const releaseByUser = "user"

// The bounds of a request: the digits of its commit and the distinct
// issues it may name. The issue read as a whole takes issueCheckTimeout
// at most.
const (
	minReleaseSHA    = 7
	maxReleaseSHA    = 40
	maxReleaseIssues = 50
)

// ErrReleaseRefused marks every refusal of a release request: nothing was
// recorded. An unreadable tracker's is one too, and never wraps
// ErrIssueRead: the API answers the caller's refusal, never a status a
// client retries.
var ErrReleaseRefused = errors.New("the release request is refused")

// ErrReleaseLive is the refusal of a request while another release of the
// project is live; it is an ErrReleaseRefused too.
var ErrReleaseLive = fmt.Errorf("%w: a release is live", ErrReleaseRefused)

// releaseRefusal is one refusal: its text is the whole message.
type releaseRefusal struct {
	text string
	kind error
}

func (r *releaseRefusal) Error() string { return r.text }
func (r *releaseRefusal) Unwrap() error { return r.kind }

func refuseRelease(format string, args ...any) error {
	return &releaseRefusal{text: "release refused: " + fmt.Sprintf(format, args...), kind: ErrReleaseRefused}
}

// ReleaseRequest is one user call: the project, the commit and the issues
// the release carries.
type ReleaseRequest struct {
	Project int64
	SHA     string
	Issues  []int
}

// ReleaseRequested is an accepted request's answer: the release's id and
// its state.
type ReleaseRequested struct {
	ReleaseID int64  `json:"release_id"`
	State     string `json:"state"`
}

// releaseContext is what the checks read of the project: the branches the
// row records, and the forge the named issues are read from.
type releaseContext struct {
	landTarget    string
	defaultBranch string
	repo          string
	tracker       trackerSetting
}

// RequestRelease takes a release request. The settings and the
// live-release rule are checked first, then the named issues are read
// from the forge outside any transaction, and the write transaction
// checks the settings and the rule again before it records the row and
// its event and queues the merge phase. Both transactions follow a sweep,
// so a release whose job has just been cancelled settles before the
// live-release rule is read.
func (e *Engine) RequestRelease(ctx context.Context, in ReleaseRequest) (ReleaseRequested, error) {
	issues := distinctInts(in.Issues)
	var before releaseContext
	err := e.sweptView(ctx, func(tx *sql.Tx) error {
		var err error
		before, err = checkReleaseTx(tx, in, issues)
		return err
	})
	if err != nil {
		return ReleaseRequested{}, releaseError(err)
	}
	if err := e.checkReleaseIssues(ctx, before, issues); err != nil {
		return ReleaseRequested{}, err
	}
	if e.releaseBeforeWrite != nil {
		e.releaseBeforeWrite()
	}
	res := ReleaseRequested{State: releaseStateRequested}
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		if _, err := e.sweepTx(tx, e.cfg.Now()); err != nil {
			return err
		}
		rc, err := checkReleaseTx(tx, in, issues)
		if err != nil {
			return err
		}
		if len(issues) > 0 && (rc.tracker != before.tracker || rc.repo != before.repo) {
			return refuseRelease("the project's tracker changed while the issues were read; ask again")
		}
		res.ReleaseID, err = e.recordReleaseTx(tx, in, rc, issues)
		return err
	})
	if err != nil {
		return ReleaseRequested{}, releaseError(err)
	}
	return res, nil
}

// releaseError leaves a refusal's text whole and names the call on any
// other failure.
func releaseError(err error) error {
	if errors.Is(err, ErrReleaseRefused) {
		return err
	}
	return fmt.Errorf("request a release: %w", err)
}

// checkReleaseTx is every check of a request that reads no forge: the
// project's settings, the live-release rule and the request's own shape.
func checkReleaseTx(tx *sql.Tx, in ReleaseRequest, issues []int) (releaseContext, error) {
	var rc releaseContext
	if err := activeProjectTx(tx, in.Project); err != nil {
		return rc, err
	}
	s, err := projectApprovalTx(tx, in.Project)
	if err != nil {
		return rc, err
	}
	if s.GateRelease == GateNever {
		return rc, refuseRelease("the project's %s is %s; the user allows releases with brigada project set %s=%s or %s",
			SettingGateRelease, GateNever, SettingGateRelease, GateAsk, GateAuto)
	}
	if err := tx.QueryRow("SELECT repo_url, default_branch FROM projects WHERE id = ?", in.Project).Scan(&rc.repo, &rc.defaultBranch); err != nil {
		return rc, fmt.Errorf("read project %d: %w", in.Project, err)
	}
	rc.landTarget = s.LandTarget
	if rc.landTarget == "" || rc.landTarget == rc.defaultBranch {
		return rc, refuseRelease("nothing to release: approved work lands on the default branch %s itself (%s is unset or names it)",
			rc.defaultBranch, SettingLandTarget)
	}
	var live int64
	var state string
	err = tx.QueryRow("SELECT id, state FROM releases WHERE project_id = ? AND state <> ?", in.Project, releaseStateSettled).Scan(&live, &state)
	switch {
	case err == nil:
		return rc, &releaseRefusal{text: fmt.Sprintf("release refused: release %d of the project is live (%s); a project has one live release", live, state), kind: ErrReleaseLive}
	case !errors.Is(err, sql.ErrNoRows):
		return rc, fmt.Errorf("read the live release of project %d: %w", in.Project, err)
	}
	if !releaseSHA(in.SHA) {
		return rc, refuseRelease("sha must be a commit id of %d to %d hexadecimal digits", minReleaseSHA, maxReleaseSHA)
	}
	if len(issues) > maxReleaseIssues {
		return rc, refuseRelease("a release names at most %d issues, and this request names %d", maxReleaseIssues, len(issues))
	}
	for _, n := range issues {
		if n < 1 {
			return rc, refuseRelease("%d is not an issue number: an issue number is 1 or more", n)
		}
	}
	if s.RequireIssue && len(issues) == 0 {
		return rc, refuseRelease("%s is on for this project: name the issues the release carries", SettingRequireIssue)
	}
	rc.tracker, err = projectTrackerTx(tx, in.Project)
	return rc, err
}

// releaseSHA reports whether sha is 7 to 40 hexadecimal digits.
func releaseSHA(sha string) bool {
	if len(sha) < minReleaseSHA || len(sha) > maxReleaseSHA {
		return false
	}
	return strings.Trim(sha, "0123456789abcdefABCDEF") == ""
}

// checkReleaseIssues reads each named number once, in order, under one
// deadline over the whole read, and refuses the first that is no issue of
// the project's own tracker. A closed issue is accepted: the work a
// release carries has often closed it. Every failure but a missing number
// is a tracker that cannot be read, and refuses too.
func (e *Engine) checkReleaseIssues(ctx context.Context, rc releaseContext, issues []int) error {
	if len(issues) == 0 {
		return nil
	}
	unread := func(reason string) error {
		return refuseRelease("the tracker could not be read, so the issues could not be checked: %s", reason)
	}
	if err := trackerRefusal(rc.tracker.Kind, repoOnGitHub(rc.repo)); err != nil {
		return unread(issueReadReason(err))
	}
	bound := issueCheckTimeout
	if e.issueBound > 0 {
		bound = e.issueBound
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	for _, n := range issues {
		issue, err := e.fetchIssue(ctx, rc.tracker, rc.repo, n, false)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return unread(fmt.Sprintf("the read took longer than %s", bound))
		case ctx.Err() != nil:
			return unread("the request was cancelled")
		case errors.Is(err, ErrIssueNotFound):
			return refuseRelease("issue %d does not exist on the project's tracker", n)
		case err != nil:
			return unread(issueReadReason(err))
		case issue == nil:
			return unread("the tracker gave no answer")
		case issue.PullRequest:
			return refuseRelease("%d is a pull request, not an issue", n)
		}
	}
	return nil
}

// issueReadReason is a failed issue read's reason without the sentinel's
// words.
func issueReadReason(err error) string {
	return strings.TrimPrefix(err.Error(), ErrIssueRead.Error()+": ")
}

// recordReleaseTx writes an accepted request: the row in state requested,
// its release_requested event and the job of its merge phase.
func (e *Engine) recordReleaseTx(tx *sql.Tx, in ReleaseRequest, rc releaseContext, issues []int) (int64, error) {
	numbers := make([]int64, len(issues))
	for i, n := range issues {
		numbers[i] = int64(n)
	}
	payload := eventPayload{Caller: releaseByUser, SHA: in.SHA, IssueNumbers: numbers}
	now := e.cfg.Now()
	res, err := tx.Exec(`INSERT INTO releases (project_id, requester, requester_role_id, requester_address, sha, issues,
			land_target, default_branch, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Project, payload.Caller, nullIfZero(payload.RoleID), payload.From, in.SHA, issueLinesJSON(numbers),
		rc.landTarget, rc.defaultBranch, releaseStateRequested, fmtTime(now), fmtTime(now))
	if err != nil {
		return 0, fmt.Errorf("record the release: %w", err)
	}
	if payload.Release, err = res.LastInsertId(); err != nil {
		return 0, fmt.Errorf("record the release: %w", err)
	}
	if _, err := appendEventTx(tx, evReleaseRequested, in.Project, 0, 0, payload, now); err != nil {
		return 0, err
	}
	return payload.Release, e.queueReleaseJobTx(tx, in.Project, payload.Release, ReleasePhaseMerge, time.Time{}, now)
}

// distinctInts is nums without repeats, in the order they first appear.
func distinctInts(nums []int) []int {
	var out []int
	seen := map[int]bool{}
	for _, n := range nums {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
