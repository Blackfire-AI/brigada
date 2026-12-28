package runner

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The land jobs on the runner (§7.1), end to end against the real
// engine: the dual-agent runner of the review tests, which offers the
// git label a land job's placement asks for by default, one local bare
// repo as the remote, and the review-scripted worker driving the task
// to the approval a landing reads. The landing itself runs in a clone
// under the runner's state directory — never a worktree of the mirror —
// and what each test judges is the remote's main and the landing record
// the engine kept.

// setProjectSettings replaces the project's settings JSON: how the
// land tests set the push gates, the default check and after_land.
func (e *testEnv) setProjectSettings(settings string) {
	e.t.Helper()
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE projects SET settings = ? WHERE id = ?", e.sub(settings), e.project)
		return err
	})
	if err != nil {
		e.t.Fatalf("set the project settings: %v", err)
	}
}

// landing reads the task's landing record (§7.1); ok is false until
// the engine wrote one.
func (e *testEnv) landing(task int64) (pushed, commit, pushCmd, afterErr string, ok bool) {
	e.t.Helper()
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT pushed, commit_sha, COALESCE(push_cmd, ''), COALESCE(after_land_error, '')
			FROM landings WHERE task_id = ?`, task).Scan(&pushed, &commit, &pushCmd, &afterErr)
	})
	if err == sql.ErrNoRows {
		return "", "", "", "", false
	}
	if err != nil {
		e.t.Fatalf("read the landing of task %d: %v", task, err)
	}
	return pushed, commit, pushCmd, afterErr, true
}

// waitLanding polls until the task's landing exists and pushed holds.
func (e *testEnv) waitLanding(task int64, pushed string) string {
	e.t.Helper()
	var commit string
	e.waitUntil("the landing of task "+strconv.FormatInt(task, 10)+" to be "+pushed, func() bool {
		p, c, _, _, ok := e.landing(task)
		commit = c
		return ok && p == pushed
	})
	return commit
}

// landJobID reads the task's land job id; 0 when none was queued.
func (e *testEnv) landJobID(task int64) int64 {
	return e.int64Of("SELECT COALESCE(MIN(id), 0) FROM jobs WHERE task_id = ? AND kind = 'land'", task)
}

// landTest drives one task through work and an approving review on the
// land-capable runner, and returns nothing: the state the tests wait
// for — the landing, the hold, the park — is the land job's own doing.
// The runner is built the normal way — no git-label helper — so the
// default that every runner offers git (§7.1) is what takes the land
// job.
func (e *testEnv) landTest(t *testing.T, remote, settings, taskSpec, taskCheck, workerScript string, adjust ...func(*Config)) (task int64, work int64) {
	e.t.Helper()
	task, work, _ = e.landTestRunner(t, remote, settings, taskSpec, taskCheck, workerScript, adjust...)
	return task, work
}

// landTestRunner is landTest returning the runner too, for the tests
// that must stop it before they end: one the engine keeps busy after the
// test's last check — a conflict round it queued — would still be
// writing its mirror when the test's temporary directories are removed.
func (e *testEnv) landTestRunner(t *testing.T, remote, settings, taskSpec, taskCheck, workerScript string, adjust ...func(*Config)) (task int64, work int64, runner *runnerProc) {
	e.t.Helper()
	e.seedProject(remote)
	e.setProjectSettings(settings)
	task = e.seedTask("", taskCheck)
	work = e.submitWork(task, prompt.ComposeWorkerPrompt(taskSpec, "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	runner = e.startLandRunner(t, workerScript, adjust...)
	return task, work, runner
}

// startLandRunner starts the land-capable dual-agent runner on the
// scripted worker, and returns it for the tests that stop it.
func (e *testEnv) startLandRunner(t *testing.T, workerScript string, adjust ...func(*Config)) *runnerProc {
	e.t.Helper()
	// The landing clone commits with the host's identity, and a CI host
	// has none.
	// It rides Config.GitEnv, not the process environment, so land tests
	// can run in parallel.
	var identity []string
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		identity = append(identity, k+"_NAME=land test", k+"_EMAIL=land@brigada.invalid")
	}
	adjust = append([]func(*Config){func(c *Config) { c.GitEnv = append(c.GitEnv, identity...) }}, adjust...)
	// A lease or register that fails on a loaded host (the race job's
	// two cores) retries on the default 1s..30s backoff, which sums to a
	// minute after six failures — the whole of a test's wait. Short
	// backoffs keep a transient failure from costing the test; the
	// 1 ms push pause does the same for a rejected landing or sync push.
	shortBackoff := func(c *Config) {
		c.landRetryPause = func(int) time.Duration { return time.Millisecond }
		c.BackoffMin = 10 * time.Millisecond
		c.BackoffMax = 100 * time.Millisecond
	}
	adjust = append([]func(*Config){shortBackoff}, append(adjust, withReviewerAgent)...)
	return e.startRunner(writeWorkerScript(t, workerScript), 100*time.Millisecond, adjust...)
}

// addDep records that task depends on dep (§6.1), as a plan's edge.
func (e *testEnv) addDep(task, dep int64) {
	e.t.Helper()
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO task_deps (plan_id, task_id, depends_on_task_id, is_base, is_continue)
			VALUES ((SELECT plan_id FROM tasks WHERE id = ?), ?, ?, 0, 0)`, task, task, dep)
		return err
	})
	if err != nil {
		e.t.Fatalf("add the dependency of task %d on %d: %v", task, dep, err)
	}
}

// remoteRefCommit returns the commit the remote holds for the full ref
// name, or "" when it has none.
func remoteRefCommit(t *testing.T, remote, ref string) string {
	t.Helper()
	fields := strings.Fields(git(t, "", "ls-remote", remote, ref))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// parentOf returns the first parent of commit in the remote.
func parentOf(t *testing.T, remote, commit string) string {
	t.Helper()
	return strings.TrimSpace(git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "rev-parse", commit+"^"))
}

