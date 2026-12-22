package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// The release job (07-review.md, "The release job"): a task-less job of
// kind release on the key release:<project>, one phase of one release,
// leased by a runner like a sync. Its branches are the release row's, as
// the request recorded them, never the project's present settings: a
// change of land_target or of the default branch redirects no live
// release. This file queues, grants and completes the job; the settling
// of a release is releasesettle.go's.

// CapabilityRelease is the capability a runner advertises at register when
// it runs release jobs (§7.1, §12.3): only such a runner leases one, so an
// older runner, which does not know the kind, never takes it.
const CapabilityRelease = "release"

// The phases of a release job, as its payload and its grant name them.
const (
	ReleasePhaseMerge = "merge"
	ReleasePhasePush  = "push"
	ReleasePhaseAfter = "after"
)

// The states a merge phase's success and the last phase belong to
// (releases.state, §11).
const (
	releaseStateCIWait = "ci_wait"       // the candidate waits for green CI
	releaseStateAfter  = "after_release" // pushed; the after_release command is to run or runs
)

// releasePhase ties a phase to the state a release is in while it runs and
// to the releases column that names its current job. The column is
// rewritten in the transaction that queues a job, a retry's included.
type releasePhase struct {
	name, state, column string
}

var releasePhases = []releasePhase{
	{ReleasePhaseMerge, releaseStateRequested, "candidate_job"},
	{ReleasePhasePush, releaseStatePushing, "push_job"},
	{ReleasePhaseAfter, releaseStateAfter, "after_release_job"},
}

func releasePhaseNamed(name string) (releasePhase, bool) {
	i := slices.IndexFunc(releasePhases, func(p releasePhase) bool { return p.name == name })
	if i < 0 {
		return releasePhase{}, false
	}
	return releasePhases[i], true
}

// releaseKey is the one-live-job-per-key queue of a project's release.
func releaseKey(project int64) string { return fmt.Sprintf("release:%d", project) }

// ReleaseBranchPrefix begins the name of every candidate branch, and of no
// other branch brigada writes.
const ReleaseBranchPrefix = "brigada/release/"

// ReleaseBranch is the candidate branch of a release.
func ReleaseBranch(release int64) string { return fmt.Sprintf("%s%d", ReleaseBranchPrefix, release) }

// releasePayload is a release job's stored form: its prompt field carries
// this record instead of a worker prompt, as a sync's carries its own.
type releasePayload struct {
	Release int64  `json:"release"`
	Phase   string `json:"phase"`
}

// releasePayloadOf reads a job's payload; the zero payload, which names no
// release, when it holds none.
func releasePayloadOf(prompt string) releasePayload {
	var p releasePayload
	if json.Unmarshal([]byte(prompt), &p) != nil {
		return releasePayload{}
	}
	return p
}

// ReleaseGrant is the release's part of a release job's lease grant
// (§12.3); the branches are the grant's LandTarget and DefaultBranch.
type ReleaseGrant struct {
	ID    int64  `json:"id"`
	Phase string `json:"phase"`
	SHA   string `json:"sha"` // the commit as asked: 7 to 40 hexadecimal digits
	// IssueRepo is the project's own <owner>/<repo>, which a commit's
	// Refs and Closes lines must name: the grant's RepoURL may be another
	// transport. Empty when the repository names none, and then no line
	// names an issue.
	IssueRepo string `json:"issue_repo,omitempty"`
	// Commit is the recorded candidate M, for the push and the after phase,
	// and OldDefaultHead the default head M was merged onto, the push's
	// lease.
	Commit         string `json:"commit,omitempty"`
	OldDefaultHead string `json:"old_default_head,omitempty"`
	// AfterRelease is the after phase's command, the project's setting as it
	// was when the job was leased.
	AfterRelease string `json:"after_release,omitempty"`
	// StaleBranches are the candidate branches of the project's settled
	// releases, which the merge phase deletes from the remote.
	StaleBranches []string `json:"stale_branches,omitempty"`
}

