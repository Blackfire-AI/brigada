package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The tests below let a runner make the sync's second attempt, the one
// that finds the sync's own merge on the waiting ref (§7.1). The engine's
// clock stands still in them, so no attempt waits its backoff out by
// itself: a test clears the not-before of the attempt it runs and waits
// for that job by its id.

const syncPushCmd = "git fetch origin refs/brigada/land/staging && git push origin FETCH_HEAD:refs/heads/staging"

// newSyncEnv is a test env over remote, landing on staging by gate.
func newSyncEnv(t *testing.T, remote, gate string) *testEnv {
	t.Helper()
	markerDir(t)
	e := newTestEnv(t, engine.Config{Now: newManualClock().Now})
	e.seedProject(remote)
	e.setSyncGate(gate)
	return e
}

func (e *testEnv) setSyncGate(gate string) {
	e.t.Helper()
	e.setProjectSettings(`{"gate_push":"` + gate + `","land_target":"staging"}`)
}

// withLandRunner runs fn with a land runner up, and stops the runner
// before it returns, also when fn fails the test. It waits for the
// runner's last lease poll too: the engine finishes a poll whose caller
// has just gone, and it could take a job the test frees next, which no
// clock would then give back.
func (e *testEnv) withLandRunner(t *testing.T, script string, fn func()) {
	t.Helper()
	p := e.startLandRunner(t, script)
	defer func() {
		p.cancel()
		select {
		case <-p.done:
		case <-time.After(waitBudget):
			t.Error("the runner loop did not stop")
		}
		e.stopAPI() // returns once every open request has ended
		e.client.CloseIdleConnections()
		e.startAPI()
	}()
	fn()
}

// newSync submits the project's sync and returns its job.
func (e *testEnv) newSync(t *testing.T) int64 {
	t.Helper()
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key:       "sync:" + strconv.FormatInt(e.project, 10),
		ProjectID: e.project,
		Kind:      engine.KindSync,
		Mode:      engine.ModeFresh,
		Labels:    []string{"git"},
	})
	if err != nil || sr.Answer != engine.AnsCreated {
		t.Fatalf("submit the sync = %+v, %v; want it created", sr, err)
	}
	return sr.JobID
}

// queuedSync returns the one queued sync job.
func (e *testEnv) queuedSync(t *testing.T) int64 {
	t.Helper()
	id := e.int64Of("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE kind = 'sync' AND status = 'queued'")
	if id == 0 {
		t.Fatal("no sync is queued")
	}
	return id
}

// runSync lets a runner run the queued sync job to its end, whatever its
// backoff, and stops the runner.
func (e *testEnv) runSync(t *testing.T, job int64) *engine.JobInfo {
	t.Helper()
	e.mustExec("UPDATE jobs SET not_before = NULL WHERE id = ?", job)
	var info *engine.JobInfo
	e.withLandRunner(t, reviewScript(reviewApproveResult), func() {
		info = e.waitSyncEnd(job)
	})
	return info
}

func (e *testEnv) waitSyncEnd(job int64) *engine.JobInfo {
	e.t.Helper()
	return e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" || j.Status == "failed" })
}

// syncWait is what a waiting sync merge's record and needs-you line say.
type syncWait struct {
	commit, pushed, cmd string
	line                string // part of the needs-you reason
}

func askWait(what, commit string) syncWait {
	return syncWait{commit: commit, pushed: "waiting",
		line: "waits to push: " + what + " main into staging at " + commit + "; release: brigada push approve"}
}

func neverWait(commit string) syncWait {
	return syncWait{commit: commit, pushed: "local", cmd: syncPushCmd, line: "push by hand: " + syncPushCmd}
}

func (e *testEnv) syncState() string {
	e.t.Helper()
	return e.strOf("SELECT COALESCE(MAX(state), '') FROM land_syncs WHERE project_id = ?", e.project)
}