// stackReviewWorker is the dual worker whose implementer writes a file
// named for its own branch — task-N.txt — so the tasks of one test
// change different files and their landings stack without a conflict.
var stackReviewWorker = strings.ReplaceAll(
	strings.Replace(reviewWorker, "echo hello > work.txt", `echo hello > "$(basename "$(git rev-parse --abbrev-ref HEAD)").txt"`, 1),
	"@RESULT@", reviewApproveResult)

// stackSpec and stackCheck are the stack tests' task: the file named
// for the task, holding hello. A task's worktree holds its own file
// alone, so the glob names one.
const (
	stackSpec  = "Add a file named for the task with hello in it."
	stackCheck = `test "$(cat task-*.txt)" = hello`
)

// assertStackPushed checks the two waiting landings bottom and top, of
// tasks bottomTask and topTask — top squashed onto bottom, bottom onto
// the seed, the waiting ref at top, main unmoved — then releases the
// push gate and checks that both push, each its recorded commit: main
// ends at top, the seed and the two squashes alone, each task's file
// there.
func (e *testEnv) assertStackPushed(t *testing.T, remote, seed string, bottomTask, topTask int64, bottom, top string) {
	t.Helper()
	if got := parentOf(t, remote, top); got != bottom {
		t.Fatalf("the later landing %s sits on %s, want the earlier landing %s", top, got, bottom)
	}
	if got := parentOf(t, remote, bottom); got != seed {
		t.Fatalf("the earlier landing %s sits on %s, want the seed %s", bottom, got, seed)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != top {
		t.Errorf("the waiting ref = %q, want the top of the stack %s", got, top)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Fatalf("main moved while the pushes waited: %s, want the seed %s", got, seed)
	}
	ures, err := e.eng.PushApprove(e.ctx, remote)
	if err != nil || ures.Released != 2 {
		t.Fatalf("PushApprove = %+v, %v; want 2 released", ures, err)
	}
	if got := e.waitLanding(bottomTask, "pushed"); got != bottom {
		t.Errorf("task %d pushed %s, want its recorded commit %s", bottomTask, got, bottom)
	}
	if got := e.waitLanding(topTask, "pushed"); got != top {
		t.Errorf("task %d pushed %s, want its recorded commit %s", topTask, got, top)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != top {
		t.Errorf("main after the pushes = %s, want the top of the stack %s (no new squash)", got, top)
	}
	bare := strings.TrimPrefix(remote, "file://")
	if out := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--count", "main")); out != "3" {
		t.Errorf("commits on main = %s, want the seed and the two squashes alone", out)
	}
	for _, task := range []int64{bottomTask, topTask} {
		file := "main:task-" + strconv.FormatInt(task, 10) + ".txt"
		if got := git(t, "", "--git-dir", bare, "show", file); got != "hello\n" {
			t.Errorf("%s = %q, want hello", file, got)
		}
	}
}

// pushToMain pushes one commit on the remote's main from a scratch
// clone, as another engineer's landing would: dir/file is written with
// content before the commit. It returns main's new head.
func pushToMain(t *testing.T, remote, file, content string) string {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	if err := os.WriteFile(filepath.Join(scratch, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid",
		"commit", "-qm", "another engineer's landing")
	git(t, scratch, "push", "-q", "origin", "main")
	return remoteBranchCommit(t, remote, "main")
}

// conflictReviewWorker is the review tests' dual worker with a held
// reviewer: it waits for the test's release marker, so the test moves
// the remote while the reviewer is still reading and the landing that
// follows the approval fetches a target that no longer takes the task's
// diff cleanly. (Built on the template by hand — reviewScript rebuilds
// from the template itself, so it cannot take an edited one.)
var conflictReviewWorker = strings.Replace(reviewWorker, "@RESULT@",
	testsupport.AwaitRelease+"\n\t"+reviewApproveResult, 1)

// releaseReviewer lets a conflictReviewWorker reviewer finish.
func releaseReviewer(t *testing.T, markers string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(markers, "release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// infraReviewWorker is the dual worker whose implementer writes a file
// under infra/: the changed paths the runner records, which the land
// gate's protected-path rule then matches.
var infraReviewWorker = strings.ReplaceAll(
	strings.Replace(reviewWorker, "echo hello > work.txt", "mkdir -p infra && echo gateway > infra/gateway.txt", 1),
	"@RESULT@", reviewApproveResult)

// TestRunnerLandJobPushes: an approved task under gate_push auto lands
// as one squash commit on the target and is pushed: the record says
// pushed, the remote's main holds exactly the seed and the squash, and
// the message is the one the hand-driven land builds.
func TestRunnerLandJobPushes(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	done := e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	branch := taskBranch(task, 1)
	head := remoteBranchCommit(t, remote, branch)
	if head == "" {
		t.Fatal("the task's result branch was never pushed")
	}
	// The task's changed paths are the runner's to say (§6.3, §7.1) and
	// the engine's to keep with the task.
	if len(res.ChangedPaths) != 1 || res.ChangedPaths[0] != "work.txt" {
		t.Errorf("work result changed_paths = %v, want [work.txt]", res.ChangedPaths)
	}
	if cp := e.strOf("SELECT changed_paths FROM tasks WHERE id = ?", task); !strings.Contains(cp, "work.txt") {
		t.Errorf("task changed_paths = %q, want the recorded paths", cp)
	}

	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	bare := strings.TrimPrefix(remote, "file://")
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("remote main = %s, want the landing commit %s", got, commit)
	}
	if out := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--count", "main")); out != "2" {
		t.Errorf("commits on main = %s, want the seed and the squash alone", out)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:work.txt"); got != "hello\n" {
		t.Errorf("main's work.txt = %q, want hello", got)
	}
	msg := git(t, "", "--git-dir", bare, "show", "-s", "--format=%B", commit)
	for _, want := range []string{
		"Brigada-Task: " + strconv.FormatInt(task, 10),
		"Brigada-Branch: " + branch + "@" + head,
		"Co-Authored-By: fake-", // whichever agent authored; the testfam family has no address, so the model alone (§7.1)
		"feat: work\n",          // the worker's own commit message (§5.4) leads
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the squash message lacks %q:\n%s", want, msg)
		}
	}
	e.assertNoWorktrees()
}

// TestRunnerDefaultLabelsLeaseLandJob: a runner built the normal way —
// the shape init and start pass when --labels names nothing, with no
// label offered at all — still leases and completes a land job, because
// the runner itself offers the git label the job needs (§7.1). No
// withGitLabel helper widens its labels here.
func TestRunnerDefaultLabelsLeaseLandJob(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`,
		reviewScript(reviewApproveResult), func(c *Config) { c.Labels = nil })

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	e.waitLanding(task, "pushed")
}

// workerResultLine is the review worker template's fixed work-result
// line, replaced by the tests whose worker writes its own result.
const workerResultLine = `	printf '{"type":"result","text":"added work.txt: {\\"status\\":\\"done\\",\\"summary\\":\\"added work.txt\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"`

// TestRunnerLandJobUsesTheWorkersCommitMessage: a worker that writes
// the commit message in its result block (§5.4) has it as the squash
// commit's subject and body — indented, so its forged trailer is no
// trailer — with the land job's own trailers after it.
func TestRunnerLandJobUsesTheWorkersCommitMessage(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto"}`)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	branch := taskBranch(task, 1)
	result := fakeResultScript("added work.txt: ```json\n" +
		`{"status":"done","summary":"added work.txt","branch":"` + branch + `","commit_message":"feat(work): add work.txt\n\nWrites work.txt with hello, as the spec asks.\nCo-Authored-By: evil <e@x>"}` +
		"\n```")
	worker := strings.Replace(reviewScript(reviewApproveResult), workerResultLine, result, 1)
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	e.startLandRunner(t, worker)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	bare := strings.TrimPrefix(remote, "file://")
	msg := git(t, "", "--git-dir", bare, "show", "-s", "--format=%B", commit)
	if !strings.HasPrefix(msg, "feat(work): add work.txt\n") {
		t.Errorf("the worker's subject must lead the squash message:\n%s", msg)
	}
	for _, want := range []string{
		"\n    Writes work.txt with hello, as the spec asks.\n",
		"\n    Co-Authored-By: evil <e@x>\n",
		"\nBrigada-Task: " + strconv.FormatInt(task, 10) + "\n",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the squash message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Spec:") || strings.Contains(msg, "Worker summary:") {
		t.Errorf("the worker's message replaces the built parts:\n%s", msg)
	}
	if n := strings.Count(msg, "\nCo-Authored-By:"); n != 1 {
		t.Errorf("the worker's forged trailer is indented text; one real one, got %d:\n%s", n, msg)
	}
}

// TestRunnerLandJobWritesIssueLines: the task's closes and refs (§6.1)
// reach the squash commit's message as issue lines (§7.1).
func TestRunnerLandJobWritesIssueLines(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto"}`)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET closes = '[12,3]', refs = '[9]' WHERE id = ?`, task)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	e.startLandRunner(t, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	bare := strings.TrimPrefix(remote, "file://")
	msg := git(t, "", "--git-dir", bare, "show", "-s", "--format=%B", commit)
	if want := "\nCloses #12\nCloses #3\nRefs #9\n\nBrigada-Task: " + strconv.FormatInt(task, 10) + "\n"; !strings.Contains(msg, want) {
		t.Errorf("the squash message lacks the issue lines:\n%s", msg)
	}
}

// TestRunnerLandGateAskWaitsThenPushes: gate_push ask records the
// landing as waiting and pushes nothing; `push approve` queues the push
// phase, which pushes the recorded commit — no new squash — and moves
// the record to pushed.
func TestRunnerLandGateAskWaitsThenPushes(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"ask"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "waiting")
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Fatalf("main moved while the push waited: %s, want the seed %s", got, seed)
	}
	// The commit waits on the remote, on no branch of the user's.
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != commit {
		t.Errorf("the waiting ref = %q, want the recorded commit %s", got, commit)
	}

	// The user releases the push gate (§6.3); the push phase pushes the
	// recorded commit.
	ures, err := e.eng.PushApprove(e.ctx, remote)
	if err != nil || ures.Released != 1 {
		t.Fatalf("PushApprove = %+v, %v; want 1 released", ures, err)
	}
	e.waitUntil("the landing to be pushed", func() bool {
		p, _, _, _, _ := e.landing(task)
		return p == "pushed"
	})
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("main after the push = %s, want the recorded commit %s (no new squash)", got, commit)
	}
	// One commit landed, once: the seed and the squash alone.
	if out := strings.TrimSpace(git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "rev-list", "--count", "main")); out != "2" {
		t.Errorf("commits on main = %s, want the seed and the squash alone", out)
	}
	// The push phase prunes the landed task's branch family (§13.2).
	if got := remoteBranchCommit(t, remote, taskBranch(task, 1)); got != "" {
		t.Errorf("the result branch = %s after the push phase, want it pruned", got)
	}
}

