package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// commitStagingLanding gives the clone's checked-out staging a landing of
// its own, so the default branch's later commit is not a fast-forward
// of it (a target the default branch does not hold merges, §7.1).
func commitStagingLanding(t *testing.T, clone string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(clone, "landed.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "landed work")
}

// TestRunnerSyncMergesDefaultIntoTarget: a land target the default branch
// moved past — a hotfix pushed by hand — is brought current by the sync
// (§7.1): the runner merges the default branch into the target as a true
// merge commit and pushes it under auto, and the engine's standing record
// reads current. The merge carries the Brigada-Sync trailer naming both
// branches.
func TestRunnerSyncMergesDefaultIntoTarget(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	clone := t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	commitStagingLanding(t, clone)
	git(t, clone, "push", "origin", "staging")
	stagingBefore := remoteBranchCommit(t, remote, "staging")
	// The default branch advances outside brigada: staging falls behind.
	git(t, clone, "checkout", "main")
	if err := os.WriteFile(filepath.Join(clone, "hotfix.txt"), []byte("hand merge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "hotfix")
	git(t, clone, "push", "origin", "main")
	mainHead := remoteBranchCommit(t, remote, "main")

	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key:       fmt.Sprintf("sync:%d", e.project),
		ProjectID: e.project,
		Kind:      engine.KindSync,
		Mode:      engine.ModeFresh,
		Labels:    []string{"git"},
	})
	if err != nil {
		t.Fatalf("submit the sync: %v", err)
	}
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitJob(sr.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })

	stagingHead := remoteBranchCommit(t, remote, "staging")
	if stagingHead == stagingBefore {
		t.Fatalf("staging did not move: the sync merged nothing onto a behind target")
	}
	bare := strings.TrimPrefix(remote, "file://")
	if mb := strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", mainHead, stagingHead)); mb != mainHead {
		t.Errorf("staging does not hold the default branch's head %s (merge-base %s)", mainHead, mb)
	}
	msg := git(t, "", "--git-dir", bare, "log", "-1", "--format=%B", stagingHead)
	if !strings.Contains(msg, "Brigada-Sync: main@"+mainHead) {
		t.Errorf("the sync merge message = %q, want the Brigada-Sync trailer naming main@%s", msg, mainHead)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "current" {
		t.Errorf("sync state = %q, want current", state)
	}
	if behind := e.int64Of("SELECT behind FROM land_syncs WHERE project_id = ?", e.project); behind != 0 {
		t.Errorf("sync behind = %d, want 0 once current", behind)
	}
}

// TestRunnerSyncCurrentTargetPushesNothing: a target that already holds
// every default commit is current (§7.1) — the sync merges nothing and
// pushes nothing, and the target's head is untouched.
func TestRunnerSyncCurrentTargetPushesNothing(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	clone := t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	git(t, clone, "push", "origin", "staging")
	stagingBefore := remoteBranchCommit(t, remote, "staging")

	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key:       fmt.Sprintf("sync:%d", e.project),
		ProjectID: e.project,
		Kind:      engine.KindSync,
		Mode:      engine.ModeFresh,
		Labels:    []string{"git"},
	})
	if err != nil {
		t.Fatalf("submit the sync: %v", err)
	}
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitJob(sr.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if got := remoteBranchCommit(t, remote, "staging"); got != stagingBefore {
		t.Errorf("a current target moved: %s, want %s", got, stagingBefore)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "current" {
		t.Errorf("sync state = %q, want current", state)
	}
}

// submitSync queues the project's sync job and runs it to completion.
func (e *testEnv) submitSync(t *testing.T) {
	t.Helper()
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key:       fmt.Sprintf("sync:%d", e.project),
		ProjectID: e.project,
		Kind:      engine.KindSync,
		Mode:      engine.ModeFresh,
		Labels:    []string{"git"},
	})
	if err != nil {
		t.Fatalf("submit the sync: %v", err)
	}
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitJob(sr.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
}