// The outcomes a merge phase reports. All but merged are outcomes the
// release settles with.
const (
	ReleaseMerged          = "merged"
	ReleaseConflict        = "conflict"
	ReleaseNotOnTarget     = "not_on_target"
	ReleaseAlreadyReleased = "already_released"
	ReleaseError           = "error"
	ReleasePushed          = "pushed"
	ReleaseReleased        = "released"
	ReleaseDefaultMoved    = "default_moved"
	ReleasePushRefused     = "push_refused"
)

// ReleasePushRecord is the payload a push phase's completion carries. The
// completion's PushStarted and PushClear fields accompany it.
type ReleasePushRecord struct {
	Outcome              string `json:"outcome"`
	Commit               string `json:"commit"`
	DefaultBranch        string `json:"default_branch"`
	OldDefaultHead       string `json:"old_default_head"`
	Reason               string `json:"reason,omitempty"`
	MissingDefaultBranch bool   `json:"missing_default_branch,omitempty"`
}

// ReleaseMergeRecord is the payload a merge phase's completion carries.
type ReleaseMergeRecord struct {
	Outcome string `json:"outcome"`
	// ResolvedSHA is the full id of the commit asked for, in every answer
	// in which it resolved to one.
	ResolvedSHA    string         `json:"resolved_sha,omitempty"`
	OldDefaultHead string         `json:"old_default_head,omitempty"`
	Commit         string         `json:"commit,omitempty"` // the candidate M
	Branch         string         `json:"branch,omitempty"` // the branch M was pushed to
	Issues         *ReleaseIssues `json:"issues,omitempty"`
	// Files are a conflict's, bounded by BoundReleaseFiles.
	Files        []string `json:"files,omitempty"`
	FilesLeftOut int      `json:"files_left_out,omitempty"`
	// MissingBranches are, with the outcome error, the branches of the
	// grant the remote answered it does not have.
	MissingBranches []string `json:"missing_branches,omitempty"`
	Reason          string   `json:"reason,omitempty"` // the words of a refusal
}

// ReleaseIssues is what the released commits say of the project's issues
// (releases.commit_issues): each issue with the commits that name it, and
// how many commit entries the bound left out.
type ReleaseIssues struct {
	Issues  []ReleaseIssue `json:"issues"`
	LeftOut int            `json:"left_out"`
}

// ReleaseIssue is one issue and the commits that name it.
type ReleaseIssue struct {
	Number  int             `json:"number"`
	Commits []ReleaseCommit `json:"commits"`
}

// ReleaseCommit is one commit: its short id and its subject, one bounded
// line of repository text.
type ReleaseCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// ReleasedCommit is one commit of a release as the runner reads it.
type ReleasedCommit struct {
	SHA, Subject, Message string
}

// The bounds of what a release keeps of the repository's text: the commit
// entries of the issue list, the bytes of one subject, the conflicting
// paths and the bytes of one path, and the bytes of the reason.
const (
	maxReleaseIssueCommits = 100
	maxReleaseSubject      = 120
	maxReleaseFiles        = 50
	maxReleasePath         = 300
	maxReleaseReason       = 2000
	releaseShortSHA        = 12
)

// ShortReleaseSHA is the first 12 digits of a full commit id.
func ShortReleaseSHA(sha string) string {
	if len(sha) > releaseShortSHA {
		return sha[:releaseShortSHA]
	}
	return sha
}

// repoLine is repository text as one bounded line with no control
// characters.
func repoLine(s string, max int) string {
	return oneLine(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s), max)
}