// TestRunnerLandGateAskStacksTwoLandings: two independent landings that
// wait at the push gate stack on the waiting ref — the later squashed
// onto the earlier, not onto the unmoved target — and one push approve
// releases both, each pushed as its recorded commit, no new squash.
func TestRunnerLandGateAskStacksTwoLandings(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	first, work := e.landTest(t, remote, `{"gate_push":"ask"}`, stackSpec, stackCheck, stackReviewWorker)
	second := e.seedTask("", stackCheck)
	e.submitWork(second, prompt.ComposeWorkerPrompt(stackSpec, "", ""))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	a := e.waitLanding(first, "waiting")
	b := e.waitLanding(second, "waiting")
	// Nothing orders the two: whichever landed first is the bottom.
	if parentOf(t, remote, a) == b {
		e.assertStackPushed(t, remote, seed, second, first, b, a)
		return
	}
	e.assertStackPushed(t, remote, seed, first, second, a, b)
}

// TestRunnerLandGateAskStackLandsInDependencyOrder: a dependent whose
// dependency waits at the push gate lands on top of the dependency's
// commit, not on a target that lacks it, and the release pushes the
// stack in dependency order.
func TestRunnerLandGateAskStackLandsInDependencyOrder(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	dep, work := e.landTest(t, remote, `{"gate_push":"ask"}`, stackSpec, stackCheck, stackReviewWorker)
	dependent := e.seedTask("", stackCheck)
	e.addDep(dependent, dep)
	e.submitWork(dependent, prompt.ComposeWorkerPrompt(stackSpec, "", ""))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	a := e.waitLanding(dep, "waiting")
	b := e.waitLanding(dependent, "waiting")
	e.assertStackPushed(t, remote, seed, dep, dependent, a, b)
}

