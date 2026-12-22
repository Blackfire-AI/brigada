package runner

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The correction of a recorded default branch against a real bare remote
// (§7.1).

// correctBranch corrects the project's default branch from main.
func (e *testEnv) correctBranch(remote, to string) {
	e.t.Helper()
	res, err := e.eng.CorrectDefaultBranch(e.ctx, remote, "main", to, "alice")
	if err != nil || !res.Corrected {
		e.t.Fatalf("correct main to %s = %+v, %v", to, res, err)
	}
}

// TestRunnerLandAfterCorrectedDefaultBranch: a task approved while the
// project recorded main lands on master once the record is corrected, on a
// remote that holds no main.
func TestRunnerLandAfterCorrectedDefaultBranch(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	bare := strings.TrimPrefix(remote, "file://")
	e := newTestEnv(t, engine.Config{})
	task, _ := e.landTest(t, remote, `{"gate_land":"ask"}`, "write the file", "true", reviewScript(reviewApproveResult))
	e.waitUntil("the landing to be held at its gate", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM land_holds WHERE task_id = ? AND state = 'held'", task) == 1
	})
	git(t, "", "--git-dir", bare, "branch", "-m", "main", "master")
	before := remoteBranchCommit(t, remote, "master")
	e.correctBranch(remote, "master")
	if _, err := e.eng.LandApprove(e.ctx, e.project, task, false); err != nil {
		t.Fatalf("approve the landing: %v", err)
	}
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "master"); got != commit || got == before {
		t.Errorf("master = %s, want the landing %s over %s", got, commit, before)
	}
	if out := git(t, "", "--git-dir", bare, "for-each-ref", "refs/heads/main"); strings.TrimSpace(out) != "" {
		t.Errorf("the landing made main again: %s", out)
	}
}

// TestRunnerSyncAfterCorrectedDefaultBranch: the waiting ref a sync of the
// old branch left — recorded, pushed by an attempt whose report the
// correction refuses, or already dropped — is never stacked on: the next
// sync waits with a merge of the corrected branch alone.
func TestRunnerSyncAfterCorrectedDefaultBranch(t *testing.T) {
	for _, c := range []struct{ name, left string }{
		{"a recorded waiting merge", "recorded"},
		{"a cancelled attempt's merge", "orphan"},
		{"a ref already gone", "gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			markerDir(t)
			remote, clone, stagingBefore, mainHead := behindTargetRemote(t)
			// trunk: the branch the remote calls its default, beside main.
			git(t, clone, "checkout", "-b", "trunk", "origin/main~1")
			git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "--allow-empty", "-m", "on trunk")
			git(t, clone, "push", "origin", "trunk")
			trunkHead := remoteBranchCommit(t, remote, "trunk")

			e := newTestEnv(t, engine.Config{})
			e.seedProject(remote)
			e.setProjectSettings(`{"gate_push":"ask","land_target":"staging"}`)
			if c.left == "recorded" {
				e.submitSyncAndStop(t)
			} else {
				if _, err := e.eng.Submit(e.ctx, engine.SubmitParams{
					Key: fmt.Sprintf("sync:%d", e.project), ProjectID: e.project,
					Kind: engine.KindSync, Mode: engine.ModeFresh, Labels: []string{"git"},
				}); err != nil {
					t.Fatalf("submit the sync: %v", err)
				}
				owner, err := e.eng.Register(e.ctx, "lost", 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				g, err := e.eng.Lease(e.ctx, owner, nil, []string{"git"})
				if err != nil || g == nil || g.Kind != engine.KindSync {
					t.Fatalf("lease the sync = %+v, %v", g, err)
				}
				if c.left == "orphan" {
					git(t, clone, "checkout", "--detach", "origin/staging")
					git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "merge", "--no-ff", "-m", "old merge", "origin/main")
					git(t, clone, "push", "origin", "HEAD:refs/brigada/land/staging")
				}
			}
			e.correctBranch(remote, "trunk")
			job := e.int64Of("SELECT id FROM jobs WHERE kind = 'sync' AND status = 'queued'")
			p := e.startLandRunner(t, reviewScript(reviewApproveResult))
			e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
			p.stop(t)

			if got := e.strOf("SELECT state || ' ' || default_branch FROM land_syncs WHERE project_id = ?", e.project); got != "waiting trunk" {
				t.Fatalf("sync record = %q, want a merge of trunk waiting", got)
			}
			waiting := remoteRefCommit(t, remote, "refs/brigada/land/staging")
			bare := strings.TrimPrefix(remote, "file://")
			parents := strings.Fields(git(t, "", "--git-dir", bare, "log", "-1", "--format=%P", waiting))
			if len(parents) != 2 || parents[0] != stagingBefore || parents[1] != trunkHead {
				t.Errorf("waiting merge parents = %v, want [%s %s], without main's %s", parents, stagingBefore, trunkHead, mainHead)
			}
			if n := e.int64Of("SELECT COUNT(*) FROM stale_land_refs"); n != 0 {
				t.Errorf("stale marks = %d, want the sync to settle it", n)
			}
		})
	}
}

