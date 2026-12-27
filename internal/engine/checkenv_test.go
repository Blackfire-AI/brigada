package engine

import (
	"strings"
	"testing"
	"time"
)

// A check that could not run on any of its runs (§5.5): the completion of
// kind check_env parks the task with its branch, and charges nothing.

const checkEnvMessage = "the check could not run: exit 75 on 3 runs"

// checkEnvOn is the completion the runner sends then: the branch it
// published and its size against the base.
func checkEnvOn(branch string) Completion {
	return Completion{Error: CheckEnvError(int(checkRunsMax)), ErrorKind: ErrorKindCheckEnv, SessionID: "hs-author-1",
		Branch: branch, FilesChanged: 3, LinesAdded: 120, LinesRemoved: 8}
}

// wantCheckEnvPark checks the whole park of g's task: the state, the one
// event, and everything the failure must not have caused. fixJobs is how
// many fix jobs the task had before the completion.
func wantCheckEnvPark(e *env, g *LeaseGrant, fixJobs int64) {
	e.t.Helper()
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		e.t.Fatalf("task state = %q, want needs_foreman; events %v", state, e.eventKinds())
	}
	p, ok := e.eventPayloadOf(evTaskFailed)
	if !ok || p.Reason != checkEnvMessage || p.ErrorKind != ErrorKindCheckEnv ||
		p.Branch != g.Branch || p.FilesChanged != 3 || p.LinesAdded != 120 || p.LinesRemoved != 8 {
		e.t.Errorf("task_failed = %+v (%t), want the message, the kind, branch %s and its size", p, ok, g.Branch)
	}
	if n := e.countEvents(evTaskFailed); n != 1 {
		e.t.Errorf("task_failed events = %d, want 1", n)
	}
	if got := e.str("SELECT status || ' ' || error_kind FROM jobs WHERE id = ?", g.JobID); got != "failed check_env" {
		e.t.Errorf("job = %q, want failed check_env", got)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE id = ? AND check_result IS NULL AND check_record = ''", g.JobID); n != 1 {
		e.t.Error("the job kept a check result or a check record")
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", e.task); n != fixJobs {
		e.t.Errorf("fix jobs = %d, want %d: no fix round", n, fixJobs)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND status IN ('queued', 'leased', 'running')", e.task); n != 0 {
		e.t.Errorf("%d live jobs of the task, want none", n)
	}
	for _, kind := range []string{evTaskRestarted, evTaskTierBumped, evTaskEffortBumped, evTaskHeavyRetry, evTaskLoop,
		evTaskOutOfRounds, evTaskFixRetry, evTaskInfraRetry, evAgentBroken} {
		if n := e.countEvents(kind); n != 0 {
			e.t.Errorf("%d %s events, want none", n, kind)
		}
	}
	if n := e.int("SELECT COUNT(*) FROM outcomes WHERE class = 'implement'"); n != 0 {
		e.t.Errorf("%d outcomes of the author, want none", n)
	}
	if h, why, _ := e.agentState(e.agentOf(g.LeaseOwner)); h != "ready" {
		e.t.Errorf("author agent = %s (%s), want ready", h, why)
	}
	if flags := e.flagsOf(e.task); len(flags) != 0 {
		e.t.Errorf("retro flags = %v, want none", flags)
	}
	if branch := e.str("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", e.task); branch != g.Branch {
		e.t.Errorf("task branch = %q, want the published %q", branch, g.Branch)
	}
}

func TestCheckEnvParksTheWorkJob(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "openai", "implement") // an automatic restart would have somewhere to go
	g := e.runningWork(author)
	if ans := e.complete(g, checkEnvOn(g.Branch)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	wantCheckEnvPark(e, g, 0)
	wantCheckEnvContinue(e, g)
}