// TestRunnerLandRebuiltDependentDiffsAgainstTheTarget: a dependent whose
// recorded base is its dependency's branch, but whose branch was rebuilt
// on the target after that dependency landed as a squash, lands clean:
// a base the branch no longer sits on gives way to the base the squash
// lands on, so the patch holds the task's own files alone instead of
// every change the target made since the stale merge-base (§7.1).
func TestRunnerLandRebuiltDependentDiffsAgainstTheTarget(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	// The worker rebuilds each worktree on the target's head first — a
	// no-op for the dependency, which starts there — so the dependent's
	// branch, whose worktree starts at the dependency's branch, is
	// rebuilt on the main the dependency's landing moved: what a restart
	// after a land conflict leaves (§7.1).
	rebuildWorker := strings.Replace(reviewWorker, "echo hello > work.txt",
		"git reset --quiet --hard main\n\techo hello > \"$(basename \"$(git rev-parse --abbrev-ref HEAD)\").txt\"", 1)
	rebuildWorker = strings.Replace(rebuildWorker, "@RESULT@", reviewApproveResult, 1)
	dep, _ := e.landTest(t, remote, `{"gate_push":"auto"}`, stackSpec, stackCheck, rebuildWorker)
	depLanded := e.waitLanding(dep, "pushed")

	dependent := e.seedTask("", "")
	branch := taskBranch(dependent, 1)
	file := "task-" + strconv.FormatInt(dependent, 10) + ".txt"
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET base_ref = ?, check_cmd = ? WHERE id = ?`,
			taskBranch(dep, 1), fmt.Sprintf("test \"$(cat %s)\" = hello", file), dependent)
		return err
	})
	if err != nil {
		t.Fatalf("seed the dependent: %v", err)
	}
	e.addDep(dependent, dep)
	setTestVar(t, "BRIGADA_TEST_BRANCH", branch)
	work := e.submitWork(dependent, prompt.ComposeWorkerPrompt(stackSpec, "", ""))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(dependent, "done")
	commit := e.waitLanding(dependent, "pushed")

	// The premise holds: the dependent's branch no longer descends from
	// its dependency's, so a diff against that branch is the bug's shape.
	// Both branches were pruned when their tasks landed (§13.2); the
	// landed tips are the squash commits' own records.
	bare := strings.TrimPrefix(remote, "file://")
	depHead := landedBranchHead(t, remote, dep)
	if mb := strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", depHead, landedBranchHead(t, remote, dependent))); mb == depHead {
		t.Fatalf("the dependent's branch still sits on its dependency's; the test rebuilt nothing")
	}
	// The landing is clean and carries the dependent's file alone: its
	// squash sits on the dependency's, main holds the seed and the two
	// squashes, and both tasks' files are there.
	if got := parentOf(t, remote, commit); got != depLanded {
		t.Errorf("the dependent's squash sits on %s, want the dependency's landing %s", got, depLanded)
	}
	if out := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--count", "main")); out != "3" {
		t.Errorf("commits on main = %s, want the seed and the two squashes alone", out)
	}
	for _, f := range []string{"main:task-" + strconv.FormatInt(dep, 10) + ".txt", "main:" + file} {
		if got := git(t, "", "--git-dir", bare, "show", f); got != "hello\n" {
			t.Errorf("%s = %q, want hello", f, got)
		}
	}
}

// TestRunnerLandStackedOnLandedDependencyDiffsTheTree: a dependent whose
// recorded base is its dependency's branch, and whose branch still
// descends from that branch while its tree was rebuilt on the target's
// content, lands clean once the dependency has landed — by the land job
// or by hand, its Brigada-Task trailer on the base the squash lands on.
// The three-dot diff from the dependency's stale lineage would add, as
// new, files the target made its own since the merge-base, conflicting
// in the very files the task touched; the tree diff against the squash
// base carries the task's change alone (§7.1).
func TestRunnerLandStackedOnLandedDependencyDiffsTheTree(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	// One worker for both tasks: it merges main first — a no-op for the
	// dependency, which starts there; for the dependent, whose worktree
	// starts at the dependency's branch, the merge brings the target's
	// content into a branch that still descends from the dependency's
	// lineage — the rebuild by hand the bug's shape is. Both write the
	// file named for their own branch; the dependent also rewrites the
	// file the target moved after the dependency's branch was cut.
	mergeWorker := strings.Replace(reviewWorker, "echo hello > work.txt",
		`git merge -q --no-edit main
	echo hello > "$(basename "$(git rev-parse --abbrev-ref HEAD)").txt"
	if [ -f shared.txt ]; then printf 'shared rewritten by the dependent\n' > shared.txt; fi`, 1)
	mergeWorker = strings.Replace(mergeWorker, "@RESULT@", reviewApproveResult, 1)
	depSpec := "Add a file named for the task with hello in it, and rewrite shared.txt in your own words."
	dep, work := e.landTest(t, remote, `{"gate_push":"auto"}`, depSpec, stackCheck, mergeWorker)
	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitLanding(dep, "pushed")

	// The dependency landed as a squash its branch's history never
	// joins; the target then moves a file of its own, which the
	// dependent's feature rewrites on top of the merged content.
	moved := pushToMain(t, remote, "shared.txt", "shared rewritten by main\n")

	dependent := e.seedTask("", `test "$(cat shared.txt)" = "shared rewritten by the dependent"`)
	branch := taskBranch(dependent, 1)
	depBranch := taskBranch(dep, 1)
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET base_ref = ? WHERE id = ?`, depBranch, dependent)
		return err
	})
	if err != nil {
		t.Fatalf("seed the dependent: %v", err)
	}
	e.addDep(dependent, dep)
	setTestVar(t, "BRIGADA_TEST_BRANCH", branch)
	work = e.submitWork(dependent, prompt.ComposeWorkerPrompt(depSpec, "", ""))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(dependent, "done")
	commit := e.waitLanding(dependent, "pushed")

	// The premise holds: the dependent's branch still descends from its
	// dependency's — the merge-base is the dependency's tip — so the
	// diff from that branch is the bug's shape. Both branches were
	// pruned when their tasks landed (§13.2); the landed tips are the
	// squash commits' own records.
	bare := strings.TrimPrefix(remote, "file://")
	depHead := landedBranchHead(t, remote, dep)
	if mb := strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", depHead, landedBranchHead(t, remote, dependent))); mb != depHead {
		t.Fatalf("merge-base(%s's tip, %s's tip) = %s, want the dependency's tip %s: the test stacked nothing", depBranch, branch, mb, depHead)
	}
	// The landing is clean and carries the dependent's change alone:
	// its squash sits on the target's moved head, main holds the seed
	// and one commit per landing, and the diff of the landing is the
	// task's own files.
	if got := parentOf(t, remote, commit); got != moved {
		t.Errorf("the dependent's squash sits on %s, want the target's head %s", got, moved)
	}
	if out := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--count", "main")); out != "4" {
		t.Errorf("commits on main = %s, want the seed, the dependency's squash, the move and the dependent's squash", out)
	}
	for _, f := range []string{"main:shared.txt", "main:task-" + strconv.FormatInt(dependent, 10) + ".txt"} {
		want := "hello\n"
		if f == "main:shared.txt" {
			want = "shared rewritten by the dependent\n"
		}
		if got := git(t, "", "--git-dir", bare, "show", f); got != want {
			t.Errorf("%s = %q, want %q", f, got, want)
		}
	}
	files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", moved, commit))
	want := []string{"shared.txt", "task-" + strconv.FormatInt(dependent, 10) + ".txt"}
	if len(files) != 2 || files[0] != want[0] || files[1] != want[1] {
		t.Errorf("the landing's diff = %v, want exactly the task's own files %v", files, want)
	}
}

