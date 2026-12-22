package runner

import (
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/landing"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// A waiting ref ahead of the target that holds nothing recorded (§7.1):
// the runner that pushed it was lost before it reported. The engine marks
// the ref stale, the next attempt drops it, and what was on it is made
// again; a ref that holds something recorded is left alone.

// syncEnvWithClock is newSyncEnv with the engine's clock, for the tests
// that expire a lease.
func syncEnvWithClock(t *testing.T, remote, gate string) (*testEnv, *manualClock) {
	t.Helper()
	markerDir(t)
	clk := newManualClock()
	e := newTestEnv(t, engine.Config{Now: clk.Now})
	e.seedProject(remote)
	e.setSyncGate(gate)
	return e, clk
}

// loseLeases moves the clock past every lease and sweeps.
func (e *testEnv) loseLeases(t *testing.T, clk *manualClock) {
	t.Helper()
	clk.Advance(e.eng.LeaseTTL() + time.Second)
	if _, err := e.eng.Sweep(e.ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE status IN ('leased', 'running')"); n != 0 {
		t.Fatalf("jobs still leased = %d, want every lease expired", n)
	}
}

// registerByHand is a runner the test plays itself.
func (e *testEnv) registerByHand(t *testing.T, name string) int64 {
	t.Helper()
	owner, err := e.eng.Register(e.ctx, name, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

// leaseByHand leases the next git job, which must be of kind.
func (e *testEnv) leaseByHand(t *testing.T, owner int64, kind engine.Kind) *engine.LeaseGrant {
	t.Helper()
	if kind == engine.KindSync {
		e.mustExec("UPDATE jobs SET not_before = NULL WHERE kind = 'sync' AND status = 'queued'")
	}
	g, err := e.eng.Lease(e.ctx, owner, nil, []string{"git"})
	if err != nil || g == nil || g.Kind != kind {
		t.Fatalf("lease the %s job = %+v, %v; live jobs: %s", kind, g, err,
			e.strOf("SELECT group_concat(id || ' ' || kind || ' ' || status || ' by ' || COALESCE(lease_owner, 0)) FROM jobs WHERE status IN ('queued', 'leased', 'running')"))
	}
	return g
}

func (e *testEnv) completeByHand(t *testing.T, g *engine.LeaseGrant, c engine.Completion) engine.Answer {
	t.Helper()
	ans, err := e.eng.Complete(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, c)
	if err != nil {
		t.Fatalf("complete job %d: %v", g.JobID, err)
	}
	return ans
}

// approvedTasks drives n tasks to their approving reviews and leaves their
// landings held at the land gate, then sets the push gate. LandApprove
// queues each landing.
func (e *testEnv) approvedTasks(t *testing.T, gate string, n int) []int64 {
	t.Helper()
	e.setProjectSettings(`{"gate_land":"ask","gate_push":"` + gate + `","land_target":"staging"}`)
	var tasks []int64
	for range n {
		task := e.seedTask("", "cat task-*.txt | grep -q hello")
		setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
		e.submitWork(task, prompt.ComposeWorkerPrompt(stackSpec, "", ""))
		e.withLandRunner(t, stackReviewWorker, func() {
			e.waitUntil("the landing to be held at the land gate", func() bool {
				return e.int64Of("SELECT COUNT(*) FROM land_holds WHERE task_id = ? AND state = 'held'", task) == 1
			})
		})
		tasks = append(tasks, task)
	}
	e.setSyncGate(gate)
	return tasks
}

func (e *testEnv) approveLanding(t *testing.T, task int64) {
	t.Helper()
	if d, err := e.eng.LandApprove(e.ctx, e.project, task, false); err != nil || !d.Released {
		t.Fatalf("approve the landing of task %d = %+v, %v", task, d, err)
	}
}

// pushSquashByHand does what the land runner of g does up to its report:
// the squash of the one granted task on onto, the batch's publication
// intent, and the push to the waiting ref. It returns the squash.
func (e *testEnv) pushSquashByHand(t *testing.T, clone string, g *engine.LeaseGrant, onto string) string {
	t.Helper()
	if !g.LandBatch || len(g.LandMembers) != 1 {
		t.Fatalf("land grant = %+v, want a batch of one", g)
	}
	m := g.LandMembers[0]
	git(t, clone, "fetch", "origin")
	git(t, clone, "checkout", "--detach", onto)
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "merge", "--squash", "origin/"+m.Branch)
	msg, _ := landing.Message(landing.Task{ID: m.TaskID, Title: "a task", Branch: m.Branch, Head: m.ApprovedHead, CommitMessage: "feat: work"})
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", msg)
	squash := strings.TrimSpace(git(t, clone, "rev-parse", "HEAD"))
	intent, err := json.Marshal(landIntentJSON{TaskID: m.TaskID, ApprovedHead: m.ApprovedHead, BaseRef: m.BaseRef,
		Commit: squash, CheckPassed: true, Intent: "waiting", Position: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ans, err := e.eng.LandProgress(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, []json.RawMessage{intent}); err != nil || ans != engine.AnsOK {
		t.Fatalf("report the intent = %s, %v", ans, err)
	}
	git(t, clone, "push", "origin", squash+":"+landWaitRef("staging"))
	return squash
}

// squashReport is the completion of pushSquashByHand's landing.
func squashReport(t *testing.T, g *engine.LeaseGrant, squash string) engine.Completion {
	t.Helper()
	b, err := json.Marshal(landBatchJSON{Batch: true, Members: []landMemberJSON{{
		TaskID: g.LandMembers[0].TaskID, Outcome: landMemberLanded,
		Record: &landRecordJSON{TargetBranch: "staging", Commit: squash, CheckPassed: true, Pushed: "waiting"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return engine.Completion{Result: string(b)}
}

// loseLanding leases task's landing on a current target, pushes its squash
// to the waiting ref, moves main, queues a sync, and loses the runner.
func (e *testEnv) loseLanding(t *testing.T, clk *manualClock, remote, clone string, task int64) (g *engine.LeaseGrant, squash string) {
	t.Helper()
	e.approveLanding(t, task)
	lost := e.registerByHand(t, "lost")
	if ans := e.completeByHand(t, e.leaseByHand(t, lost, engine.KindSync), engine.Completion{Result: `{"outcome":"current"}`}); ans != engine.AnsOK {
		t.Fatalf("complete the first sync: %s", ans)
	}
	g = e.leaseByHand(t, lost, engine.KindLand)
	squash = e.pushSquashByHand(t, clone, g, "origin/staging")
	pushToMain(t, remote, "hotfix.txt", "hand merge\n")
	e.newSync(t)
	e.loseLeases(t, clk)
	return g, squash
}

// syncUntilWaiting runs the sync's attempts until its own merge waits.
func (e *testEnv) syncUntilWaiting(t *testing.T, remote string) string {
	t.Helper()
	const attempts = 4
	for range attempts {
		e.runSync(t, e.queuedSync(t))
		if e.syncState() == "waiting" {
			return remoteRefCommit(t, remote, landWaitRef("staging"))
		}
	}
	t.Fatalf("sync state after %d attempts = %q with the waiting ref at %s, want the sync's own merge waiting",
		attempts, e.syncState(), remoteRefCommit(t, remote, landWaitRef("staging")))
	return ""
}

// assertMergeOfMain checks that commit merges main into staging, and
// holds nothing of what was on the ref before.
func assertMergeOfMain(t *testing.T, remote, commit, dropped string) {
	t.Helper()
	parents := strings.Fields(git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "log", "-1", "--format=%P", commit))
	staging, main := remoteBranchCommit(t, remote, "staging"), remoteBranchCommit(t, remote, "main")
	if len(parents) != 2 || parents[0] != staging || parents[1] != main {
		t.Fatalf("the waiting merge's parents = %v, want [%s %s]", parents, staging, main)
	}
	if commit == dropped || holds(t, remote, commit, dropped) {
		t.Fatalf("the waiting merge %s holds the dropped %s", commit, dropped)
	}
}

// landAfterMerge releases the waiting merge as the gate provides and runs
// the landings to the gate, each recorded with the push state gate leaves.
func (e *testEnv) landAfterMerge(t *testing.T, remote, clone, gate, merge string, tasks ...int64) {
	t.Helper()
	pushed := "waiting"
	var sync int64
	if gate == "never" {
		pushed = "local"
		pushWaitingByHand(t, clone, remote, e.strOf("SELECT push_cmd FROM land_syncs WHERE project_id = ?", e.project))
		sync = e.queuedSync(t)
		e.mustExec("UPDATE jobs SET not_before = NULL WHERE id = ?", sync)
	} else {
		sync = e.approveSync(t, remote)
	}
	e.withLandRunner(t, stackReviewWorker, func() {
		e.waitSyncEnd(sync)
		for _, task := range tasks {
			e.waitLanding(task, pushed)
		}
		e.waitUntil("the jobs to end", func() bool {
			return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind <> 'foreman' AND status IN ('queued', 'leased', 'running')") == 0
		})
	})
	if got := remoteBranchCommit(t, remote, "staging"); got != merge {
		t.Errorf("staging = %s, want the sync's merge %s", got, merge)
	}
	onRef, err := landing.LandedCommits(e.ctx, strings.TrimPrefix(remote, "file://"), landWaitRef("staging"))
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		_, commit, _, _, _ := e.landing(task)
		if got := onRef[task]; len(got) != 1 || got[0].SHA != commit {
			t.Errorf("the waiting ref holds task %d as %+v, want its landing %s once", task, got, commit)
		}
		if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'task_landed' AND task_id = ?", task); n != 1 {
			t.Errorf("task %d landed %d times, want once", task, n)
		}
	}
}

// TestRunnerSyncDropsALostLandingsUnrecordedRef: a land runner is lost
// between its push to the waiting ref and its report, while a sync is
// queued. The sync does not stay behind a ref that nobody recorded: the
// ref is dropped, the sync's merge waits and reaches the target, and the
// landing is made again, once, and another landing with it.
func TestRunnerSyncDropsALostLandingsUnrecordedRef(t *testing.T) {
	t.Parallel()
	for _, gate := range []string{"ask", "never"} {
		t.Run(gate, func(t *testing.T) {
			t.Parallel()
			remote, clone := currentTargetRemote(t)
			e, clk := syncEnvWithClock(t, remote, gate)
			tasks := e.approvedTasks(t, gate, 2)
			_, squash := e.loseLanding(t, clk, remote, clone, tasks[0])
			e.approveLanding(t, tasks[1])

			merge := e.syncUntilWaiting(t, remote)
			assertMergeOfMain(t, remote, merge, squash)
			want := askWait("merge", merge)
			if gate == "never" {
				want = neverWait(merge)
			}
			e.assertSyncWaits(t, remote, "after the drop", want)
			e.landAfterMerge(t, remote, clone, gate, merge, tasks...)
		})
	}
}

// mergeByHand is a sync runner's merge of main into staging, made in the
// test's clone.
func mergeByHand(t *testing.T, clone string) string {
	t.Helper()
	git(t, clone, "fetch", "origin")
	git(t, clone, "checkout", "--detach", "origin/staging")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "merge", "--no-ff", "-m", "a lost runner's merge", "origin/main")
	return strings.TrimSpace(git(t, clone, "rev-parse", "HEAD"))
}

// TestRunnerSyncDropsALostSyncsUnrecordedMerge: a sync's runner is lost
// between the push of its own merge to the waiting ref and its report.
// The merge is made again, waits, and the approve lands it.
func TestRunnerSyncDropsALostSyncsUnrecordedMerge(t *testing.T) {
	t.Parallel()
	remote, clone, _, _ := behindTargetRemote(t)
	e, clk := syncEnvWithClock(t, remote, "ask")
	job := e.newSync(t)
	e.leaseByHand(t, e.registerByHand(t, "lost"), engine.KindSync)
	lost := mergeByHand(t, clone)
	git(t, clone, "push", "origin", lost+":"+landWaitRef("staging"))
	e.loseLeases(t, clk)
	if got := e.queuedSync(t); got != job {
		t.Fatalf("queued sync = %d, want the lost one %d", got, job)
	}

	merge := e.syncUntilWaiting(t, remote)
	assertMergeOfMain(t, remote, merge, lost)
	e.assertSyncWaits(t, remote, "after the drop", askWait("merge", merge))
	e.approveSyncLands(t, remote, merge)
}

// TestRunnerSyncLatePushAfterTheDrop: the lost runner's push reaches the
// remote only after the next attempt dropped the ref, and refuses that
// attempt's own push. The state settles itself, and nothing lands twice.
func TestRunnerSyncLatePushAfterTheDrop(t *testing.T) {
	t.Parallel()
	// dropThenLatePush is the attempt that drops the marked ref and then
	// finds late on it when it pushes its own merge.
	dropThenLatePush := func(t *testing.T, e *testEnv, remote, late string) {
		t.Helper()
		for range 3 {
			if e.int64Of("SELECT COUNT(*) FROM stale_land_refs") > 0 {
				break
			}
			e.runSync(t, e.queuedSync(t))
		}
		g := e.leaseByHand(t, e.registerByHand(t, "refused"), engine.KindSync)
		if !g.DropWaitingRef {
			t.Fatalf("sync grant = %+v, want the drop", g)
		}
		git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "update-ref", landWaitRef("staging"), late)
		if ans := e.completeByHand(t, g, engine.Completion{
			Error: "! [rejected] (non-fast-forward)", StaleDropped: "staging"}); ans != engine.AnsOK {
			t.Fatalf("complete the refused sync: %s", ans)
		}
	}
	t.Run("a landing", func(t *testing.T) {
		t.Parallel()
		remote, clone := currentTargetRemote(t)
		e, clk := syncEnvWithClock(t, remote, "ask")
		task := e.approvedTasks(t, "ask", 1)[0]
		_, squash := e.loseLanding(t, clk, remote, clone, task)
		dropThenLatePush(t, e, remote, squash)
		merge := e.syncUntilWaiting(t, remote)
		assertMergeOfMain(t, remote, merge, squash)
		// Later still, the push is no fast-forward of the sync's merge.
		c := exec.Command("git", "push", "origin", squash+":"+landWaitRef("staging"))
		c.Dir = clone
		if out, err := c.CombinedOutput(); err == nil {
			t.Fatalf("the late push over the merge went through: %s", out)
		}
		e.landAfterMerge(t, remote, clone, "ask", merge, task)
	})
	t.Run("a sync", func(t *testing.T) {
		t.Parallel()
		remote, clone, _, _ := behindTargetRemote(t)
		e, clk := syncEnvWithClock(t, remote, "ask")
		e.newSync(t)
		e.leaseByHand(t, e.registerByHand(t, "lost"), engine.KindSync)
		lost := mergeByHand(t, clone)
		git(t, clone, "push", "origin", lost+":"+landWaitRef("staging"))
		e.loseLeases(t, clk)
		dropThenLatePush(t, e, remote, lost)
		merge := e.syncUntilWaiting(t, remote)
		assertMergeOfMain(t, remote, merge, lost)
		e.approveSyncLands(t, remote, merge)
	})
}

// TestRunnerSyncLateReportAfterTheDrop: the lost land runner comes back
// after the ref was dropped and reports the squash that was on it. The
// report is refused, so no landing waits with a commit the remote no
// longer holds, and the queued job makes the landing once.
func TestRunnerSyncLateReportAfterTheDrop(t *testing.T) {
	t.Parallel()
	remote, clone := currentTargetRemote(t)
	e, clk := syncEnvWithClock(t, remote, "ask")
	task := e.approvedTasks(t, "ask", 1)[0]
	g, squash := e.loseLanding(t, clk, remote, clone, task)
	merge := e.syncUntilWaiting(t, remote)
	if ans := e.completeByHand(t, g, squashReport(t, g, squash)); ans != engine.AnsLost {
		t.Errorf("the late report = %s, want %s", ans, engine.AnsLost)
	}
	if _, commit, _, _, ok := e.landing(task); ok {
		t.Fatalf("a landing waits with the dropped commit %s", commit)
	}
	e.landAfterMerge(t, remote, clone, "ask", merge, task)
}

// assertRefKept runs the sync n more times and checks after each that the
// waiting ref still holds commit and is not marked stale.
func (e *testEnv) assertRefKept(t *testing.T, remote, commit string, n int) {
	t.Helper()
	for i := range n {
		e.runSync(t, e.queuedSync(t))
		if got := remoteRefCommit(t, remote, landWaitRef("staging")); got != commit {
			t.Fatalf("waiting ref after attempt %d = %q, want it kept at %s", i+1, got, commit)
		}
		if m := e.int64Of("SELECT COUNT(*) FROM stale_land_refs"); m != 0 {
			t.Fatalf("stale marks after attempt %d = %d, want none", i+1, m)
		}
	}
}

// TestRunnerSyncKeepsARecordedRef: a waiting ref that holds a recorded
// landing, a recorded sync merge, or a sync merge whose lost record can be
// rebuilt is never dropped. A record of another state or of another target
// is written over by one attempt and the merge rebuilt by the next.
func TestRunnerSyncKeepsARecordedRef(t *testing.T) {
	t.Parallel()
	t.Run("a waiting landing", func(t *testing.T) {
		t.Parallel()
		remote, _ := currentTargetRemote(t)
		e := newSyncEnv(t, remote, "ask")
		task, commit := e.landOnStaging(t, "waiting")
		pushToMain(t, remote, "hotfix.txt", "hand merge\n")
		e.newSync(t)
		e.assertRefKept(t, remote, commit, 3)
		if pushed, got, _, _, _ := e.landing(task); pushed != "waiting" || got != commit {
			t.Errorf("landing = %s %s, want %s waiting", pushed, got, commit)
		}
	})
	for _, tc := range []struct{ name, lose string }{
		{"a waiting sync merge", ""},
		{"a merge with no record", "DELETE FROM land_syncs"},
		{"a merge recorded behind the stack", "UPDATE land_syncs SET state = 'behind_stack', merge_commit = '', pushed = ''"},
		{"a merge recorded as a conflict", "UPDATE land_syncs SET state = 'conflict', merge_commit = '', pushed = ''"},
		{"a merge recorded as current", "UPDATE land_syncs SET state = 'current', merge_commit = '', pushed = ''"},
		{"a record of another target", "UPDATE land_syncs SET target_branch = 'other', merge_commit = 'abc'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remote, _, _, _ := behindTargetRemote(t)
			e := newSyncEnv(t, remote, "ask")
			e.runSync(t, e.newSync(t))
			merge := remoteRefCommit(t, remote, landWaitRef("staging"))
			if tc.lose != "" {
				e.mustExec(tc.lose)
			}
			e.assertRefKept(t, remote, merge, 3)
			e.assertSyncWaits(t, remote, "after the attempts", askWait("merge", merge))
		})
	}
}

// TestRunnerSyncKeepsAnInFlightLandingsRef: an attempt that finds an
// unrecorded squash on the ref while a land job is leased or running marks
// nothing, and the landing that job then reports stays on the ref.
func TestRunnerSyncKeepsAnInFlightLandingsRef(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"leased", "running"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			remote, clone := currentTargetRemote(t)
			e := newSyncEnv(t, remote, "ask")
			tasks := e.approvedTasks(t, "ask", 2)
			first, second := tasks[0], tasks[1]
			e.approveLanding(t, first)
			e.withLandRunner(t, stackReviewWorker, func() {
				e.waitLanding(first, "waiting")
				e.waitUntil("the jobs to end", func() bool {
					return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind <> 'foreman' AND status IN ('queued', 'leased', 'running')") == 0
				})
			})
			pushToMain(t, remote, "hotfix.txt", "hand merge\n")
			e.runSync(t, e.newSync(t))

			// The second landing leases while a sync runs behind the first,
			// and the first is then pushed: the stack is gone.
			owner := e.registerByHand(t, "slow")
			sync := e.leaseByHand(t, owner, engine.KindSync)
			e.approveLanding(t, second)
			land := e.leaseByHand(t, owner, engine.KindLand)
			if res, err := e.eng.PushApprove(e.ctx, remote); err != nil || res.Released != 1 {
				t.Fatalf("PushApprove = %+v, %v; want the first landing released", res, err)
			}
			e.withLandRunner(t, stackReviewWorker, func() {
				e.waitLanding(first, "pushed")
				e.waitUntil("the push job to end", func() bool {
					return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'land' AND id <> ? AND status IN ('queued', 'leased', 'running')", land.JobID) == 0
				})
			})
			squash := e.pushSquashByHand(t, clone, land, "origin/staging")
			e.mustExec("UPDATE jobs SET status = ? WHERE id = ?", status, land.JobID)
			if ans := e.completeByHand(t, sync, engine.Completion{Result: `{"outcome":"behind stack","behind":1}`}); ans != engine.AnsOK {
				t.Fatalf("complete the sync: %s", ans)
			}
			if n := e.int64Of("SELECT COUNT(*) FROM stale_land_refs"); n != 0 {
				t.Fatalf("stale marks = %d with a land job %s, want none", n, status)
			}
			if ans := e.completeByHand(t, land, squashReport(t, land, squash)); ans != engine.AnsOK {
				t.Fatalf("report the landing: %s", ans)
			}
			e.assertRefKept(t, remote, squash, 2)
			if pushed, commit, _, _, _ := e.landing(second); pushed != "waiting" || commit != squash {
				t.Errorf("landing = %s %s, want %s waiting", pushed, commit, squash)
			}
		})
	}
}

