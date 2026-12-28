package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A land check that could not run (§5.5, §7.1): an environment failure of
// class check, never a failed check.

const landEnvCheckKey = "check:https://example.invalid/brigada.git"

// landCheckEnv is the completion of a landing whose check could not run.
func landCheckEnv() Completion {
	return Completion{Error: CheckEnvError(int(checkRunsMax)), ErrorKind: ErrorKindCheckEnv}
}

func (e *env) landCause(task int64) string {
	e.t.Helper()
	return e.str("SELECT land_env_cause FROM tasks WHERE id = ?", task)
}

// TestLandCheckEnvIsNotAFailedCheck: the task parks under the cause with
// one wake that names the land job, flags nothing for a retro, and
// land_retry takes it however often it happens: none of it counts toward
// the failed checks on the approved head.
func TestLandCheckEnvIsNotAFailedCheck(t *testing.T) {
	e := newEnv(t)
	author := e.parkLanding(landCheckEnv())
	land := e.int("SELECT MAX(id) FROM jobs WHERE kind = 'land'")
	if got := e.landCause(e.task); got != landEnvCheckKey {
		t.Fatalf("land cause = %q, want %q", got, landEnvCheckKey)
	}
	p, ok := e.taskEvent(e.task, evTaskLandFailed)
	if !ok || p.Reason != checkEnvMessage || p.Cause != landEnvCheckKey || p.CheckOutput != "" {
		t.Errorf("task_land_failed = %+v, want the message under the cause", p)
	}
	p, ok = e.taskEvent(e.task, evLandEnvFailed)
	if !ok || !strings.Contains(p.Reason, fmt.Sprintf("land job %d", land)) || !strings.Contains(p.Reason, checkEnvMessage) {
		t.Errorf("land_env_failed = %+v, want land job %d and the message", p, land)
	}
	if n := e.foremanJobs(); n != 1 {
		t.Errorf("foreman turns = %d, want 1", n)
	}
	for range landCheckFailureCap + 1 {
		if res := e.retryLanding(e.project, e.task); res.Outcome != LandRetryQueued {
			t.Fatalf("RetryLanding = %+v, want queued", res)
		}
		if ans := e.complete(e.leaseGit(author), landCheckEnv()); ans != AnsOK {
			t.Fatalf("complete the retried land job: %s", ans)
		}
	}
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		n, err := landCheckFailuresTx(tx, e.task)
		if n != 0 {
			t.Errorf("failed checks on the approved head = %d, want 0", n)
		}
		if err != nil {
			return err
		}
		flags, err := taskFlagsTx(tx, e.task)
		if slices.Contains(flags, flagLandFailed) {
			t.Errorf("flags = %v, want no failed landing", flags)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A real failed check still counts from one.
	if res := e.retryLanding(e.project, e.task); res.Outcome != LandRetryQueued {
		t.Fatalf("RetryLanding = %+v, want queued", res)
	}
	e.failLandCheck(author, e.task)
	if got := e.landCause(e.task); got != "" {
		t.Errorf("land cause after a failed check = %q, want none", got)
	}
	if res := e.retryLanding(e.project, e.task); res.Outcome != LandRetryQueued {
		t.Errorf("RetryLanding after the first failed check = %+v, want queued", res)
	}
}

// TestLandCheckEnvClearsOnlyOnACheckThatRan: the cause outlives a landing
// that reused its check, one that does not say its check ran, a push and a
// trailer, and ends with a landing whose own check passed. A network cause
// still ends with any landing.
func TestLandCheckEnvClearsOnlyOnACheckThatRan(t *testing.T) {
	record := func(pushed, more string) Completion {
		return Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"` + pushed + `"` + more + `}`}
	}
	land := func(c Completion) func(*env, int64, int64) {
		return func(e *env, author, task int64) {
			e.t.Helper()
			g := e.leaseGit(author)
			if g == nil || g.Kind != KindLand || g.TaskID != task {
				e.t.Fatalf("leased %+v, want the land job of task %d", g, task)
			}
			if ans := e.complete(g, c); ans != AnsOK {
				e.t.Fatalf("complete the landing: %s", ans)
			}
		}
	}
	network := Completion{Error: landEnvFetchErr}
	for _, tc := range []struct {
		name     string
		parked   Completion
		gate     string
		settle   func(e *env, author, task int64)
		recovers bool
	}{
		{"its own check ran", landCheckEnv(), GateAuto, land(record("pushed", `,"check_ran":true`)), true},
		{"its own check ran, push waits", landCheckEnv(), GateAsk, land(record("waiting", `,"check_ran":true`)), true},
		{"reused check", landCheckEnv(), GateAuto, land(record("pushed", `,"check_reused_job":1`)), false},
		{"no word of a check", landCheckEnv(), GateAuto, land(record("pushed", "")), false},
		{"push phase", landCheckEnv(), GateAsk, func(e *env, author, task int64) {
			land(record("waiting", `,"check_reused_job":1`))(e, author, task)
			if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
				e.t.Fatal(err)
			}
			land(Completion{Result: `{"target_branch":"main","commit":"abc123","pushed":"pushed"}`})(e, author, task)
		}, false},
		{"trailer", landCheckEnv(), GateAuto, func(e *env, _, task int64) {
			e.trailerOK(task)
			if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(task, "abc123")}); err != nil {
				e.t.Fatal(err)
			}
		}, false},
		{"network cause, reused check", network, GateAuto, land(record("pushed", `,"check_reused_job":1`)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("reviewer", "google", "implement", "review")
			e.setSettings(`{"land_batch_max":1,"gate_push":"` + tc.gate + `"}`)
			t1, t2 := e.task, e.addTask("{}")
			for _, task := range []int64{t1, t2} {
				e.runTaskToDone(task, author, reviewer)
			}
			land(tc.parked)(e, author, t1)
			if e.countEvents(evLandEnvFailed) != 1 {
				t.Fatal("the first landing opened no cause")
			}
			tc.settle(e, author, t2)
			if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", t2); n != 1 {
				t.Fatalf("landing records of task %d = %d, want 1", t2, n)
			}
			want := int64(0)
			if tc.recovers {
				want = 1
			}
			if got := e.countEvents(evLandEnvRecovered); got != want {
				t.Errorf("land_env_recovered events = %d, want %d", got, want)
			}
		})
	}
}

// TestLandBatchCheckEnvParksEveryOwnedMember: every member the batch still
// owns parks under the cause with one wake — one whose publication intent an
// earlier attempt's rejected push left behind included — and a member parked
// for its own failure keeps it, reported in the completion or before it.
func TestLandBatchCheckEnvParksEveryOwnedMember(t *testing.T) {
	e, tasks, g := leasedBatch(t)
	turns := e.foremanJobs()
	own := landMemberResult{TaskID: tasks[0], Outcome: landMemberParked,
		Record: &landRecord{TargetBranch: "main", Commit: "c0", CheckLog: "--- FAIL: TestOwn",
			CheckFailures: ExtractCheckFailures("--- FAIL: TestOwn\n")}}
	if ans, err := e.eng.LandProgress(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID,
		progressEntries(t, own, intentEntry(tasks[1], "c1", 1))); err != nil || ans != AnsOK {
		t.Fatalf("report the progress: %s, %v", ans, err)
	}
	b, err := json.Marshal(landBatchRecord{Batch: true, Error: checkEnvMessage, ErrorKind: ErrorKindCheckEnv})
	if err != nil {
		t.Fatal(err)
	}
	if ans := e.complete(g, Completion{Result: string(b)}); ans != AnsOK {
		t.Fatalf("complete the batch: %s", ans)
	}
	if got := e.landCause(tasks[0]); got != "" {
		t.Errorf("the member parked for its own check has cause %q, want none", got)
	}
	if p, ok := e.taskEvent(tasks[0], evTaskLandFailed); !ok || !isLandCheckFailure(p.Reason) {
		t.Errorf("its task_land_failed = %+v, want its own failed check", p)
	} else if !strings.Contains(p.Reason, "failing tests: TestOwn") || len(p.Reason) > noteBound {
		t.Errorf("its reason = %q, want the failing test named within the bound", p.Reason)
	}
	for _, id := range tasks[1:] {
		if state, cause := e.str("SELECT state FROM tasks WHERE id = ?", id), e.landCause(id); state != taskNeedsForeman || cause != landEnvCheckKey {
			t.Errorf("task %d is %s under %q, want needs_foreman under %q", id, state, cause, landEnvCheckKey)
		}
	}
	if n := e.countEvents(evLandEnvFailed); n != 1 {
		t.Errorf("land_env_failed events = %d, want 1", n)
	}
	if n := e.foremanJobs(); n != turns+1 {
		t.Errorf("foreman turns = %d, want one more than %d", n, turns)
	}
	if n := e.int("SELECT COUNT(*) FROM landings"); n != 0 {
		t.Errorf("landing records = %d, want none", n)
	}
}