// TestRunnerSyncAbsentTargetIsCurrent: a target the remote does not hold
// yet is current (§7.1) — the first landing cuts it from the default
// branch — so the sync merges and pushes nothing, and creates no branch.
func TestRunnerSyncAbsentTargetIsCurrent(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	e.submitSync(t)
	bare := strings.TrimPrefix(remote, "file://")
	if out := git(t, "", "--git-dir", bare, "branch", "--list", "staging"); strings.TrimSpace(out) != "" {
		t.Errorf("the sync created the absent target: %q", out)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "current" {
		t.Errorf("sync state = %q, want current", state)
	}
}

// TestRunnerSyncMergeRunsNoTaskGate: a behind target gets a true two-parent
// merge, pushed as a fast-forward of the old head under auto, and none of
// a landing's gates run — no check, no after_land, no land_ready (§7.1).
func TestRunnerSyncMergeRunsNoTaskGate(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := landReadyRemote(t, landReadyBody(markers))
	clone := t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	commitStagingLanding(t, clone)
	git(t, clone, "push", "origin", "staging")
	stagingBefore := remoteBranchCommit(t, remote, "staging")
	git(t, clone, "checkout", "main")
	if err := os.WriteFile(filepath.Join(clone, "hotfix.txt"), []byte("hand merge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "hotfix")
	git(t, clone, "push", "origin", "main")
	mainHead := remoteBranchCommit(t, remote, "main")

	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging","land_ready":".brigada/land-ready.sh",` +
		`"default_check":"touch '` + markers + `/check'","after_land":"touch '` + markers + `/after-land'"}`)
	e.submitSync(t)

	bare := strings.TrimPrefix(remote, "file://")
	stagingHead := remoteBranchCommit(t, remote, "staging")
	parents := strings.Fields(git(t, "", "--git-dir", bare, "log", "-1", "--format=%P", stagingHead))
	if len(parents) != 2 || parents[0] != stagingBefore || parents[1] != mainHead {
		t.Errorf("merge parents = %v, want [%s %s]", parents, stagingBefore, mainHead)
	}
	if out := git(t, "", "--git-dir", bare, "merge-base", "--is-ancestor", stagingBefore, stagingHead); out != "" {
		t.Errorf("the push was not a fast-forward: %q", out)
	}
	for _, name := range []string{"ran", "check", "after-land"} {
		if _, err := os.Stat(filepath.Join(markers, name)); err == nil {
			t.Errorf("%s ran during a sync; a sync runs no task gate", name)
		}
	}
}

// behindTargetRemote builds a remote whose staging branch sits one hotfix
// behind main, returns the remote and both heads, and a clone to work in.
func behindTargetRemote(t *testing.T) (remote, clone, stagingBefore, mainHead string) {
	t.Helper()
	remote = newRemote(t)
	clone = t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	commitStagingLanding(t, clone)
	git(t, clone, "push", "origin", "staging")
	stagingBefore = remoteBranchCommit(t, remote, "staging")
	git(t, clone, "checkout", "main")
	if err := os.WriteFile(filepath.Join(clone, "hotfix.txt"), []byte("hand merge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "hotfix")
	git(t, clone, "push", "origin", "main")
	mainHead = remoteBranchCommit(t, remote, "main")
	return remote, clone, stagingBefore, mainHead
}

// submitSyncAndStop submits the project's sync and runs it once to
// completion, then stops the runner so a re-queued attempt does not race
// the test's reads.
func (e *testEnv) submitSyncAndStop(t *testing.T) {
	t.Helper()
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key:       fmt.Sprintf("sync:%d", e.project),
		ProjectID: e.project,
		Kind:      engine.KindSync,
		Mode:      engine.ModeFresh,
		Labels:    []string{"git"},
	})
	if err != nil {
		t.Fatalf("submit the sync: %v", err)
	}
	p := e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitJob(sr.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	p.stop(t)
}

// TestRunnerSyncAskWaitsOnWaitingRef: under gate_push ask the sync merge
// waits at the push gate (§7.1) — pushed fast-forward to the target's
// waiting ref, alone on it, the target unmoved.
func TestRunnerSyncAskWaitsOnWaitingRef(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, _, stagingBefore, mainHead := behindTargetRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"ask","land_target":"staging"}`)
	e.submitSyncAndStop(t)

	// The target did not move: the merge waits on the waiting ref alone.
	if got := remoteBranchCommit(t, remote, "staging"); got != stagingBefore {
		t.Errorf("staging moved under ask: %s, want %s", got, stagingBefore)
	}
	waiting := remoteRefCommit(t, remote, "refs/brigada/land/staging")
	if waiting == "" {
		t.Fatal("the sync left no waiting ref under ask")
	}
	bare := strings.TrimPrefix(remote, "file://")
	parents := strings.Fields(git(t, "", "--git-dir", bare, "log", "-1", "--format=%P", waiting))
	if len(parents) != 2 || parents[0] != stagingBefore || parents[1] != mainHead {
		t.Errorf("waiting merge parents = %v, want [%s %s]", parents, stagingBefore, mainHead)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "waiting" {
		t.Errorf("sync state = %q, want waiting", state)
	}
}

// TestRunnerSyncNeverRecordsHandPush: under gate_push never the merge
// waits on the same ref and the record carries the exact hand push
// (§7.1) — the target unmoved, the command naming the fetch of the
// waiting ref and the push to the target.
func TestRunnerSyncNeverRecordsHandPush(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, _, stagingBefore, _ := behindTargetRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"never","land_target":"staging"}`)
	e.submitSyncAndStop(t)

	if got := remoteBranchCommit(t, remote, "staging"); got != stagingBefore {
		t.Errorf("staging moved under never: %s, want %s", got, stagingBefore)
	}
	if waiting := remoteRefCommit(t, remote, "refs/brigada/land/staging"); waiting == "" {
		t.Fatal("the sync left no waiting ref under never")
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "waiting" {
		t.Errorf("sync state = %q, want waiting", state)
	}
	if pushed := e.strOf("SELECT pushed FROM land_syncs WHERE project_id = ?", e.project); pushed != "local" {
		t.Errorf("sync pushed = %q, want local under never", pushed)
	}
	cmd := e.strOf("SELECT push_cmd FROM land_syncs WHERE project_id = ?", e.project)
	if want := "git fetch origin refs/brigada/land/staging && git push origin FETCH_HEAD:refs/heads/staging"; cmd != want {
		t.Errorf("sync push_cmd = %q, want %q", cmd, want)
	}
}

// releaseLikeRemote builds the state a release leaves (§7.1): staging has
// one commit of its own, and main is a merge commit that has staging's
// head as a parent. Staging is behind main and its head is in main.
func releaseLikeRemote(t *testing.T) (remote, clone, stagingHead, mainHead string) {
	t.Helper()
	remote = newRemote(t)
	clone = t.TempDir()
	git(t, clone, "clone", remote, ".")
	id := []string{"-c", "user.name=s", "-c", "user.email=s@brigada.invalid"}
	git(t, clone, "checkout", "-b", "staging")
	if err := os.WriteFile(filepath.Join(clone, "landed.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, append(id, "commit", "-m", "landed work")...)
	git(t, clone, "push", "origin", "staging")
	stagingHead = remoteBranchCommit(t, remote, "staging")
	git(t, clone, "checkout", "main")
	git(t, clone, append(id, "merge", "--no-ff", "-m", "release", "staging")...)
	git(t, clone, "push", "origin", "main")
	mainHead = remoteBranchCommit(t, remote, "main")
	return remote, clone, stagingHead, mainHead
}

// waitSyncState polls the project's standing sync record for a state.
func (e *testEnv) waitSyncState(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(waitBudget)
	for {
		if got := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); got == want {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("sync state = %q, never reached %q", got, want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestRunnerSyncFastForwardsAfterRelease: under auto a target whose head
// the default branch holds is moved to the default head itself — no merge
// commit, outcome fast_forwarded, behind 0, the gate open.
func TestRunnerSyncFastForwardsAfterRelease(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, _, _, mainHead := releaseLikeRemote(t)
	bare := strings.TrimPrefix(remote, "file://")
	commitsBefore := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--all", "--count"))
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	e.submitSync(t)

	if got := remoteBranchCommit(t, remote, "staging"); got != mainHead {
		t.Errorf("staging = %s, want the default head %s", got, mainHead)
	}
	if got := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--all", "--count")); got != commitsBefore {
		t.Errorf("commits in the remote = %s, want %s: a fast-forward makes none", got, commitsBefore)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "current" {
		t.Errorf("sync state = %q, want current", state)
	}
	if behind := e.int64Of("SELECT behind FROM land_syncs WHERE project_id = ?", e.project); behind != 0 {
		t.Errorf("sync behind = %d, want 0", behind)
	}
	if out := e.strOf("SELECT json_extract(json_extract(result, '$.result'), '$.outcome') FROM jobs WHERE kind = 'sync' ORDER BY id LIMIT 1"); out != "fast_forwarded" {
		t.Errorf("sync outcome = %q, want fast_forwarded", out)
	}
}

// TestRunnerSyncFastForwardAskWaitsAndApproves: under ask the default head
// waits on the waiting ref with the target unmoved, and push approve moves
// the target to it.
func TestRunnerSyncFastForwardAskWaitsAndApproves(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, _, stagingHead, mainHead := releaseLikeRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"ask","land_target":"staging"}`)
	e.submitSyncAndStop(t)

	if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
		t.Errorf("staging moved under ask: %s, want %s", got, stagingHead)
	}
	if got := remoteRefCommit(t, remote, "refs/brigada/land/staging"); got != mainHead {
		t.Errorf("waiting ref = %q, want the default head %s", got, mainHead)
	}
	e.waitSyncState(t, "waiting")
	if _, err := e.eng.PushApprove(e.ctx, remote); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitSyncState(t, "current")
	if got := remoteBranchCommit(t, remote, "staging"); got != mainHead {
		t.Errorf("staging after approve = %s, want %s", got, mainHead)
	}
}

// TestRunnerSyncFastForwardNeverSettlesByHandPush: under never the default
// head waits with the hand push recorded; it carries no Brigada-Sync
// trailer, so the re-queued sync settles it once the user pushed.
func TestRunnerSyncFastForwardNeverSettlesByHandPush(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, clone, stagingHead, mainHead := releaseLikeRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"never","land_target":"staging"}`)
	e.submitSyncAndStop(t)

	if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
		t.Errorf("staging moved under never: %s, want %s", got, stagingHead)
	}
	if got := remoteRefCommit(t, remote, "refs/brigada/land/staging"); got != mainHead {
		t.Errorf("waiting ref = %q, want the default head %s", got, mainHead)
	}
	if pushed := e.strOf("SELECT pushed FROM land_syncs WHERE project_id = ?", e.project); pushed != "local" {
		t.Errorf("sync pushed = %q, want local", pushed)
	}
	git(t, clone, "fetch", "origin", "refs/brigada/land/staging")
	git(t, clone, "push", "origin", "FETCH_HEAD:refs/heads/staging")
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitSyncState(t, "current")
	if got := e.int64Of("SELECT behind FROM land_syncs WHERE project_id = ?", e.project); got != 0 {
		t.Errorf("sync behind = %d, want 0", got)
	}
}

// TestRunnerSyncTargetWithLandingsStillMerges: a target whose head the
// default branch does not hold merges as before: a true merge commit.
func TestRunnerSyncTargetWithLandingsStillMerges(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, clone, _, mainHead := releaseLikeRemote(t)
	git(t, clone, "checkout", "staging")
	if err := os.WriteFile(filepath.Join(clone, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "later landing")
	git(t, clone, "push", "origin", "staging")
	laterHead := remoteBranchCommit(t, remote, "staging")
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	e.submitSync(t)

	head := remoteBranchCommit(t, remote, "staging")
	bare := strings.TrimPrefix(remote, "file://")
	parents := strings.Fields(git(t, "", "--git-dir", bare, "log", "-1", "--format=%P", head))
	if len(parents) != 2 || parents[0] != laterHead || parents[1] != mainHead {
		t.Errorf("staging head parents = %v, want a merge of [%s %s]", parents, laterHead, mainHead)
	}
	if out := e.strOf("SELECT json_extract(json_extract(result, '$.result'), '$.outcome') FROM jobs WHERE kind = 'sync' ORDER BY id LIMIT 1"); out != "merged" {
		t.Errorf("sync outcome = %q, want merged", out)
	}
}

// TestRunnerSyncFastForwardBehindWaitingStack: a landing waiting at the
// push gate still keeps the sync behind the stack, nothing moved.
func TestRunnerSyncFastForwardBehindWaitingStack(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote, clone, stagingHead, _ := releaseLikeRemote(t)
	git(t, clone, "checkout", "staging")
	if err := os.WriteFile(filepath.Join(clone, "waiting.txt"), []byte("w\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "waiting landing")
	git(t, clone, "push", "origin", "HEAD:refs/brigada/land/staging")
	waiting := remoteRefCommit(t, remote, "refs/brigada/land/staging")
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"ask","land_target":"staging"}`)
	e.submitSyncAndStop(t)

	if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
		t.Errorf("staging moved behind a waiting stack: %s", got)
	}
	if got := remoteRefCommit(t, remote, "refs/brigada/land/staging"); got != waiting {
		t.Errorf("waiting ref = %q, want %s untouched", got, waiting)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "behind_stack" {
		t.Errorf("sync state = %q, want behind_stack", state)
	}
}
