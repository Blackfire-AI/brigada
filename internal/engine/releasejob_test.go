package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The full ids a runner reports in these tests; releaseFull begins with
// releaseSHAAsked.
var (
	releaseFull = releaseSHAAsked + strings.Repeat("0", 40-len(releaseSHAAsked))
	releaseOld  = strings.Repeat("a", 40)
	releaseM    = strings.Repeat("c", 40)
)

// newReleaseJobEnv is a release env whose first runner runs release jobs;
// its second is an older one that does not know the kind.
func newReleaseJobEnv(t *testing.T) *issueEnv {
	t.Helper()
	e := newReleaseEnv(t)
	e.exec(`UPDATE runners SET capabilities = '["release"]' WHERE id = ?`, e.runner1)
	return e
}

func (ie *issueEnv) mustRequest() int64 {
	ie.t.Helper()
	res, err := ie.request()
	if err != nil {
		ie.t.Fatalf("request a release: %v", err)
	}
	return res.ReleaseID
}

func (ie *issueEnv) leaseRelease(release int64) *LeaseGrant {
	ie.t.Helper()
	g := ie.leaseGit(ie.runner1)
	if g == nil || g.Kind != KindRelease || g.Release == nil || g.Release.ID != release {
		ie.t.Fatalf("grant = %+v, want the job of release %d", g, release)
	}
	return g
}

// answerMerge leases the release's merge job and completes it with rec.
func (ie *issueEnv) answerMerge(release int64, rec ReleaseMergeRecord) {
	ie.t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		ie.t.Fatal(err)
	}
	if ans := ie.complete(ie.leaseRelease(release), Completion{Result: string(b)}); ans != AnsOK {
		ie.t.Fatalf("complete = %s", ans)
	}
}

func mergedRecord(release int64) ReleaseMergeRecord {
	return ReleaseMergeRecord{Outcome: ReleaseMerged, ResolvedSHA: releaseFull, OldDefaultHead: releaseOld,
		Commit: releaseM, Branch: ReleaseBranch(release)}
}

// settled reads the release's release_settled and fails unless it was
// recorded exactly once and the row agrees.
func (ie *issueEnv) settled(release int64) eventPayload {
	ie.t.Helper()
	where := "FROM events WHERE kind = 'release_settled' AND json_extract(payload, '$.release') = ?"
	if n := ie.int("SELECT COUNT(*) "+where, release); n != 1 {
		ie.t.Fatalf("release_settled events of release %d = %d, want 1", release, n)
	}
	var p eventPayload
	if err := json.Unmarshal([]byte(ie.str("SELECT payload "+where, release)), &p); err != nil {
		ie.t.Fatal(err)
	}
	if row := ie.str("SELECT state || '|' || outcome || '|' || reason FROM releases WHERE id = ?", release); row != "settled|"+p.Outcome+"|"+p.Reason {
		ie.t.Errorf("row = %q, want it settled as the event says: %s, %s", row, p.Outcome, p.Reason)
	}
	return p
}

func (ie *issueEnv) liveReleaseJobs() int64 {
	ie.t.Helper()
	return ie.int("SELECT COUNT(*) FROM jobs WHERE kind = 'release' AND status IN ('queued', 'leased', 'running')")
}

func (ie *issueEnv) sweepDue() bool {
	ie.t.Helper()
	var due bool
	err := ie.st.View(ie.ctx, func(tx *sql.Tx) error {
		var err error
		due, err = ie.eng.statusSweepDueTx(tx, ie.clock.Now())
		return err
	})
	if err != nil {
		ie.t.Fatal(err)
	}
	return due
}