// ReleaseIssuesNamed collects the issues the commits name with a line that
// is exactly `Refs <owner>/<repo>` or `Closes <owner>/<repo>`, a number
// sign and the number, for ownerRepo alone (issueLineNumber): a bare
// number and another repository's do not count. The list is bounded by
// commit entries, in the commits' order, and says how many it left out.
func ReleaseIssuesNamed(commits []ReleasedCommit, ownerRepo string) ReleaseIssues {
	out := ReleaseIssues{Issues: []ReleaseIssue{}}
	if ownerRepo == "" {
		return out
	}
	at := map[int]int{} // an issue's index in out.Issues
	entries := 0
	for _, c := range commits {
		var named []int
		for _, line := range strings.Split(c.Message, "\n") {
			if n, ok := issueLineNumber(line, ownerRepo, []string{"Refs", "Closes"}); ok {
				named = append(named, n)
			}
		}
		for _, n := range distinctInts(named) {
			if entries == maxReleaseIssueCommits {
				out.LeftOut++
				continue
			}
			entries++
			i, ok := at[n]
			if !ok {
				i = len(out.Issues)
				at[n] = i
				out.Issues = append(out.Issues, ReleaseIssue{Number: n})
			}
			out.Issues[i].Commits = append(out.Issues[i].Commits,
				ReleaseCommit{SHA: ShortReleaseSHA(c.SHA), Subject: repoLine(c.Subject, maxReleaseSubject)})
		}
	}
	return out
}

// parseReleaseIssues reads a stored commit_issues. The column's default,
// an empty array, is a release whose commits were never read: no issues
// and none left out. The ids and subjects are the runner's words, so each
// is made one bounded line again.
func parseReleaseIssues(stored string) ReleaseIssues {
	var out ReleaseIssues
	if json.Unmarshal([]byte(stored), &out) != nil {
		out = ReleaseIssues{}
	}
	if out.Issues == nil {
		out.Issues = []ReleaseIssue{}
	}
	for _, is := range out.Issues {
		for i, c := range is.Commits {
			is.Commits[i] = ReleaseCommit{SHA: repoLine(c.SHA, releaseShortSHA), Subject: repoLine(c.Subject, maxReleaseSubject)}
		}
	}
	return out
}

// BoundReleaseFiles keeps a conflict's first paths, each one bounded line,
// and says how many it left out.
func BoundReleaseFiles(files []string) (kept []string, leftOut int) {
	for _, f := range files {
		if len(kept) == maxReleaseFiles {
			return kept, len(files) - len(kept)
		}
		kept = append(kept, repoLine(f, maxReleasePath))
	}
	return kept, 0
}

// releaseRow is one release as the job and the settling read it.
type releaseRow struct {
	id, project                int64
	requester                  string
	roleID                     int64
	address                    string
	sha, resolved              string
	issues, commitIssues       string
	landTarget, defaultBranch  string
	oldHead                    string
	candidate, candidateBranch string
	state                      string
	ciResult, ciURL            string
	afterRelease               string
	pushUnclear                bool
	approvedGate               sql.NullString   // invalid until the user approved
	jobs                       map[string]int64 // the current job of each phase, by column
}

// releaseRowTx reads a release; nil when there is none.
func releaseRowTx(tx *sql.Tx, id int64) (*releaseRow, error) {
	r := &releaseRow{id: id}
	var merge, push, after int64
	err := tx.QueryRow(`SELECT project_id, requester, COALESCE(requester_role_id, 0), requester_address, sha, resolved_sha,
			issues, commit_issues, land_target, default_branch, old_default_head, candidate_commit, candidate_branch, state,
			ci_result, ci_url, after_release, push_unclear, approved_gate,
			COALESCE(candidate_job, 0), COALESCE(push_job, 0), COALESCE(after_release_job, 0)
		FROM releases WHERE id = ?`, id).
		Scan(&r.project, &r.requester, &r.roleID, &r.address, &r.sha, &r.resolved,
			&r.issues, &r.commitIssues, &r.landTarget, &r.defaultBranch, &r.oldHead, &r.candidate, &r.candidateBranch, &r.state,
			&r.ciResult, &r.ciURL, &r.afterRelease, &r.pushUnclear, &r.approvedGate, &merge, &push, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read release %d: %w", id, err)
	}
	r.jobs = map[string]int64{"candidate_job": merge, "push_job": push, "after_release_job": after}
	return r, nil
}