// assertSyncWaits checks the standing record, its needs-you line and that
// the commit is the one on the waiting ref.
func (e *testEnv) assertSyncWaits(t *testing.T, remote, when string, want syncWait) {
	t.Helper()
	read := func(col string) string {
		return e.strOf("SELECT COALESCE(MAX("+col+"), '') FROM land_syncs WHERE project_id = ?", e.project)
	}
	if state := read("state"); state != "waiting" {
		t.Fatalf("%s: sync state = %q, want waiting", when, state)
	}
	if c, p, cmd := read("merge_commit"), read("pushed"), read("push_cmd"); c != want.commit || p != want.pushed || cmd != want.cmd {
		t.Fatalf("%s: sync record = %q %q %q, want %q %q %q", when, c, p, cmd, want.commit, want.pushed, want.cmd)
	}
	if ref := remoteRefCommit(t, remote, landWaitRef("staging")); ref != want.commit {
		t.Fatalf("%s: waiting ref = %q, want %s", when, ref, want.commit)
	}
	info, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, it := range info.NeedsYou {
		if it.Kind == "project" && it.State == "waiting" && strings.Contains(it.Reason, want.line) {
			return
		}
	}
	t.Fatalf("%s: needs-you = %+v, want a line with %q", when, info.NeedsYou, want.line)
}

// approveSync approves the push, checks that a push-phase sync job
// queued, and returns it.
func (e *testEnv) approveSync(t *testing.T, remote string) int64 {
	t.Helper()
	if _, err := e.eng.PushApprove(e.ctx, remote); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	job := e.queuedSync(t)
	if p := e.strOf("SELECT prompt FROM jobs WHERE id = ?", job); !strings.Contains(p, `"push":true`) {
		t.Fatalf("the queued sync's prompt after the approve = %q, want the push mark", p)
	}
	return job
}

// approveSyncLands approves the waiting merge and checks that the push
// moves staging to it.
func (e *testEnv) approveSyncLands(t *testing.T, remote, commit string) {
	t.Helper()
	e.runSync(t, e.approveSync(t, remote))
	if got := remoteBranchCommit(t, remote, "staging"); got != commit {
		t.Fatalf("staging after the approve = %s, want the waiting commit %s", got, commit)
	}
	if state := e.syncState(); state != "current" {
		t.Fatalf("sync state after the approve = %q, want current", state)
	}
}

// pushWaitingByHand runs the recorded push command in the user's clone.
func pushWaitingByHand(t *testing.T, clone, remote, cmd string) {
	t.Helper()
	waiting := remoteRefCommit(t, remote, landWaitRef("staging"))
	c := exec.Command("sh", "-c", cmd)
	c.Dir = clone
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("run the recorded push %q: %v\n%s", cmd, err, out)
	}
	if got := remoteBranchCommit(t, remote, "staging"); got != waiting {
		t.Fatalf("staging after the hand push = %s, want %s", got, waiting)
	}
}

// holds reports whether the remote's commit has ancestor in its history.
func holds(t *testing.T, remote, commit, ancestor string) bool {
	t.Helper()
	bare := strings.TrimPrefix(remote, "file://")
	return strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", ancestor, commit)) == ancestor
}

// loseSyncRecord writes over the waiting record what the engine wrote
// before it kept it: behind_stack, with no merge.
func (e *testEnv) loseSyncRecord(t *testing.T) {
	t.Helper()
	e.mustExec(`UPDATE land_syncs SET state = 'behind_stack', merge_commit = '', pushed = '', push_cmd = '',
		conflict_files = '[]' WHERE project_id = ?`, e.project)
}

// TestRunnerSyncWaitingRecordSurvivesRetries: a merge or a fast-forward
// that waits at the push gate keeps its record and its needs-you line
// through the sync's own retries, which find it on the waiting ref, and
// under ask the approve still pushes it.
func TestRunnerSyncWaitingRecordSurvivesRetries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, gate string
		ff         bool
	}{
		{"merge under ask", "ask", false},
		{"merge under never", "never", false},
		{"fast-forward under ask", "ask", true},
		{"fast-forward under never", "never", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			setup, what := behindTargetRemote, "merge"
			if tc.ff {
				setup, what = releaseLikeRemote, "fast-forward"
			}
			remote, _, stagingHead, mainHead := setup(t)
			e := newSyncEnv(t, remote, tc.gate)
			e.runSync(t, e.newSync(t))
			commit := remoteRefCommit(t, remote, landWaitRef("staging"))
			if (commit == mainHead) != tc.ff {
				t.Fatalf("waiting commit = %q with main at %s, want a %s", commit, mainHead, what)
			}
			want := neverWait(commit)
			if tc.gate == "ask" {
				want = askWait(what, commit)
			}
			e.assertSyncWaits(t, remote, "after the first attempt", want)
			for _, when := range []string{"after the second attempt", "after the third attempt", "after the fourth attempt"} {
				e.runSync(t, e.queuedSync(t))
				e.assertSyncWaits(t, remote, when, want)
			}
			if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
				t.Fatalf("staging moved while the push waited: %s, want %s", got, stagingHead)
			}
			if tc.gate == "ask" {
				e.approveSyncLands(t, remote, commit)
			}
		})
	}
}