// TestReleaseMergeMovesToCIWait: a candidate moves the release to ci_wait
// with M, its branch, the old head, the full id and the issue list stored
// and one release_merge_made; the grant names the row's branches, the
// project's own repository and the candidates of the settled releases, and
// a runner without the capability is never given the job.
func TestReleaseMergeMovesToCIWait(t *testing.T) {
	e := newReleaseJobEnv(t)
	e.exec("UPDATE projects SET transport_url = 'ssh://git@elsewhere.invalid/x/y.git' WHERE id = ?", e.project)
	old := e.held("settled")
	id := e.mustRequest()
	if g := e.leaseGit(e.runner2); g != nil {
		t.Fatalf("a runner that does not advertise release got %+v", g)
	}
	owner, repo, err := giteaParts(issueRepoGH)
	if err != nil {
		t.Fatal(err)
	}
	want := ReleaseIssues{Issues: []ReleaseIssue{{Number: 7, Commits: []ReleaseCommit{{SHA: "0123456789ab", Subject: "fix: it"}}}}, LeftOut: 3}
	rec := mergedRecord(id)
	rec.Issues = &want
	g := e.leaseRelease(id)
	if !reflect.DeepEqual(g.Release, &ReleaseGrant{ID: id, Phase: "merge", SHA: releaseSHAAsked, IssueRepo: owner + "/" + repo,
		StaleBranches: []string{ReleaseBranch(old)}}) || g.LandTarget != "staging" || g.DefaultBranch != "main" ||
		g.RepoURL != "ssh://git@elsewhere.invalid/x/y.git" || g.Agent != "" || g.Prompt != "" {
		t.Errorf("grant = %+v, release %+v", g, g.Release)
	}
	b, _ := json.Marshal(rec)
	if ans := e.complete(g, Completion{Result: string(b)}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	row := e.str(`SELECT state || '|' || resolved_sha || '|' || old_default_head || '|' || candidate_commit || '|' || candidate_branch FROM releases WHERE id = ?`, id)
	if wantRow := "ci_wait|" + releaseFull + "|" + releaseOld + "|" + releaseM + "|" + ReleaseBranch(id); row != wantRow {
		t.Errorf("row = %q, want %q", row, wantRow)
	}
	stored := e.str("SELECT commit_issues FROM releases WHERE id = ?", id)
	if wantJSON := `{"issues":[{"number":7,"commits":[{"sha":"0123456789ab","subject":"fix: it"}]}],"left_out":3}`; stored != wantJSON {
		t.Errorf("commit_issues = %s, want %s", stored, wantJSON)
	}
	if got := parseReleaseIssues(stored); !reflect.DeepEqual(got, want) {
		t.Errorf("commit_issues read back = %+v", got)
	}
	if at := e.str("SELECT ci_wait_started_at FROM releases WHERE id = ?", id); at != fmtTime(e.clock.Now()) {
		t.Errorf("the CI wait began at %q, want now", at)
	}
	var p eventPayload
	if err := json.Unmarshal([]byte(e.str("SELECT payload FROM events WHERE kind = 'release_merge_made'")), &p); err != nil {
		t.Fatal(err)
	}
	if p.Release != id || p.SHA != releaseFull || p.Commit != releaseM || p.Branch != ReleaseBranch(id) || p.DefaultBranch != "main" {
		t.Errorf("release_merge_made = %+v", p)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_settled'"); n != 0 || e.liveReleaseJobs() != 0 {
		t.Errorf("%d release_settled events and %d live jobs, want the release waiting", n, e.liveReleaseJobs())
	}
	if n := e.int("SELECT COUNT(*) FROM messages WHERE kind = 'worker_result'"); n != 0 {
		t.Errorf("%d worker results recorded for a job with no worker", n)
	}
}

// TestReleaseMergeOutcomesSettle: each outcome but a candidate settles the
// release at once and once, with its words, no retry and no
// release_merge_made, and a new request is accepted.
func TestReleaseMergeOutcomesSettle(t *testing.T) {
	many := make([]string, maxReleaseFiles+4)
	for i := range many {
		many[i] = fmt.Sprintf("f%d.txt", i)
	}
	hint := "`brigada init`"
	for _, c := range []struct {
		name          string
		rec           ReleaseMergeRecord
		present       string // the project's default branch when it completes, when changed
		outcome       string
		reason, never []string // what the words hold and what they do not
		files         int
		leftOut       int64
	}{
		{name: "conflict", rec: ReleaseMergeRecord{Outcome: ReleaseConflict, ResolvedSHA: releaseFull, Files: []string{"a.txt", "b\nc.txt"}},
			outcome: "conflict", reason: []string{"the merge conflicts in a.txt, b c.txt"}, files: 2},
		{name: "a long conflict", rec: ReleaseMergeRecord{Outcome: ReleaseConflict, ResolvedSHA: releaseFull, Files: many},
			outcome: "conflict", reason: []string{fmt.Sprintf("conflicts in %d files: f0.txt", len(many))}, files: maxReleaseFiles, leftOut: 4},
		{name: "not on target", rec: ReleaseMergeRecord{Outcome: ReleaseNotOnTarget, ResolvedSHA: releaseFull, Reason: "commit x is not in the land target staging"},
			outcome: "not_on_target", reason: []string{"not in the land target staging"}},
		{name: "unresolved", rec: ReleaseMergeRecord{Outcome: ReleaseNotOnTarget, Reason: releaseSHAAsked + " names no commit of the repository"},
			outcome: "not_on_target", reason: []string{releaseSHAAsked + " names no commit"}},
		{name: "already released", rec: ReleaseMergeRecord{Outcome: ReleaseAlreadyReleased, ResolvedSHA: releaseFull, Reason: "commit x is already in the default branch main"},
			outcome: "already_released", reason: []string{"already in the default branch"}},
		{name: "no default branch", rec: ReleaseMergeRecord{Outcome: ReleaseError, MissingBranches: []string{"main"}},
			outcome: "error", reason: []string{"the default branch main is not on the remote", "merged and pushed nothing", "a new request uses the project's present branches", hint}, never: []string{"staging"}},
		{name: "no default branch, another recorded since", rec: ReleaseMergeRecord{Outcome: ReleaseError, MissingBranches: []string{"main"}}, present: "trunk",
			outcome: "error", reason: []string{"the default branch main is not on the remote"}, never: []string{hint}},
		{name: "no land target", rec: ReleaseMergeRecord{Outcome: ReleaseError, MissingBranches: []string{"staging"}},
			outcome: "error", reason: []string{"the land target staging is not on the remote", "no landing has created it yet", "`brigada project set` changes land_target"}, never: []string{hint}},
		{name: "neither branch", rec: ReleaseMergeRecord{Outcome: ReleaseError, MissingBranches: []string{"staging", "main"}},
			outcome: "error", reason: []string{"the default branch main and the land target staging are not on the remote", hint, "`brigada project set`"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newReleaseJobEnv(t)
			id := e.mustRequest()
			if c.present != "" {
				e.exec("UPDATE projects SET default_branch = ? WHERE id = ?", c.present, e.project)
			}
			e.answerMerge(id, c.rec)
			p := e.settled(id)
			sha := c.rec.ResolvedSHA
			if sha == "" {
				sha = releaseSHAAsked
			}
			if p.Outcome != c.outcome || p.SHA != sha || p.Commit != "" || p.DefaultBranch != "main" || p.LandTarget != "staging" || p.Caller != "user" {
				t.Errorf("release_settled = %+v", p)
			}
			for _, w := range c.reason {
				if !strings.Contains(p.Reason, w) {
					t.Errorf("reason = %q, want %q in it", p.Reason, w)
				}
			}
			for _, w := range c.never {
				if strings.Contains(p.Reason, w) {
					t.Errorf("reason = %q, want no %q in it", p.Reason, w)
				}
			}
			if len(p.Files) != c.files || p.FilesLeftOut != c.leftOut {
				t.Errorf("%d files and %d left out, want %d and %d", len(p.Files), p.FilesLeftOut, c.files, c.leftOut)
			}
			if p.CommitIssues == nil || len(p.CommitIssues.Issues) != 0 || p.CommitIssues.LeftOut != 0 {
				t.Errorf("commit-named issues = %+v, want none", p.CommitIssues)
			}
			if row := e.str("SELECT resolved_sha || '|' || commit_issues || '|' || candidate_commit FROM releases WHERE id = ?", id); row != c.rec.ResolvedSHA+"|[]|" {
				t.Errorf("row = %q, want the resolved id %q, no issue list and no candidate", row, c.rec.ResolvedSHA)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_merge_made'"); n != 0 || e.liveReleaseJobs() != 0 {
				t.Errorf("%d release_merge_made events and %d live jobs, want none", n, e.liveReleaseJobs())
			}
			e.setting("land_target", `"staging"`)
			e.mustRequest()
		})
	}
}

// failMerge leases the release's job, fails it on kind and returns the
// retry's delay, 0 when none was queued.
func (ie *issueEnv) failMerge(release int64, kind string) time.Duration {
	ie.t.Helper()
	g := ie.leaseRelease(release)
	if ans := ie.complete(g, Completion{Error: "the remote hung up", ErrorKind: kind}); ans != AnsOK {
		ie.t.Fatalf("complete = %s", ans)
	}
	if ie.liveReleaseJobs() == 0 {
		return 0
	}
	if cur := ie.int("SELECT candidate_job FROM releases WHERE id = ?", release); cur == g.JobID || ie.str("SELECT status FROM jobs WHERE id = ?", cur) != statusQueued {
		ie.t.Errorf("candidate_job = %d after job %d failed, want the retry", cur, g.JobID)
	}
	at, err := parseTime(ie.str("SELECT not_before FROM jobs WHERE kind = 'release' AND status = 'queued'"))
	if err != nil {
		ie.t.Fatal(err)
	}
	return at.Sub(ie.clock.Now())
}

// TestReleaseMergeErrorsRetryThenSettle: an error of any kind retries on
// the infra backoff until the window is spent and then settles as error
// with its words. The run belongs to one release: the next one's first
// error waits the first delay again, right after or a day later.
func TestReleaseMergeErrorsRetryThenSettle(t *testing.T) {
	for _, kind := range []string{ErrorKindInfra, ""} {
		t.Run("kind "+kind, func(t *testing.T) {
			e := newReleaseJobEnv(t)
			id := e.mustRequest()
			start := e.clock.Now()
			for n := 1; ; n++ {
				d := e.failMerge(id, kind)
				if d == 0 {
					break
				}
				if d != infraDelayFor(n) {
					t.Fatalf("retry %d waits %s, want %s", n, d, infraDelayFor(n))
				}
				if n > 50 {
					t.Fatal("the errors are retried without end")
				}
				e.elapse(d)
			}
			if took := e.clock.Now().Sub(start); took <= infraRetryWindow {
				t.Errorf("settled after %s, inside the %s window", took, infraRetryWindow)
			}
			if p := e.settled(id); p.Outcome != "error" || !strings.Contains(p.Reason, "the remote hung up") || p.SHA != releaseSHAAsked {
				t.Errorf("release_settled = %+v", p)
			}
			for _, wait := range []time.Duration{0, 24 * time.Hour} {
				e.elapseJump(wait)
				next := e.mustRequest()
				if d := e.failMerge(next, kind); d != infraDelayFor(1) {
					t.Errorf("after %s the next release's first error waits %s, want %s", wait, d, infraDelayFor(1))
				}
				e.cancel(e.int("SELECT candidate_job FROM releases WHERE id = ?", next))
				e.mustSweep()
			}
		})
	}
}

// TestReleaseBadRecordsAreErrors: an answer the engine cannot accept is an
// error of the phase, retried like any other, and records nothing.
func TestReleaseBadRecordsAreErrors(t *testing.T) {
	for name, result := range map[string]string{
		"not JSON":            "merged",
		"unknown outcome":     `{"outcome":"rebased"}`,
		"another branch":      `{"outcome":"merged","resolved_sha":"` + releaseFull + `","commit":"c","old_default_head":"a","branch":"main"}`,
		"another commit":      `{"outcome":"not_on_target","resolved_sha":"` + releaseOld + `"}`,
		"a conflict unnamed":  `{"outcome":"conflict","resolved_sha":"` + releaseFull + `"}`,
		"a stranger's branch": `{"outcome":"error","missing_branches":["develop"]}`,
	} {
		e := newReleaseJobEnv(t)
		id := e.mustRequest()
		if ans := e.complete(e.leaseRelease(id), Completion{Result: result}); ans != AnsOK {
			t.Fatalf("%s: complete = %s", name, ans)
		}
		if row := e.str("SELECT state || '|' || resolved_sha FROM releases WHERE id = ?", id); row != "requested|" {
			t.Errorf("%s: row = %q, want the release unchanged", name, row)
		}
		if nb := e.str("SELECT not_before FROM jobs WHERE kind = 'release' AND status = 'queued'"); nb != fmtTime(e.clock.Now().Add(infraDelayFor(1))) {
			t.Errorf("%s: the retry waits until %s", name, nb)
		}
	}
}

// TestReleaseJobEndSettles: a merge job that ends without a completion
// settles its release once as error, with the job's own reason; a read
// path sees the sweep due until then, a new request is accepted and a
// completion that arrives later changes nothing.
func TestReleaseJobEndSettles(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(e *issueEnv, job int64)
		want string
	}{
		"a cancel": {func(e *issueEnv, job int64) { e.cancel(job) }, "the merge job %d was cancelled"},
		"the queue TTL": {func(e *issueEnv, job int64) {
			e.eng.cfg.QueueTTL = 2 * time.Minute
			e.expireLease()
			e.elapse(e.eng.cfg.QueueTTL + time.Minute)
		}, "queue TTL exceeded"},
		"spent lease attempts": {func(e *issueEnv, job int64) {
			e.eng.cfg.MaxAttempts = 1
			e.expireLease()
			if g := e.leaseGit(e.runner1); g != nil {
				t.Errorf("a job out of attempts was leased: %+v", g)
			}
		}, "runner lost 1 times"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReleaseJobEnv(t)
			id := e.mustRequest()
			g := e.leaseRelease(id)
			c.end(e, g.JobID)
			if name != "the queue TTL" { // its own sweep has settled the release
				if !e.sweepDue() {
					t.Error("no sweep is due for a live release whose job ended")
				}
				if n := e.int("SELECT COUNT(*) FROM releases WHERE state = 'settled'"); n != 0 {
					t.Error("the release settled before a sweep")
				}
				// The request itself sweeps: nothing in between settles it.
			}
			next := e.mustRequest()
			want := c.want
			if strings.Contains(want, "%d") {
				want = fmt.Sprintf(want, g.JobID)
			}
			if p := e.settled(id); p.Outcome != "error" || !strings.Contains(p.Reason, want) {
				t.Errorf("release_settled = %+v, want error with %q", p, want)
			}
			if e.sweepDue() {
				t.Error("a sweep is still due once the release settled")
			}
			events := e.int("SELECT COUNT(*) FROM events")
			b, _ := json.Marshal(mergedRecord(id))
			if ans := e.complete(g, Completion{Result: string(b)}); ans == AnsOK {
				t.Errorf("a late completion answered %s", ans)
			}
			e.mustSweep()
			if got := e.int("SELECT COUNT(*) FROM events"); got != events {
				t.Errorf("%d events after a late completion, want %d", got, events)
			}
			e.settled(id)
			if s := e.str("SELECT state FROM releases WHERE id = ?", next); s != "requested" {
				t.Errorf("the next release is %s", s)
			}
		})
	}
}