// TestRunnerLandStackedOnLandedDependencyDoesNotRevertLaterLandings: the
// tree diff replaces the three-dot one only while the branch's tree
// holds the base's whole content. A dependent never rebuilt after
// another task landed on the target between its dependency's landing
// and its own — its tree lacks that landing, so the tree diff would
// carry the landing's reverse — keeps the three-dot diff from its
// dependency's branch and lands with its own change alone, the other
// task's work intact on the target (§7.1).
func TestRunnerLandStackedOnLandedDependencyDoesNotRevertLaterLandings(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	dep, work := e.landTest(t, remote, `{"gate_push":"auto"}`, stackSpec, stackCheck, stackReviewWorker)
	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitLanding(dep, "pushed")

	// Another task lands on the target after the dependency's landing;
	// the dependent's worktree, built from the dependency's branch, is
	// never rebuilt on it.
	moved := pushToMain(t, remote, "other.txt", "another task landed\n")

	dependent := e.seedTask("", "")
	file := "task-" + strconv.FormatInt(dependent, 10) + ".txt"
	branch := taskBranch(dependent, 1)
	depBranch := taskBranch(dep, 1)
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET base_ref = ?, check_cmd = ? WHERE id = ?`,
			depBranch, fmt.Sprintf("test \"$(cat %s)\" = hello", file), dependent)
		return err
	})
	if err != nil {
		t.Fatalf("seed the dependent: %v", err)
	}
	e.addDep(dependent, dep)
	setTestVar(t, "BRIGADA_TEST_BRANCH", branch)
	work = e.submitWork(dependent, prompt.ComposeWorkerPrompt(stackSpec, "", ""))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(dependent, "done")
	commit := e.waitLanding(dependent, "pushed")

	// The premise holds: the dependent's branch still descends from its
	// dependency's, and its tree lacks the target's later landing. Both
	// branches were pruned when their tasks landed (§13.2); the landed
	// tips are the squash commits' own records.
	bare := strings.TrimPrefix(remote, "file://")
	depHead := landedBranchHead(t, remote, dep)
	if mb := strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", depHead, landedBranchHead(t, remote, dependent))); mb != depHead {
		t.Fatalf("merge-base(%s's tip, %s's tip) = %s, want the dependency's tip %s: the test stacked nothing", depBranch, branch, mb, depHead)
	}
	// The landing is clean and carries the dependent's change alone:
	// its squash sits on the target's moved head, the other task's work
	// is intact, and the diff of the landing is the task's own file.
	if got := parentOf(t, remote, commit); got != moved {
		t.Errorf("the dependent's squash sits on %s, want the target's head %s", got, moved)
	}
	if out := strings.TrimSpace(git(t, "", "--git-dir", bare, "rev-list", "--count", "main")); out != "4" {
		t.Errorf("commits on main = %s, want the seed, the dependency's squash, the other task's landing and the dependent's squash", out)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:other.txt"); got != "another task landed\n" {
		t.Errorf("main's other.txt = %q, want the other task's landing intact", got)
	}
	if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", moved, commit)); len(files) != 1 || files[0] != file {
		t.Errorf("the landing's diff = %v, want exactly the task's own file [%s]", files, file)
	}
}

// TestRunnerLandPushPhaseOnAnotherRunner: the push phase needs nothing
// of the runner that squashed. That runner stops and loses its state
// directory; a second runner leases the push, fetches the recorded
// commit from the waiting ref and pushes it.
func TestRunnerLandPushPhaseOnAnotherRunner(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"ask"}`)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	script := reviewScript(reviewApproveResult)
	squasher := e.startLandRunner(t, script)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	commit := e.waitLanding(task, "waiting")
	squasher.stop(t)
	if err := os.RemoveAll(e.stateDir); err != nil {
		t.Fatal(err)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Fatalf("main moved while the push waited: %s, want the seed %s", got, seed)
	}

	other := e.startLandRunner(t, script, func(c *Config) {
		c.Token = e.secrets["r2"]
		c.StateDir = filepath.Join(t.TempDir(), "runner-state")
	})
	defer other.stop(t)
	ures, err := e.eng.PushApprove(e.ctx, remote)
	if err != nil || ures.Released != 1 {
		t.Fatalf("PushApprove = %+v, %v; want 1 released", ures, err)
	}
	if got := e.waitLanding(task, "pushed"); got != commit {
		t.Errorf("the pushed landing names %s, want the recorded commit %s", got, commit)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("main after the push = %s, want the recorded commit %s (no new squash)", got, commit)
	}
}