// wantCheckEnvContinue: the continue restart takes the park, and the fresh
// attempt is seeded from the branch the run published.
func wantCheckEnvContinue(e *env, g *LeaseGrant) {
	e.t.Helper()
	res, err := e.continueRestart(e.task, "")
	if err != nil || res.Answer != AnsCreated {
		e.t.Fatalf("continue restart = %+v, %v, want created", res, err)
	}
	if seed := e.str("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", res.JobID); seed != g.Branch {
		e.t.Errorf("fresh attempt seed = %q, want %q", seed, g.Branch)
	}
	if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || p.Branch != g.Branch {
		e.t.Errorf("task_restarted = %+v (%t), want the seed %s", p, ok, g.Branch)
	}
}

// TestCheckEnvWithNoBranchRefusesContinue: a park that names no branch has
// no work to continue from, and says so.
func TestCheckEnvWithNoBranchRefusesContinue(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.runningWork(author)
	if ans := e.complete(g, checkEnvOn("")); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if _, err := e.continueRestart(e.task, ""); err == nil || !strings.Contains(err.Error(), "published no branch") {
		t.Errorf("continue restart = %v, want the no-branch refusal", err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state = %q, want needs_foreman", state)
	}
	if n := e.restartJobs(e.task); n != 0 {
		t.Errorf("restart jobs = %d, want none", n)
	}
}

func TestCheckEnvParksTheFixJob(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "openai", "implement")
	g := driveFixRound(e, author, roundFix)
	if ans := e.complete(g, checkEnvOn(g.Branch)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	wantCheckEnvPark(e, g, 1)
	wantCheckEnvContinue(e, g)
}

// TestCheckEnvParksTheConflictRound: the round is spent like any other,
// no second one is queued and the task does not go to a review.
func TestCheckEnvParksTheConflictRound(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.landConflict(author)
	outcomes := e.int("SELECT COALESCE(SUM(attempts), 0) FROM outcomes")
	g := e.authorLease(author)
	if g == nil || g.ConflictRef == "" {
		t.Fatalf("lease = %+v, want the conflict round", g)
	}
	if ans := e.complete(g, checkEnvOn(g.Branch)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Fatalf("task state = %q, want needs_foreman", state)
	}
	if p, ok := e.eventPayloadOf(evTaskFailed); !ok || p.Reason != checkEnvMessage || p.Branch != g.Branch {
		t.Errorf("task_failed = %+v (%t), want the message and branch %s", p, ok, g.Branch)
	}
	if n := e.conflictRounds(e.task); n != 1 {
		t.Errorf("conflict rounds = %d, want the one", n)
	}
	if n := e.int("SELECT COALESCE(SUM(attempts), 0) FROM outcomes"); n != outcomes {
		t.Errorf("outcome attempts = %d, want %d as before the round", n, outcomes)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND status IN ('queued', 'leased', 'running')", e.task); n != 0 {
		t.Errorf("%d live jobs of the task, want none", n)
	}
	wantCheckEnvContinue(e, g)
}

// TestContinueRestartStillRefusesAFailedRun: beside the check_env park, a
// failed run that was not stopped is refused, a branch-guard refusal that
// names a salvage branch included.
func TestContinueRestartStillRefusesAFailedRun(t *testing.T) {
	for name, completion := range map[string]func(g *LeaseGrant) Completion{
		"failed run": func(*LeaseGrant) Completion { return Completion{Error: "worker CLI failed"} },
		"guard refusal of a run not stopped": func(g *LeaseGrant) Completion {
			return Completion{Error: "branch guard: wrong branch; " + SalvagedText(SalvageBranch(g.Branch, g.JobID)), ErrorKind: ErrorKindBranchGuard}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			g := e.runningWork(author)
			if ans := e.complete(g, completion(g)); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
				t.Fatalf("task state = %q, want needs_foreman; events %v", state, e.eventKinds())
			}
			if _, err := e.continueRestart(e.task, ""); err == nil || !strings.Contains(err.Error(), "parked by a failed run") {
				t.Errorf("continue restart = %v, want the failed-run refusal", err)
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
				t.Errorf("task state after the refusal = %q, want needs_foreman", state)
			}
			if n := e.restartJobs(e.task); n != 0 {
				t.Errorf("restart jobs after the refusal = %d, want none", n)
			}
		})
	}
}