// TestReleaseLiveJobIsLeftAlone: a sweep settles no release whose merge job
// is queued, leased, or waiting out its backoff, and none is due for it.
func TestReleaseLiveJobIsLeftAlone(t *testing.T) {
	e := newReleaseJobEnv(t)
	id := e.mustRequest()
	check := func(when string) {
		t.Helper()
		e.mustSweep()
		if s := e.str("SELECT state FROM releases WHERE id = ?", id); s != "requested" || e.sweepDue() {
			t.Errorf("%s: the release is %s, sweep due %v; want it left alone", when, s, e.sweepDue())
		}
	}
	check("queued")
	g := e.leaseRelease(id)
	check("leased")
	if ans := e.release(e.runner1, g, "shutting down"); ans != AnsOK {
		t.Fatalf("release = %s", ans)
	}
	check("released by the runner")
	e.exec("UPDATE jobs SET released_by = NULL, released_until = NULL")
	if d := e.failMerge(id, ErrorKindInfra); d != infraDelayFor(1) {
		t.Fatalf("the retry waits %s", d)
	}
	check("in its backoff")
}

// TestReleaseOfARemovedProjectSettles: a removal with cancel cancels the
// merge job, the next sweep settles the release, and the project, back
// again, takes a new request.
func TestReleaseOfARemovedProjectSettles(t *testing.T) {
	e := newReleaseJobEnv(t)
	id := e.mustRequest()
	job := e.int("SELECT candidate_job FROM releases WHERE id = ?", id)
	if ans, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil || ans != AnsOK {
		t.Fatalf("remove the project = %s, %v", ans, err)
	}
	if !e.sweepDue() {
		t.Error("no sweep is due for the removed project's release")
	}
	e.mustSweep()
	e.mustSweep()
	if p := e.settled(id); p.Outcome != "error" || p.Reason != fmt.Sprintf("the merge job %d was cancelled", job) {
		t.Errorf("release_settled = %+v", p)
	}
	if e.liveReleaseJobs() != 0 || e.sweepDue() {
		t.Errorf("%d live jobs, sweep due %v; want nothing left", e.liveReleaseJobs(), e.sweepDue())
	}
	e.exec("UPDATE projects SET archived_at = NULL WHERE id = ?", e.project) // what a registration does to the row
	e.mustRequest()
}