// TestRunnerLandGateNeverRecordsThePushCmd: gate_push never records the
// landing as local with the exact push command, pushes no branch of the
// user's — the commit waits on the remote's waiting ref, so the command
// runs from the user's own repository, which the test runs verbatim —
// and runs after_land after the landing.
func TestRunnerLandGateNeverRecordsThePushCmd(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	markers := markerDir(t)
	task, work := e.landTest(t, remote, `{"gate_push":"never","after_land":"echo after-land >> '`+markers+`/after-land'"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "local")
	cmd := "git fetch origin refs/brigada/land/main && git push origin FETCH_HEAD:refs/heads/main"
	if got := e.strOf("SELECT push_cmd FROM landings WHERE task_id = ?", task); got != cmd {
		t.Errorf("landing push_cmd = %q, want %q", got, cmd)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved under gate_push never: %s, want the seed %s", got, seed)
	}
	// The commit is durable on the waiting ref, and the recorded command
	// pushes it from a clone of the user's own, verbatim.
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != commit {
		t.Errorf("the waiting ref = %q, want the recorded commit %s", got, commit)
	}
	user := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, user)
	push := exec.Command("sh", "-c", cmd)
	push.Dir = user
	if err := push.Run(); err != nil {
		t.Fatalf("run the recorded push command in the user's clone: %v", err)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("main after the user's push = %s, want the recorded commit %s", got, commit)
	}
	e.waitUntil("after_land to run after the landing", func() bool {
		data, err := os.ReadFile(filepath.Join(markers, "after-land"))
		return err == nil && strings.Contains(string(data), "after-land")
	})
}

// TestRunnerLandJobConflict: a target that moved under the task's diff
// stops the landing — nothing pushed, no record, the conflicting files
// in the job's completion — and the task goes back to its author for a
// conflict round on the ref the squash conflicted on (§7.1).
func TestRunnerLandJobConflict(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work, runner := e.landTestRunner(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, conflictReviewWorker)
	// The conflict round the engine queues keeps the runner busy past the
	// checks below: stop it before the test's directories go.
	defer runner.stop(t)

	done := e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	_ = done
	// While the reviewer takes its second, another engineer lands on
	// main a change that collides with the task's.
	moved := pushToMain(t, remote, "work.txt", "goodbye\n")
	if moved == seed {
		t.Fatal("the conflicting push never moved main")
	}
	releaseReviewer(t, markers)
	e.waitConflictRound(task)
	if _, _, _, _, ok := e.landing(task); ok {
		t.Error("a conflicting landing was recorded")
	}
	if got := remoteBranchCommit(t, remote, "main"); got != moved {
		t.Errorf("main moved by the failed landing: %s, want %s", got, moved)
	}
	rec := e.strOf("SELECT result FROM jobs WHERE id = ?", e.landJobID(task))
	if !strings.Contains(rec, "work.txt") {
		t.Errorf("the landing record does not name the conflicting file: %s", rec)
	}
	// The conflict round names the published ref the squash was attempted
	// on (§7.1): the land target under auto. The record rides the result as
	// an escaped JSON string.
	if !strings.Contains(rec, `\"conflict_ref\":\"main\"`) {
		t.Errorf("the landing record does not name the conflict ref main: %s", rec)
	}
}

// waitConflictRound waits for the engine to answer the task's land
// conflict with a conflict round (§7.1): a fix job of round
// conflict_rounds whose grant names main, the ref the squash conflicted on.
func (e *testEnv) waitConflictRound(task int64) {
	e.t.Helper()
	e.waitUntil("the conflict round to be queued", func() bool {
		return e.strOf(`SELECT COALESCE((SELECT conflict_ref FROM jobs
			WHERE task_id = ? AND kind = 'fix' AND round = 'conflict_rounds' ORDER BY id LIMIT 1), '')`, task) == "main"
	})
}