// pushTrunk makes trunk on the remote, a branch beside main that the
// staging target does not hold, and returns its head.
func pushTrunk(t *testing.T, remote, clone string) string {
	t.Helper()
	git(t, clone, "checkout", "-b", "trunk", "origin/main~1")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "--allow-empty", "-m", "on trunk")
	git(t, clone, "push", "origin", "trunk")
	return remoteBranchCommit(t, remote, "trunk")
}

// assertOldMergeGone checks that no record and no needs-you line names the
// old merge.
func (e *testEnv) assertOldMergeGone(t *testing.T, when, old string) {
	t.Helper()
	if n := e.int64Of("SELECT COUNT(*) FROM land_syncs WHERE merge_commit = '" + old + "'"); n != 0 {
		t.Errorf("%s: the old merge %s is on record", when, old)
	}
	info, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, it := range info.NeedsYou {
		if strings.Contains(it.Reason, old) {
			t.Errorf("%s: needs-you = %+v, want no line naming the old merge", when, it)
		}
	}
}

// assertTrunkMergeWaits checks that a merge of trunk into staging waits at
// the gate, and that approving it lands it without the old merge.
func (e *testEnv) assertTrunkMergeWaits(t *testing.T, remote, old, stagingBefore, trunkHead string) {
	t.Helper()
	waiting := remoteRefCommit(t, remote, landWaitRef("staging"))
	bare := strings.TrimPrefix(remote, "file://")
	parents := strings.Fields(git(t, "", "--git-dir", bare, "log", "-1", "--format=%P", waiting))
	if len(parents) != 2 || parents[0] != stagingBefore || parents[1] != trunkHead {
		t.Fatalf("waiting merge parents = %v, want [%s %s]", parents, stagingBefore, trunkHead)
	}
	e.assertSyncWaits(t, remote, "after the next sync", syncWait{commit: waiting, pushed: "waiting",
		line: "waits to push: merge trunk into staging at " + waiting})
	e.assertOldMergeGone(t, "after the next sync", old)
	e.approveSyncLands(t, remote, waiting)
	if holds(t, remote, remoteBranchCommit(t, remote, "staging"), old) {
		t.Errorf("the old merge %s reached staging", old)
	}
}

// TestRunnerSyncForgetsTheOldMergeOnCorrection: a sync merge waits for
// staging and the default branch is corrected to trunk. The old merge is
// neither offered nor pushed, before the next sync or after it, and that
// sync's merge of trunk waits in its own right.
func TestRunnerSyncForgetsTheOldMergeOnCorrection(t *testing.T) {
	t.Parallel()
	remote, clone, stagingBefore, _ := behindTargetRemote(t)
	trunkHead := pushTrunk(t, remote, clone)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	old := remoteRefCommit(t, remote, landWaitRef("staging"))

	e.correctBranch(remote, "trunk")
	e.assertOldMergeGone(t, "before the next sync", old)
	// An approve releases nothing: no push of a sync merge queues.
	if _, err := e.eng.PushApprove(e.ctx, remote); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	if p := e.strOf("SELECT prompt FROM jobs WHERE id = ?", e.queuedSync(t)); strings.Contains(p, `"push":true`) {
		t.Fatalf("the queued sync after the approve = %q, want no push", p)
	}
	e.runSync(t, e.queuedSync(t))
	if got := remoteBranchCommit(t, remote, "staging"); got != stagingBefore {
		t.Fatalf("staging = %s, want it unmoved at %s", got, stagingBefore)
	}
	e.assertTrunkMergeWaits(t, remote, old, stagingBefore, trunkHead)
}

// TestRunnerSyncDropsALatePushOfTheOldMerge: the old merge reaches the
// waiting ref again after the correction and after the stale mark is
// cleared. The syncs that follow drop it and record a merge of trunk.
func TestRunnerSyncDropsALatePushOfTheOldMerge(t *testing.T) {
	t.Parallel()
	remote, clone, stagingBefore, _ := behindTargetRemote(t)
	trunkHead := pushTrunk(t, remote, clone)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	old := remoteRefCommit(t, remote, landWaitRef("staging"))
	e.correctBranch(remote, "trunk")

	// The fresh sync dropped the ref and lost the push to it: its report
	// clears the mark. The test then puts the old merge there.
	owner, err := e.eng.Register(e.ctx, "refused", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.eng.Lease(e.ctx, owner, nil, []string{"git"})
	if err != nil || g == nil || g.Kind != engine.KindSync {
		t.Fatalf("lease the sync = %+v, %v", g, err)
	}
	if _, err := e.eng.Complete(e.ctx, owner, g.JobID, g.LeaseID, engine.Completion{
		Error: "! [rejected] (non-fast-forward)", StaleDropped: "staging",
	}); err != nil {
		t.Fatalf("complete the refused sync: %v", err)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM stale_land_refs"); n != 0 {
		t.Fatalf("stale marks = %d, want the drop's report to clear the mark", n)
	}
	git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "update-ref", landWaitRef("staging"), old)

	e.runSync(t, e.queuedSync(t)) // finds the ref ahead
	e.assertOldMergeGone(t, "behind the late push", old)
	e.runSync(t, e.queuedSync(t)) // drops it and merges trunk
	e.assertTrunkMergeWaits(t, remote, old, stagingBefore, trunkHead)
}