// landOnStaging drives a task based on staging to a landing that holds at
// the push gate, and returns the task and its commit.
func (e *testEnv) landOnStaging(t *testing.T, pushed string) (task int64, commit string) {
	t.Helper()
	task = e.seedTask("", `test "$(cat work.txt)" = hello`)
	e.mustExec("UPDATE tasks SET base_ref = 'staging' WHERE id = ?", task)
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	e.withLandRunner(t, reviewScript(reviewApproveResult), func() {
		commit = e.waitLanding(task, pushed)
		// The landing's job has a little left to do after the record.
		e.waitJob(e.landJobID(task), func(j *engine.JobInfo) bool { return j.Status == "done" })
	})
	return task, commit
}

// currentTargetRemote is a remote whose staging has a commit of its own
// and lacks none of main's.
func currentTargetRemote(t *testing.T) (remote, clone string) {
	t.Helper()
	remote = newRemote(t)
	clone = t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	commitStagingLanding(t, clone)
	git(t, clone, "push", "origin", "staging")
	return remote, clone
}

// TestRunnerSyncBehindWaitingLandingStaysBehindStack: a landing that
// waits at the gate still queues the sync behind it through the retries,
// and the approve releases the landing, after which the sync merges.
func TestRunnerSyncBehindWaitingLandingStaysBehindStack(t *testing.T) {
	t.Parallel()
	remote, _ := currentTargetRemote(t)
	e := newSyncEnv(t, remote, "ask")
	task, commit := e.landOnStaging(t, "waiting")
	mainHead := pushToMain(t, remote, "hotfix.txt", "hand merge\n")
	e.runSync(t, e.newSync(t))
	for _, when := range []string{"first", "second"} {
		if state := e.syncState(); state != "behind_stack" {
			t.Fatalf("sync state after the %s attempt = %q, want behind_stack", when, state)
		}
		if m := e.strOf("SELECT merge_commit FROM land_syncs WHERE project_id = ?", e.project); m != "" {
			t.Fatalf("the sync behind a landing records the merge %q, want none", m)
		}
		e.runSync(t, e.queuedSync(t))
	}

	sync := e.queuedSync(t)
	ures, err := e.eng.PushApprove(e.ctx, remote)
	if err != nil || ures.Released != 1 {
		t.Fatalf("PushApprove = %+v, %v; want the landing released", ures, err)
	}
	e.withLandRunner(t, reviewScript(reviewApproveResult), func() {
		e.waitLanding(task, "pushed")
		e.waitSyncEnd(sync) // woken by the settled stack
	})
	if got := remoteBranchCommit(t, remote, "staging"); got != commit {
		t.Errorf("staging = %s, want the landing %s", got, commit)
	}
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	e.assertSyncWaits(t, remote, "after the stack settled", askWait("merge", merge))
	if !holds(t, remote, merge, commit) || !holds(t, remote, merge, mainHead) {
		t.Errorf("the waiting merge %s does not hold the landing %s and main %s", merge, commit, mainHead)
	}
}