// queueReleaseJobTx queues one phase of a live release, leasable from
// notBefore (the zero time: at once), and names the job on the row as the
// phase's current one. A live job still on the key belongs to no live
// release, for a project has one: it is cancelled, so the submit never
// coalesces behind it. The after phase goes to a runner with the project's
// after_release_label, every other to one with git.
func (e *Engine) queueReleaseJobTx(tx *sql.Tx, project, release int64, phase string, notBefore, now time.Time) error {
	p, ok := releasePhaseNamed(phase)
	if !ok {
		return fmt.Errorf("queue release %d: no phase %q", release, phase)
	}
	if live, err := liveJobTx(tx, releaseKey(project)); err != nil {
		return err
	} else if live != nil {
		if _, err := e.cancelTx(tx, live, fmt.Sprintf("replaced by release %d", release), now); err != nil {
			return err
		}
	}
	label := "git"
	if phase == ReleasePhaseAfter {
		s, err := projectApprovalTx(tx, project)
		if err != nil {
			return err
		}
		if label = s.AfterReleaseLabel; label == "" {
			label = defaultAfterReleaseLabel
		}
	}
	payload, err := json.Marshal(releasePayload{Release: release, Phase: phase})
	if err != nil {
		return fmt.Errorf("encode the %s phase of release %d: %w", phase, release, err)
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:       releaseKey(project),
		ProjectID: project,
		Kind:      KindRelease,
		Mode:      ModeFresh,
		Prompt:    string(payload), // no worker
		Labels:    []string{label},
		NotBefore: notBefore,
	}, now)
	if err != nil {
		return fmt.Errorf("queue the %s phase of release %d: %w", phase, release, err)
	}
	if sr.Answer != AnsCreated {
		return fmt.Errorf("queue the %s phase of release %d: the submit answered %s", phase, release, sr.Answer)
	}
	if _, err := tx.Exec("UPDATE releases SET "+p.column+" = ?, updated_at = ? WHERE id = ?", sr.JobID, fmtTime(now), release); err != nil {
		return fmt.Errorf("name the %s job of release %d: %w", phase, release, err)
	}
	return nil
}

// releaseJobDeadTx is why a queued release job can no longer be handed
// out, "" while it can: its release is missing or settled, or is in
// another phase than the payload names. An after job is dead too when the
// release names another, or when it was leased before: its command is never
// run twice. The lease walk ends such a job and
// goes on: a grant's error would fail the poll of every project.
func releaseJobDeadTx(tx *sql.Tx, j *jobRow) (string, error) {
	p := releasePayloadOf(j.Prompt)
	r, err := releaseRowTx(tx, p.Release)
	switch {
	case err != nil:
		return "", err
	case r == nil:
		return "its release does not exist", nil
	case r.state == releaseStateSettled:
		return fmt.Sprintf("release %d is settled", r.id), nil
	}
	if phase, ok := releasePhaseNamed(p.Phase); !ok || phase.state != r.state {
		return fmt.Sprintf("release %d is %s, not in the phase %q", r.id, r.state, p.Phase), nil
	}
	if p.Phase == ReleasePhaseAfter {
		if current := r.jobs["after_release_job"]; current != j.ID {
			return fmt.Sprintf("the after_release job of release %d is job %d", r.id, current), nil
		}
		if j.FirstLeased != "" {
			return "the job was leased before, and an after_release command is never run twice", nil
		}
	}
	return "", nil
}