// TestRunnerSyncKeepsALandingRecoveryLost: a recovered store holds a done
// task and nothing of its landing, which waits on the ref. A sync that has
// nothing to merge ends current without a look at the ref, so it does not
// show the ref empty: the attempts after it that find the ref ahead mark
// nothing.
func TestRunnerSyncKeepsALandingRecoveryLost(t *testing.T) {
	t.Parallel()
	remote, clone := currentTargetRemote(t)
	e, clk := syncEnvWithClock(t, remote, "ask")
	task := e.seedTask("", "true")
	e.mustExec("UPDATE tasks SET state = 'done', branch = ? WHERE id = ?", taskBranch(task, 1), task)
	git(t, clone, "checkout", "--detach", "origin/staging")
	squash := commitFile(t, clone, "task-"+strconv.FormatInt(task, 10)+".txt")
	git(t, clone, "push", "origin", squash+":"+landWaitRef("staging"))
	if _, err := e.eng.MarkRecovered(e.ctx); err != nil {
		t.Fatalf("mark recovered: %v", err)
	}
	clk.Advance(e.eng.LeaseTTL() + time.Second)

	e.runSync(t, e.newSync(t))
	if state := e.syncState(); state != "current" {
		t.Fatalf("sync state with nothing to merge = %q, want current", state)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'sync_current'"); n != 1 {
		t.Fatalf("sync_current events = %d, want 1", n)
	}
	pushToMain(t, remote, "hotfix.txt", "hand merge\n")
	e.newSync(t)
	e.assertRefKept(t, remote, squash, 4)
	if state := e.syncState(); state != "behind_stack" {
		t.Errorf("sync state = %q, want behind_stack", state)
	}
}