// TestRunnerSyncApproveReleasesHeldWork: a landing and a work job based
// on the target wait behind the sync's merge through a retry, and both go
// on once the approve pushed it.
func TestRunnerSyncApproveReleasesHeldWork(t *testing.T) {
	t.Parallel()
	remote, _, _, _ := behindTargetRemote(t)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	want := askWait("merge", merge)
	e.assertSyncWaits(t, remote, "after the first attempt", want)

	// The landing's task starts from main, which no sync holds; the other
	// starts from the target.
	const check = "cat task-*.txt | grep -q hello"
	landing := e.seedTask("", check)
	based := e.seedTask("", check)
	e.mustExec("UPDATE tasks SET base_ref = 'staging' WHERE id = ?", based)
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(landing, 1))
	e.submitWork(landing, prompt.ComposeWorkerPrompt(stackSpec, "", ""))
	work := e.submitWork(based, prompt.ComposeWorkerPrompt(stackSpec, "", ""))
	// heldJob: the job is queued and a lease poll passed it over for the sync.
	heldJob := func(job int64) bool {
		return job != 0 && e.int64Of("SELECT COUNT(*) FROM jobs WHERE id = ? AND status = 'queued' AND cap_held_at IS NOT NULL", job) == 1
	}
	retry := e.queuedSync(t)
	e.mustExec("UPDATE jobs SET not_before = NULL WHERE id = ?", retry)
	e.withLandRunner(t, stackReviewWorker, func() {
		e.waitSyncEnd(retry)
		e.waitUntil("the landing and the work job to be held behind the sync", func() bool {
			return heldJob(e.landJobID(landing)) && heldJob(work)
		})
	})
	e.assertSyncWaits(t, remote, "with work held behind it", want)

	push := e.approveSync(t, remote)
	e.withLandRunner(t, stackReviewWorker, func() {
		e.waitSyncEnd(push)
		for _, task := range []int64{landing, based} {
			commit := e.waitLanding(task, "waiting")
			if !holds(t, remote, commit, merge) {
				t.Errorf("task %d landed as %s, not on the sync's merge %s", task, commit, merge)
			}
		}
		// All but the plan's foreman turn, which no agent here serves.
		e.waitUntil("the jobs to end", func() bool {
			return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind <> 'foreman' AND status IN ('queued', 'leased', 'running')") == 0
		})
	})
	if got := remoteBranchCommit(t, remote, "staging"); got != merge {
		t.Errorf("staging = %s, want the approved merge %s", got, merge)
	}
}

// TestRunnerSyncHandPushEndsTheWait: under never the attempt after the
// user's push finds the target current and ends the wait, so once the gate
// is auto the next sync pushes at once. It holds too for a record that was
// lost and rebuilt before the push.
func TestRunnerSyncHandPushEndsTheWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{"pushed before the second attempt", false},
		{"pushed after a lost record was rebuilt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remote, clone, _, _ := behindTargetRemote(t)
			e := newSyncEnv(t, remote, "never")
			e.runSync(t, e.newSync(t))
			merge := remoteRefCommit(t, remote, landWaitRef("staging"))
			if tc.lost {
				e.loseSyncRecord(t)
				e.runSync(t, e.queuedSync(t))
			}
			e.assertSyncWaits(t, remote, "before the hand push", neverWait(merge))
			pushWaitingByHand(t, clone, remote, e.strOf("SELECT push_cmd FROM land_syncs WHERE project_id = ?", e.project))
			e.runSync(t, e.queuedSync(t))
			if state := e.syncState(); state != "current" {
				t.Fatalf("sync state after the hand push = %q, want current", state)
			}

			e.setSyncGate("auto")
			mainHead := pushToMain(t, remote, "later.txt", "later\n")
			e.runSync(t, e.newSync(t))
			if state := e.syncState(); state != "current" {
				t.Errorf("sync state under auto = %q, want current: it waited", state)
			}
			head := remoteBranchCommit(t, remote, "staging")
			if head == merge || !holds(t, remote, head, mainHead) {
				t.Errorf("staging = %s, want a pushed merge that holds main %s", head, mainHead)
			}
		})
	}
}