// TestCheckEnvIsNoLoopRepeat: a check that could not run is no failure of
// the chain the loop signal reads, even right behind two equal ones.
func TestCheckEnvIsNoLoopRepeat(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ExactRoundCaps = &RoundCaps{Fix: 5, Review: 2, Restart: 3} })
	author := e.agented("author", "anthropic", "implement")
	e.submit(e.work())
	e.runWork(author, failCheckWith("--- FAIL: TestBoom"))
	e.runWork(author, failCheckWith("--- FAIL: TestBoom"))
	e.runWork(author, checkEnvOn("task/1-1"))
	if n := e.countEvents(evTaskLoop); n != 0 {
		t.Errorf("task_loop events = %d, want none", n)
	}
	if n := e.countEvents(evTaskCheckFailed); n != 2 {
		t.Errorf("task_check_failed events = %d, want the two real ones", n)
	}
}

// TestCheckEnvCountsNoFailureStreak: any number of them breaks no agent,
// and one between two real failures neither pads nor masks them.
func TestCheckEnvCountsNoFailureStreak(t *testing.T) {
	e := newEnv(t)
	a := e.addAgent(e.runner1, "claude", "sonnet", "work")
	run := func(c Completion) {
		t.Helper()
		e.runPinned(e.runner1, "claude", c)
		e.clock.Advance(time.Second)
	}
	for range 3 {
		run(checkEnvOn("task/1-1"))
	}
	run(Completion{Error: "worker CLI failed"})
	run(checkEnvOn("task/1-1"))
	if h, why, _ := e.agentState(a); h != "ready" {
		t.Fatalf("agent = %s (%s) after one real failure, want ready", h, why)
	}
	run(Completion{Error: "worker CLI failed"})
	if h, _, _ := e.agentState(a); h != "broken" {
		t.Errorf("agent = %s after two real failures, want broken", h)
	}
}

// TestCheckEnvKeepsTheWorkOnAPendingRestart: a stop-running restart asked
// for while the check waits starts from the branch the run published.
func TestCheckEnvKeepsTheWorkOnAPendingRestart(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.runningWork(author)
	if _, err := e.eng.RestartTaskWith(e.ctx, e.project, e.task, "narrower", RestartOptions{StopRunning: true}); err != nil {
		t.Fatalf("stop-running restart: %v", err)
	}
	if ans := e.complete(g, checkEnvOn(g.Branch)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if seed := e.str("SELECT COALESCE(seed_branch, '') FROM jobs WHERE task_id = ? AND restart = 1", e.task); seed != g.Branch {
		t.Errorf("the restart's seed = %q, want %q", seed, g.Branch)
	}
}

// TestCheckEnvWakeLine: the foreman's line names the branch and its size,
// and offers the continue restart.
func TestCheckEnvWakeLine(t *testing.T) {
	text := wakeEventText(evTaskFailed, `{"reason":"`+checkEnvMessage+`","error_kind":"check_env","branch":"brigada/task-1","files_changed":3,"lines_added":120,"lines_removed":8}`)
	if !strings.Contains(text, checkEnvMessage) || !strings.Contains(text, "brigada/task-1 (3 files changed, +120/-8") {
		t.Errorf("line = %q, want the message, the branch and its size", text)
	}
	if !strings.Contains(text, "a restart may continue from it") || strings.Contains(text, "stopped") {
		t.Errorf("line = %q, want the continue offer and no word of a stopped run", text)
	}
}

// TestExit75FromAnOlderRunnerIsAFailedCheck: a runner that does not know
// the code reports a check result with it, which is a failed check.
func TestExit75FromAnOlderRunnerIsAFailedCheck(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.runningWork(author)
	c := doneOn(g.Branch, `{"exit_code":75,"timed_out":false,"output_tail":"no database"}`)
	c.CheckRecord = "sha256:x"
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if n := e.countEvents(evTaskCheckFailed); n != 1 {
		t.Errorf("task_check_failed events = %d, want 1", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", e.task); n != 1 {
		t.Errorf("fix jobs = %d, want the ordinary fix round", n)
	}
	if rec := e.str("SELECT check_record FROM jobs WHERE id = ?", g.JobID); rec != "" {
		t.Errorf("check_record = %q, want none", rec)
	}
}