// releaseLeaseGrantTx builds the grant of a release job: the branches and
// the sha of the row, the project's own owner/repo, and the candidate
// branches the merge phase may delete. The walk has already ended a job
// releaseJobDeadTx refuses, so an error here is the store's.
func (e *Engine) releaseLeaseGrantTx(tx *sql.Tx, j *jobRow, owner int64, leaseID string, expires time.Time) (*LeaseGrant, error) {
	p := releasePayloadOf(j.Prompt)
	r, err := releaseRowTx(tx, p.Release)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("release job %d: release %d is gone", j.ID, p.Release)
	}
	var repo, transport string
	if err := tx.QueryRow("SELECT repo_url, COALESCE(NULLIF(transport_url, ''), repo_url) FROM projects WHERE id = ?", j.ProjectID).Scan(&repo, &transport); err != nil {
		return nil, fmt.Errorf("read the repo of release job %d: %w", j.ID, err)
	}
	grant := &ReleaseGrant{ID: r.id, Phase: p.Phase, SHA: r.sha}
	checkTimeout := 0
	switch p.Phase {
	case ReleasePhasePush:
		grant.Commit, grant.OldDefaultHead = r.candidate, r.oldHead
	case ReleasePhaseAfter:
		s, err := projectApprovalTx(tx, j.ProjectID)
		if err != nil {
			return nil, err
		}
		grant.Commit, grant.AfterRelease = r.candidate, s.AfterRelease
		if checkTimeout, err = projectCheckTimeoutTx(tx, j.ProjectID); err != nil {
			return nil, err
		}
	}
	if o, name, err := giteaParts(repo); err == nil {
		grant.IssueRepo = o + "/" + name
	}
	if p.Phase == ReleasePhaseMerge {
		if grant.StaleBranches, err = staleReleaseBranchesTx(tx, j.ProjectID); err != nil {
			return nil, err
		}
	}
	return &LeaseGrant{
		JobID:          j.ID,
		LeaseOwner:     owner,
		ProjectID:      j.ProjectID,
		Kind:           j.Kind,
		Mode:           j.Mode,
		Key:            j.Key,
		LeaseID:        leaseID,
		LeaseExpiresAt: expires,
		RepoURL:        transport,
		LandTarget:     r.landTarget,
		DefaultBranch:  r.defaultBranch,
		Release:        grant,
		Attempt:        j.Attempts + 1,

		CheckTimeoutMinutes: checkTimeout,
	}, nil
}

// staleReleaseBranchesTx names the candidate branch of each settled
// release of the project, whether or not the row records one: a run that
// lost its lease may have pushed a candidate nothing recorded.
func staleReleaseBranchesTx(tx *sql.Tx, project int64) ([]string, error) {
	rows, err := tx.Query("SELECT id FROM releases WHERE project_id = ? AND state = ? ORDER BY id", project, releaseStateSettled)
	if err != nil {
		return nil, fmt.Errorf("list the settled releases of project %d: %w", project, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list the settled releases of project %d: %w", project, err)
		}
		out = append(out, ReleaseBranch(id))
	}
	return out, rows.Err()
}

// releaseCompletedTx applies a release job's completion. One that is not
// the current job of a live release in its phase changes nothing.
func (e *Engine) releaseCompletedTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	p := releasePayloadOf(job.Prompt)
	phase, ok := releasePhaseNamed(p.Phase)
	r, err := releaseRowTx(tx, p.Release)
	if err != nil || r == nil || !ok || r.state != phase.state || r.jobs[phase.column] != job.ID {
		return err
	}
	switch phase.name {
	case ReleasePhasePush:
		return e.releasePushCompletedTx(tx, job, r, phase, c, now)
	case ReleasePhaseAfter:
		return e.releaseAfterCompletedTx(tx, job, r, c, now)
	}
	if c.Error != "" {
		return e.releasePhaseErrorTx(tx, job, r, phase, c.Error, now)
	}
	var rec ReleaseMergeRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		return e.releasePhaseErrorTx(tx, job, r, phase, "unreadable release record", now)
	}
	return e.releaseMergeTx(tx, job, r, phase, rec, now)
}