// TestRunnerSyncWaitingMergeStandsWhenDefaultMoves: a default branch that
// moves again while a merge waits changes neither the merge nor its
// record; the sync after the approve takes the rest.
func TestRunnerSyncWaitingMergeStandsWhenDefaultMoves(t *testing.T) {
	t.Parallel()
	remote, _, _, firstMain := behindTargetRemote(t)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	first := remoteRefCommit(t, remote, landWaitRef("staging"))
	secondMain := pushToMain(t, remote, "later.txt", "later\n")
	e.runSync(t, e.queuedSync(t))
	e.runSync(t, e.queuedSync(t))
	e.assertSyncWaits(t, remote, "after main moved", askWait("merge", first))
	if got := e.strOf("SELECT default_head FROM land_syncs WHERE project_id = ?", e.project); got != firstMain {
		t.Errorf("default_head = %s, want the merged head %s", got, firstMain)
	}
	e.approveSyncLands(t, remote, first)

	e.runSync(t, e.newSync(t))
	second := remoteRefCommit(t, remote, landWaitRef("staging"))
	if second == first || parentOf(t, remote, second) != first || !holds(t, remote, second, secondMain) {
		t.Fatalf("the next sync's merge = %s, want one of %s and main %s", second, first, secondMain)
	}
	e.assertSyncWaits(t, remote, "after the next sync", askWait("merge", second))
	e.approveSyncLands(t, remote, second)
}

// TestRunnerSyncWaitingRecordSurvivesHandPushedLanding: a landing the
// user pushed by hand reads local until a scan sees it. The merge a sync
// makes on top of it still keeps its record.
func TestRunnerSyncWaitingRecordSurvivesHandPushedLanding(t *testing.T) {
	t.Parallel()
	remote, clone := currentTargetRemote(t)
	e := newSyncEnv(t, remote, "never")
	task, commit := e.landOnStaging(t, "local")
	pushWaitingByHand(t, clone, remote, e.strOf("SELECT push_cmd FROM landings WHERE task_id = ?", task))
	mainHead := pushToMain(t, remote, "hotfix.txt", "hand merge\n")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	if parentOf(t, remote, merge) != commit || !holds(t, remote, merge, mainHead) {
		t.Fatalf("the sync's merge = %s, want one of the landing %s and main %s", merge, commit, mainHead)
	}
	for range 2 {
		e.runSync(t, e.queuedSync(t))
		if p, _, _, _, _ := e.landing(task); p != "local" {
			t.Fatalf("the landing reads %q, want local: the case is gone", p)
		}
		e.assertSyncWaits(t, remote, "after a retry", neverWait(merge))
	}
}

// TestRunnerSyncRebuildsOverwrittenRecord: a waiting merge whose record an
// older engine overwrote with behind_stack is recorded again by the next
// attempt, and the approve pushes it.
func TestRunnerSyncRebuildsOverwrittenRecord(t *testing.T) {
	t.Parallel()
	remote, _, _, _ := behindTargetRemote(t)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	e.loseSyncRecord(t)
	e.runSync(t, e.queuedSync(t))
	e.assertSyncWaits(t, remote, "after the attempt that rebuilds", askWait("merge", merge))
	e.approveSyncLands(t, remote, merge)
}

// TestRunnerSyncRebuildsRecordAfterRefusedApprove: an approve that branch
// protection refuses forgets the waiting merge while its ref still stands;
// the next attempt records it again, and an approve the remote takes
// pushes it.
func TestRunnerSyncRebuildsRecordAfterRefusedApprove(t *testing.T) {
	t.Parallel()
	remote, _, stagingHead, _ := behindTargetRemote(t)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	hook := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
	if err := writeExecutable(hook, []byte(`#!/bin/sh
while read old new ref; do
	if [ "$ref" = refs/heads/staging ]; then echo "protected branch" >&2; exit 1; fi
done
`)); err != nil {
		t.Fatal(err)
	}
	if info := e.runSync(t, e.approveSync(t, remote)); !strings.Contains(string(info.Result), "rejected") {
		t.Fatalf("the refused push ended %s with %s, want a rejected push", info.Status, info.Result)
	}
	if state := e.syncState(); state != "" {
		t.Fatalf("sync state after the refused push = %q, want the record forgotten", state)
	}
	e.runSync(t, e.queuedSync(t))
	e.assertSyncWaits(t, remote, "after the attempt that rebuilds", askWait("merge", merge))
	if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
		t.Fatalf("staging = %s, want it unmoved at %s", got, stagingHead)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	e.approveSyncLands(t, remote, merge)
}