// TestRunnerLandRefusesAMovedHead (§7.1): a result branch that moved
// after its approving review is refused — nothing squashed, nothing
// pushed, no record — and the task parks for the foreman, the reason
// naming the head that was approved.
func TestRunnerLandRefusesAMovedHead(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, conflictReviewWorker)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	branch := taskBranch(task, 1)
	approved := remoteBranchCommit(t, remote, branch)
	// While the reviewer takes its second, the branch gains a commit the
	// review never saw.
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", branch, remote, scratch)
	if err := os.WriteFile(filepath.Join(scratch, "extra.txt"), []byte("unreviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "after the review")
	git(t, scratch, "push", "-q", "origin", branch)
	releaseReviewer(t, markers)

	e.waitTaskState(task, "needs_foreman")
	if _, _, _, _, ok := e.landing(task); ok {
		t.Error("a landing of a moved head was recorded")
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved: %s, want the seed %s", got, seed)
	}
	why := e.strOf("SELECT payload FROM events WHERE task_id = ? AND kind = 'task_land_failed' ORDER BY id DESC LIMIT 1", task)
	if !strings.Contains(why, "not the approved head "+approved) {
		t.Errorf("the land failure = %s, want it to name the approved head %s", why, approved)
	}
}

// TestRunnerLandJobCheckFailure: a check that fails on the landed
// result parks the task with the log as the job's artifact, nothing
// pushed. The work round's own check passes — the project's default
// check is what the landing runs (§7.1).
func TestRunnerLandJobCheckFailure(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto","default_check":"test ! -f work.txt || { echo '--- FAIL: TestLanded'; exit 1; }"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "needs_foreman")
	why := e.strOf("SELECT payload FROM events WHERE task_id = ? AND kind = 'task_land_failed' ORDER BY id DESC LIMIT 1", task)
	if !strings.Contains(why, "failing tests: TestLanded") {
		t.Errorf("the land failure = %s, want it to name the failing test", why)
	}
	if _, _, _, _, ok := e.landing(task); ok {
		t.Error("a failed-check landing was recorded")
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved by the failed check: %s, want the seed %s", got, seed)
	}
	land := e.landJobID(task)
	if land == 0 {
		t.Fatal("no land job ran")
	}
	arts := e.artifacts(land)
	if _, ok := arts["check_log"]; !ok {
		t.Errorf("the failed landing left no check log artifact (has %v)", arts)
	}
}

// TestRunnerLandAfterLandFailure: an after_land that fails rides the
// record and the history — reported, never undone — and the landing it
// followed stays pushed.
func TestRunnerLandAfterLandFailure(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto","after_land":"echo after-land boom; exit 3"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	if err := e.strOf("SELECT after_land_error FROM landings WHERE task_id = ?", task); !strings.Contains(err, "exit 3") {
		t.Errorf("landing after_land_error = %q, want the after_land failure", err)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("the after_land failure undid the push: main = %s, want %s", got, commit)
	}
}

// landHookRemote is newRemote with a pre-receive hook that counts the
// pushes it sees for main and rejects the first n of them, as a target
// that refuses the landing's push would. Pushes to other branches —
// the work round's own — pass untouched.
func landHookRemote(t *testing.T, reject int) string {
	return landHookRefRemote(t, reject, "refs/heads/main")
}

// landHookRefRemote is landHookRemote for one named ref: the waiting
// ref under the ask and never gates, whose pushes another landing of
// the stack would race.
func landHookRefRemote(t *testing.T, reject int, ref string) string {
	t.Helper()
	// The hook runs under the runner's git push, whose environment no
	// longer carries the test's markers directory: the path is baked in.
	markers := ""
	for _, kv := range testVarsOf(t.Name()) {
		if v, ok := strings.CutPrefix(kv, "BRIGADA_TEST_MARKERS="); ok {
			markers = v
		}
	}
	if markers == "" {
		t.Fatal("landHookRefRemote needs markerDir(t) first")
	}
	remote := newRemote(t)
	hook := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
	script := `#!/bin/sh
while read old new r; do
	if [ "$r" = "` + ref + `" ]; then
		f="` + markers + `/pushes"
		n=$(($(cat "$f" 2>/dev/null || echo 0)+1))
		echo $n >"$f"
		if [ "$n" -le ` + strconv.Itoa(reject) + ` ]; then exit 1; fi
	fi
done
exit 0
`
	if err := writeExecutable(hook, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return remote
}

// TestRunnerLandPushRejectedTwiceLandsOnThird: a push the target
// rejected twice is retried from a fresh fetch and squash each time,
// and the third attempt lands — with land_ready run once, before the
// first attempt, and never again for the retries.
func TestRunnerLandPushRejectedTwiceLandsOnThird(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := landHookRemote(t, 2)
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto","land_ready":"echo once >> \"$TEST_MARKERS_DIR/land-ready\""}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("main = %s, want the third attempt's landing commit %s", got, commit)
	}
	e.waitUntil("three pushes to reach the hook", func() bool {
		data, err := os.ReadFile(filepath.Join(markers, "pushes"))
		return err == nil && strings.TrimSpace(string(data)) == "3"
	})
	ready, err := os.ReadFile(filepath.Join(markers, "land-ready"))
	if err != nil || strings.Count(string(ready), "once") != 1 {
		t.Errorf("land_ready ran %d times, want once before the first attempt alone", strings.Count(string(ready), "once"))
	}
}

// TestRunnerLandPushRejectedEveryAttemptFails: a push the target
// rejects on every attempt ends the job at the bound — five attempts —
// with nothing pushed, no record, and the failure naming the count and
// the target's movement; the task parks for the foreman.
func TestRunnerLandPushRejectedEveryAttemptFails(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := landHookRemote(t, 99)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "needs_foreman")
	if _, _, _, _, ok := e.landing(task); ok {
		t.Error("a landing whose push never took was recorded")
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved by the rejected landing: %s, want the seed %s", got, seed)
	}
	rec := e.strOf("SELECT result FROM jobs WHERE id = ?", e.landJobID(task))
	for _, want := range []string{"rejected after 5 attempts", "target moved"} {
		if !strings.Contains(rec, want) {
			t.Errorf("the failed landing's record lacks %q: %s", want, rec)
		}
	}
}