// releaseMergeTx applies the merge phase's answer: a candidate moves the
// release to ci_wait, every other outcome settles it. An answer the engine
// cannot accept is an error of the phase.
func (e *Engine) releaseMergeTx(tx *sql.Tx, job *jobRow, r *releaseRow, phase releasePhase, rec ReleaseMergeRecord, now time.Time) error {
	bad := func(format string, args ...any) error {
		return e.releasePhaseErrorTx(tx, job, r, phase, "the release record "+fmt.Sprintf(format, args...), now)
	}
	if rec.ResolvedSHA != "" && !strings.HasPrefix(strings.ToLower(rec.ResolvedSHA), strings.ToLower(r.sha)) {
		return bad("resolves %s to another commit, %s", r.sha, oneLine(rec.ResolvedSHA, 80))
	}
	settle := releaseSettlement{outcome: rec.Outcome, job: job.ID}
	switch rec.Outcome {
	case ReleaseMerged:
		if rec.ResolvedSHA == "" || rec.Commit == "" || rec.OldDefaultHead == "" || rec.Branch != ReleaseBranch(r.id) {
			return bad("of a merge names no resolved commit, candidate, old head or candidate branch")
		}
		return e.releaseMergedTx(tx, job, r, rec, now)
	case ReleaseConflict:
		if rec.ResolvedSHA == "" || len(rec.Files) == 0 {
			return bad("of a conflict names no resolved commit or no file")
		}
		files, cut := BoundReleaseFiles(rec.Files)
		settle.files, settle.filesLeftOut = files, rec.FilesLeftOut+cut
		settle.reason = "the merge conflicts in " + strings.Join(files, ", ")
		if settle.filesLeftOut > 0 {
			settle.reason = fmt.Sprintf("the merge conflicts in %d files: %s", len(files)+settle.filesLeftOut, strings.Join(files, ", "))
		}
	case ReleaseNotOnTarget, ReleaseAlreadyReleased:
		if rec.ResolvedSHA == "" && rec.Outcome == ReleaseAlreadyReleased {
			return bad("of a commit already released names no resolved commit")
		}
		settle.reason = rec.Reason
	case ReleaseError:
		var missing []string
		for _, b := range []string{r.defaultBranch, r.landTarget} {
			if slices.Contains(rec.MissingBranches, b) {
				missing = append(missing, b)
			}
		}
		if len(missing) == 0 {
			return bad("of a missing branch names none of the release's")
		}
		var present string
		if err := tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", r.project).Scan(&present); err != nil {
			return fmt.Errorf("read the default branch of project %d: %w", r.project, err)
		}
		settle.reason = missingReleaseBranchText(r, missing, present)
	default:
		return bad("has the unknown outcome %q", oneLine(rec.Outcome, 80))
	}
	if rec.ResolvedSHA != "" {
		if _, err := tx.Exec("UPDATE releases SET resolved_sha = ? WHERE id = ?", rec.ResolvedSHA, r.id); err != nil {
			return fmt.Errorf("record the commit of release %d: %w", r.id, err)
		}
	}
	return e.settleReleaseTx(tx, r.id, settle, now)
}

// releaseMergedTx records the candidate M: the release waits for CI from
// now (releaseci.go).
func (e *Engine) releaseMergedTx(tx *sql.Tx, job *jobRow, r *releaseRow, rec ReleaseMergeRecord, now time.Time) error {
	issues := ReleaseIssues{Issues: []ReleaseIssue{}}
	if rec.Issues != nil {
		issues = *rec.Issues
	}
	b, err := json.Marshal(issues)
	if err != nil {
		return fmt.Errorf("encode the issues of release %d: %w", r.id, err)
	}
	if _, err := tx.Exec(`UPDATE releases SET state = ?, resolved_sha = ?, old_default_head = ?, candidate_commit = ?,
			candidate_branch = ?, commit_issues = ?, ci_wait_started_at = ?, updated_at = ? WHERE id = ?`,
		releaseStateCIWait, rec.ResolvedSHA, rec.OldDefaultHead, rec.Commit, rec.Branch, string(b), fmtTime(now), fmtTime(now), r.id); err != nil {
		return fmt.Errorf("record the candidate of release %d: %w", r.id, err)
	}
	_, err = appendEventTx(tx, evReleaseMergeMade, r.project, 0, job.ID, eventPayload{
		Release: r.id, SHA: rec.ResolvedSHA, Commit: rec.Commit, Branch: rec.Branch,
		LandTarget: r.landTarget, DefaultBranch: r.defaultBranch}, now)
	return err
}