// secondProjectJob queues a git job of another project.
func (ie *issueEnv) secondProjectJob() int64 {
	ie.t.Helper()
	ie.exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES ('https://example.invalid/other.git', 'main', '{"land_target":"next"}', 'claude', 'sonnet', ?, ?)`, seedTS, seedTS)
	p := ie.int("SELECT MAX(id) FROM projects")
	return ie.submit(SubmitParams{Key: syncKey(p), ProjectID: p, Kind: KindSync, Mode: ModeFresh, Labels: []string{"git"}}).JobID
}

// TestReleaseKeepsItsBranches: the land target is cleared and the default
// branch changed while the job is queued. The grant, the completion and
// its events name the row's branches, and no poll fails.
func TestReleaseKeepsItsBranches(t *testing.T) {
	e := newReleaseJobEnv(t)
	id := e.mustRequest()
	e.setting("land_target", "null")
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	second := e.secondProjectJob()
	g := e.leaseRelease(id)
	if g.LandTarget != "staging" || g.DefaultBranch != "main" {
		t.Errorf("grant branches = %s, %s; want the row's", g.LandTarget, g.DefaultBranch)
	}
	if next := e.leaseGit(e.runner1); next == nil || next.JobID != second {
		t.Errorf("the next poll = %+v, want job %d", next, second)
	}
	b, _ := json.Marshal(mergedRecord(id))
	if ans := e.complete(g, Completion{Result: string(b)}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	got := e.str(`SELECT r.state || '|' || json_extract(v.payload, '$.land_target') || '|' || json_extract(v.payload, '$.default_branch')
		FROM releases r, events v WHERE r.id = ? AND v.kind = 'release_merge_made'`, id)
	if got != "ci_wait|staging|main" {
		t.Errorf("completion recorded %q", got)
	}
}

// TestReleaseDeadJobFailsNoPoll: a queued release job that can no longer be
// handed out is ended by the walk, which goes on to the next project's job
// in the same poll.
func TestReleaseDeadJobFailsNoPoll(t *testing.T) {
	for name, change := range map[string]string{
		"settled":       "UPDATE releases SET state = 'settled', outcome = 'red', settled_at = created_at",
		"missing":       "DELETE FROM releases",
		"another phase": "UPDATE releases SET state = 'ci_wait'",
		"no payload":    "UPDATE jobs SET prompt = '' WHERE kind = 'release'",
	} {
		e := newReleaseJobEnv(t)
		id := e.mustRequest()
		job := e.int("SELECT candidate_job FROM releases WHERE id = ?", id)
		e.exec(change)
		second := e.secondProjectJob()
		if g := e.leaseGit(e.runner1); g == nil || g.JobID != second {
			t.Errorf("%s: the poll = %+v, want job %d", name, g, second)
		}
		if s := e.str("SELECT status FROM jobs WHERE id = ?", job); s != statusCancelled {
			t.Errorf("%s: the dead release job is %s", name, s)
		}
		if name == "no payload" { // the current job of a live release: settled as for any cancel
			e.mustSweep()
			if p := e.settled(id); p.Reason != fmt.Sprintf("the merge job %d was cancelled", job) {
				t.Errorf("%s: release_settled = %+v", name, p)
			}
		}
	}
}

// issueLine is a commit line naming issue n of repo.
func issueLine(word, repo string, n int) string { return fmt.Sprintf("%s %s%c%d", word, repo, '#', n) }

// TestReleaseIssuesNamed: only a whole qualified line of the own repository
// names an issue, a commit naming one twice counts once, the subject is one
// bounded line, and a list over the bound says how many it left out.
func TestReleaseIssuesNamed(t *testing.T) {
	const own = "acme/widget"
	sha := func(n int) string { return fmt.Sprintf("%040d", n) }
	got := ReleaseIssuesNamed([]ReleasedCommit{
		{sha(1), "one\x1b[31m\ttwo", "one\n\n" + issueLine("Refs", own, 5) + "\n" + issueLine("Closes", "ACME/Widget", 5) + "\n" + issueLine("Closes", own, 6)},
		{sha(2), strings.Repeat("s", 500), "x\n\n" + issueLine("Refs", own, 5)},
		{sha(3), "not", "x\n\n" + issueLine("Refs", "acme/other", 8) + "\n" + issueLine("Refs", "", 9) + "\nsee " + issueLine("Refs", own, 10)},
	}, own)
	short := ShortReleaseSHA(sha(1))
	want := ReleaseIssues{Issues: []ReleaseIssue{
		{5, []ReleaseCommit{{short, "one [31m two"}, {short, strings.Repeat("s", maxReleaseSubject)}}},
		{6, []ReleaseCommit{{short, "one [31m two"}}}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("issues = %+v, want %+v", got, want)
	}
	if none := ReleaseIssuesNamed([]ReleasedCommit{{sha(1), "s", "Refs " + string('#') + "9"}}, ""); len(none.Issues) != 0 {
		t.Errorf("a repository with no owner/repo named %+v", none)
	}

	var many []ReleasedCommit
	for i := range maxReleaseIssueCommits + 7 {
		many = append(many, ReleasedCommit{sha(i), "s", issueLine("Refs", own, 1+i%3)})
	}
	over := ReleaseIssuesNamed(many, own)
	kept := 0
	for _, i := range over.Issues {
		kept += len(i.Commits)
	}
	if kept != maxReleaseIssueCommits || over.LeftOut != 7 {
		t.Errorf("%d entries kept and %d left out, want %d and 7", kept, over.LeftOut, maxReleaseIssueCommits)
	}
	b, _ := json.Marshal(over)
	if back := parseReleaseIssues(string(b)); !reflect.DeepEqual(back, over) {
		t.Error("the stored list does not read back as it was")
	}
	if empty := parseReleaseIssues("[]"); empty.Issues == nil || len(empty.Issues) != 0 || empty.LeftOut != 0 {
		t.Errorf("the column's default reads as %+v, want no issues and none left out", empty)
	}
}