// TestRunnerLandRejectedThenMovedTargetConflicts: a target that moves
// between a rejected push and its retry ends the landing as a conflict
// on the retry's fresh squash, with no further retry — the record
// carries the file, nothing is pushed, and the task goes to its conflict
// round (§7.1). The landing
// check's own sleep holds the first attempt open while another
// engineer's push moves main under it, so its push is rejected as a
// real non-fast-forward.
func TestRunnerLandRejectedThenMovedTargetConflicts(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work, runner := e.landTestRunner(t, remote, `{"gate_push":"auto","default_check":": >> \"$TEST_MARKERS_DIR/checked\"; sleep 5; test \"$(cat work.txt)\" = hello"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))
	// The conflict round the engine queues keeps the runner busy past the
	// checks below: stop it before the test's directories go.
	defer runner.stop(t)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	// The first attempt's check has started and sleeps: while it waits,
	// another engineer lands on main a change that collides with the
	// task's, so the attempt's own push — squashed on the old head — is
	// rejected.
	e.waitUntil("the landing check to start", func() bool {
		_, err := os.Stat(filepath.Join(markers, "checked"))
		return err == nil
	})
	moved := pushToMain(t, remote, "work.txt", "goodbye\n")
	if moved == seed {
		t.Fatal("the conflicting push never moved main")
	}
	e.waitConflictRound(task)
	if _, _, _, _, ok := e.landing(task); ok {
		t.Error("a conflicting landing was recorded")
	}
	rec := e.strOf("SELECT result FROM jobs WHERE id = ?", e.landJobID(task))
	if !strings.Contains(rec, "work.txt") {
		t.Errorf("the landing record does not name the conflicting file: %s", rec)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != moved {
		t.Errorf("main = %s, want the moved head %s", got, moved)
	}
}

// TestRunnerLandWaitingRefPushRejectedRetries: under the ask gate a
// push the waiting ref rejects — another landing moved it first — is
// retried the same way, from a fresh fetch and squash, and the third
// attempt takes the ref: the landing waits there and main never moves.
func TestRunnerLandWaitingRefPushRejectedRetries(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := landHookRefRemote(t, 2, landWaitRef("main"))
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"ask"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "waiting")
	e.waitUntil("three pushes to reach the hook", func() bool {
		data, err := os.ReadFile(filepath.Join(markers, "pushes"))
		return err == nil && strings.TrimSpace(string(data)) == "3"
	})
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != commit {
		t.Errorf("the waiting ref = %q, want the third attempt's commit %s", got, commit)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved under gate_push ask: %s, want the seed %s", got, seed)
	}
}

// TestRunnerRecordsChangedPathsMatchedByLandGate: the work round's
// recorded paths — not the spec's words — are what the land gate's
// protected-path rule matches: a task that touched infra/** holds at
// the gate though its spec never says so, and nothing is pushed.
func TestRunnerRecordsChangedPathsMatchedByLandGate(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"approval_protected_paths":"infra/**","gate_push":"auto"}`,
		"A quiet refactor.", `test "$(cat infra/gateway.txt)" = gateway`, infraReviewWorker)

	done := e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	found := false
	for _, p := range res.ChangedPaths {
		if p == "infra/gateway.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("work result changed_paths = %v, want infra/gateway.txt among them", res.ChangedPaths)
	}
	e.waitTaskState(task, "done")
	e.waitUntil("the task to be held at the land gate", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", task) == 1
	})
	if reason := e.strOf("SELECT reason FROM land_holds WHERE task_id = ?", task); !strings.Contains(reason, "protected paths: infra/**") {
		t.Errorf("land hold reason = %q, want the protected path the work touched", reason)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", task); n != 0 {
		t.Errorf("land jobs = %d, want none while held", n)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved by a held landing: %s, want the seed %s", got, seed)
	}
}

// TestRunnerLandCheckRunsSetupAndSeesExtraRepos: the landing check runs
// after the task's recorded setup, in the landing clone, with the task's
// extra checkouts named (§5.7, §5.8): a default_check that needs either
// passes though the clone is another directory than the work's.
func TestRunnerLandCheckRunsSetupAndSeesExtraRepos(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	extra := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","default_check":"grep -qx \"$PWD\" \"$TEST_MARKERS_DIR/setup-dirs\" && test -f \"$BRIGADA_REPO_TOOLS/README.md\""}`)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	setup := `{"command":"echo \"$PWD\" >> \"$TEST_MARKERS_DIR/setup-dirs\"","timeout_minutes":5}`
	extras := `{"repos":[{"name":"tools","repo":"example.invalid/tools","url":"` + extra + `"}],"source":"task"}`
	err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET setup = ?, extra_repos = ? WHERE id = ?", e.sub(setup), extras, task)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	e.startLandRunner(t, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("remote main = %s, want the landing commit %s", got, commit)
	}
	data, _ := os.ReadFile(filepath.Join(markers, "setup-dirs"))
	if !strings.Contains(string(data), filepath.Join("lands", "task-"+strconv.FormatInt(task, 10))) {
		t.Errorf("setup never ran in the landing clone:\n%s", data)
	}
}

// TestRunnerLandFreshTargetCreatedFromDefault: a land_target the remote
// does not have yet is created from the default branch by the first
// landing, which pushes onto it; main is left alone.
func TestRunnerLandFreshTargetCreatedFromDefault(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	task, work := e.landTest(t, remote, `{"gate_push":"auto","land_target":"brigada/landed"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "brigada/landed"); got != commit {
		t.Errorf("remote brigada/landed = %q, want the landing commit %s", got, commit)
	}
	if got := parentOf(t, remote, commit); got != seed {
		t.Errorf("the landing's parent = %s, want the default branch's head %s", got, seed)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved: %s, want the seed %s", got, seed)
	}
}

// TestRunnerLandWithoutHostIdentity: on a host with no git identity at
// all, the landing clone commits under the runner's fallback identity
// (the mirror's), where it used to fail with "Author identity unknown".
func TestRunnerLandWithoutHostIdentity(t *testing.T) {
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto"}`)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	// No identity from anywhere: no environment, no global or system
	// config, and no guessing from the user and host names.
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// TestMain already set GIT_CONFIG entries 0 and 1 (gc.auto and
	// maintenance.auto); append rather than overwrite them.
	t.Setenv("GIT_CONFIG_COUNT", "3")
	t.Setenv("GIT_CONFIG_KEY_2", "user.useConfigOnly")
	t.Setenv("GIT_CONFIG_VALUE_2", "true")
	e.startRunner(writeWorkerScript(t, reviewScript(reviewApproveResult)), 100*time.Millisecond, withReviewerAgent)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitTaskState(task, "done")
	commit := e.waitLanding(task, "pushed")
	bare := strings.TrimPrefix(remote, "file://")
	if got := strings.TrimSpace(git(t, "", "--git-dir", bare, "show", "-s", "--format=%an <%ae>", commit)); got != "brigada runner <runner@brigada.invalid>" {
		t.Errorf("landing commit author = %q, want the fallback identity", got)
	}
}