// missingReleaseBranchText words a release whose recorded branches the
// remote does not have: no retry helps, for the release keeps its
// branches. present is the project's default branch now.
func missingReleaseBranchText(r *releaseRow, missing []string, present string) string {
	var named, hints []string
	for _, b := range missing {
		if b == r.defaultBranch {
			named = append(named, "the default branch "+b)
			if present == b {
				hints = append(hints, "the project still records "+b+" as its default branch: run `brigada init` in the repository first, which corrects it")
			}
			continue
		}
		named = append(named, "the land target "+b)
		hints = append(hints, b+" was renamed or deleted, or no landing has created it yet (a landing creates a missing target): `brigada project set` changes land_target")
	}
	verb := "is"
	if len(named) > 1 {
		verb = "are"
	}
	text := fmt.Sprintf("%s %s not on the remote; this run merged and pushed nothing, and a new request uses the project's present branches",
		strings.Join(named, " and "), verb)
	if len(hints) > 0 {
		text += "; " + strings.Join(hints, "; ")
	}
	return text
}

// releasePhaseErrorTx answers a completion that carries an error, whatever
// its kind: the phase is queued again on the infra backoff until this
// release's own run of errors in this phase is spent (infraRunSpent),
// and then the release settles as error with the error's words.
func (e *Engine) releasePhaseErrorTx(tx *sql.Tx, job *jobRow, r *releaseRow, phase releasePhase, why string, now time.Time) error {
	// A record the engine refused is stored as the runner reported it; the
	// error joins it, so the streak reads this attempt as one.
	if _, err := tx.Exec("UPDATE jobs SET result = json_set(result, '$.error', ?) WHERE id = ?", why, job.ID); err != nil {
		return fmt.Errorf("record the error of release job %d: %w", job.ID, err)
	}
	streak, err := releaseErrorStreakTx(tx, r.project, r.id, phase.name)
	if err != nil {
		return err
	}
	if infraRunSpent(streak) {
		return e.settleReleaseTx(tx, r.id, releaseSettlement{outcome: ReleaseError, job: job.ID,
			reason: fmt.Sprintf("the %s phase kept failing past its %s retry window: %s", phase.name, capText(infraRetryWindow), boundNote(why))}, now)
	}
	return e.queueReleaseJobTx(tx, r.project, r.id, phase.name, now.Add(infraDelayFor(streak)), now)
}

// releaseErrorStreakTx measures the run of consecutive errors of one
// release in one phase, newest first.
// The key is every release's of the project, so the jobs of another
// release or phase are passed over: each starts from nothing. So does the
// push after an approval: the push jobs queued before the release's newest
// one do not count.
func releaseErrorStreakTx(tx *sql.Tx, project, release int64, phase string) (n int, err error) {
	var approved string
	if phase == ReleasePhasePush {
		if approved, err = releaseApprovedAtTx(tx, project, release); err != nil {
			return 0, err
		}
	}
	rows, err := tx.Query("SELECT prompt, COALESCE(result, ''), created_at FROM jobs WHERE key = ? AND kind = ? ORDER BY id DESC",
		releaseKey(project), string(KindRelease))
	if err != nil {
		return 0, fmt.Errorf("read the jobs of release %d: %w", release, err)
	}
	defer rows.Close()
	for rows.Next() {
		var prompt, stored, created string
		if err := rows.Scan(&prompt, &stored, &created); err != nil {
			return 0, fmt.Errorf("read the jobs of release %d: %w", release, err)
		}
		if releasePayloadOf(prompt) != (releasePayload{Release: release, Phase: phase}) {
			continue
		}
		if jobErrorText(stored) == "" || created < approved {
			break
		}
		n++
	}
	return n, rows.Err()
}

// jobErrorText is the error a job's stored result carries, "" for none.
func jobErrorText(stored string) string {
	var w struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(stored), &w) != nil {
		return ""
	}
	return w.Error
}
