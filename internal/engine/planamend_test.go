package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// amend runs AmendPlan and fails the test on a refusal.
func (e *env) amend(plan int64, am PlanAmendment) AmendPlanResult {
	e.t.Helper()
	res, err := e.eng.AmendPlan(e.ctx, e.project, plan, am)
	if err != nil {
		e.t.Fatalf("amend plan %d: %v", plan, err)
	}
	return res
}

// cancels names tasks to cancel, by name or id, with no reason.
func cancels(refs ...string) []PlanCancel {
	out := make([]PlanCancel, len(refs))
	for i, r := range refs {
		out[i] = PlanCancel{Task: r}
	}
	return out
}

// TestAmendCancelRecordsReason: each task an amendment newly cancels
// records one task_cancelled_by_amend event with the plan, the reason
// verbatim and the caller; a blank or missing reason cancels as before
// and is recorded as "no reason given"; an already cancelled task
// records nothing.
func TestAmendCancelRecordsReason(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "answer"},
		{Name: "b", Spec: "b", Class: "answer"},
		{Name: "keep", Spec: "keep", Class: "answer"},
	})
	a, b := res.Tasks[0].TaskID, res.Tasks[1].TaskID
	why := "superseded by \"task 9\"\n<b>landed</b> elsewhere & done\n"
	am := e.amend(res.PlanID, PlanAmendment{
		Cancel: []PlanCancel{{Task: "a", Reason: why}, {Task: fmt.Sprint(b), Reason: "  \n"}},
		Caller: "foreman",
	})
	if len(am.Cancelled) != 2 {
		t.Fatalf("cancelled = %v, want a and b", am.Cancelled)
	}
	read := func(task int64) []eventPayload {
		t.Helper()
		var out []eventPayload
		err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT payload FROM events WHERE kind = ? AND task_id = ? ORDER BY id`, evTaskCancelledByAmend, task)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					return err
				}
				var p eventPayload
				if err := json.Unmarshal([]byte(s), &p); err != nil {
					return fmt.Errorf("payload %s: %w", s, err)
				}
				out = append(out, p)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatalf("read the task_cancelled_by_amend events: %v", err)
		}
		return out
	}
	if got := read(a); len(got) != 1 || got[0].Reason != why || got[0].Caller != "foreman" || got[0].Plan != res.PlanID || got[0].Status != taskCancelled {
		t.Errorf("a's events = %+v, want one with the reason verbatim, the foreman caller and the plan", got)
	}
	if got := read(b); len(got) != 1 || got[0].Reason != "no reason given" || got[0].Caller != "foreman" {
		t.Errorf("b's events = %+v, want one recorded as no reason given", got)
	}
	if got := e.taskState(b); got != taskCancelled {
		t.Errorf("b = %q, want cancelled despite the blank reason", got)
	}

	// An already cancelled task records nothing more.
	e.amend(res.PlanID, PlanAmendment{Cancel: []PlanCancel{{Task: "a", Reason: "again"}}, Caller: "user"})
	if got := read(a); len(got) != 1 {
		t.Errorf("a's events after a repeat cancel = %+v, want still one", got)
	}

	// A bare name, no reason at all, is recorded the same way.
	e.amend(res.PlanID, PlanAmendment{Cancel: cancels("keep"), Caller: "user"})
	if got := read(res.Tasks[2].TaskID); len(got) != 1 || got[0].Reason != "no reason given" || got[0].Caller != "user" {
		t.Errorf("keep's events = %+v, want one recorded as no reason given by the user", got)
	}
}

func (e *env) taskState(id int64) string {
	e.t.Helper()
	return e.str("SELECT state FROM tasks WHERE id = ?", id)
}

func (e *env) queuedWork(task int64) int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", task)
}

func (e *env) planOutcome(agent int64) (attempts, successes int64) {
	e.t.Helper()
	return e.int("SELECT COALESCE(SUM(attempts), 0) FROM outcomes WHERE agent_id = ? AND class = 'plan'", agent),
		e.int("SELECT COALESCE(SUM(successes), 0) FROM outcomes WHERE agent_id = ? AND class = 'plan'", agent)
}

// TestAmendAddsAndCancels: an added task with no deps starts at once, one
// that waits on a plan task stays pending, a cancelled task is cancelled
// with its live job stopped, and one plan_amended event says so.
func TestAmendAddsAndCancels(t *testing.T) {
	e := newEnv(t)
	res := e.twoStep()
	build, ship := res.Tasks[0], res.Tasks[1]

	am := e.amend(res.PlanID, PlanAmendment{
		Add: []PlanTask{
			{Name: "lint", Spec: "lint it", Class: "answer", Tier: "light", Effort: "low"},
			{Name: "docs", Spec: "document it", Class: "answer", Deps: []string{"build", "lint"}},
		},
		Cancel: cancels("ship"),
	})
	if am.State != "active" || len(am.Added) != 2 || len(am.Cancelled) != 1 || am.Cancelled[0] != ship.TaskID {
		t.Fatalf("amendment = %+v, want 2 added, ship cancelled, plan active", am)
	}
	lint, docs := am.Added[0], am.Added[1]
	for col, want := range map[string]string{"tier": "light", "effective_tier": "light", "effort": "low"} {
		if got := e.str("SELECT "+col+" FROM tasks WHERE id = ?", lint.TaskID); got != want {
			t.Errorf("%s = %q, want %q", col, got, want)
		}
	}
	if lint.JobID == 0 || docs.JobID != 0 {
		t.Errorf("added = %+v, want lint started and docs waiting", am.Added)
	}
	if got := e.taskState(lint.TaskID); got != taskReady {
		t.Errorf("lint state = %q, want ready", got)
	}
	if got := e.taskState(docs.TaskID); got != taskPending {
		t.Errorf("docs state = %q, want pending", got)
	}
	if got := e.taskState(ship.TaskID); got != taskCancelled {
		t.Errorf("ship state = %q, want cancelled", got)
	}
	if got := e.int("SELECT COUNT(*) FROM task_deps WHERE task_id = ?", docs.TaskID); got != 2 {
		t.Errorf("docs deps = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_amended'"); got != 1 {
		t.Errorf("plan_amended events = %d, want 1", got)
	}

	// Cancelling a running task stops its job. Its pending dependent
	// docs cannot be left pointing at it (§6.2), so the same amendment
	// cancels that too.
	g := e.leaseAny(e.runner1)
	if g == nil || g.TaskID != build.TaskID {
		t.Fatalf("lease = %+v, want build's job", g)
	}
	e.amend(res.PlanID, PlanAmendment{Cancel: cancels("build", "docs")})
	if got := e.str("SELECT status FROM jobs WHERE id = ?", build.JobID); got != statusCancelled {
		t.Errorf("build's job = %q, want cancelled", got)
	}
	if got := e.taskState(docs.TaskID); got != taskCancelled {
		t.Errorf("docs state = %q, want cancelled with its dependency", got)
	}
	// A done task cannot be cancelled, an unknown one is refused.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("nope")}); err == nil {
		t.Error("cancelling an unknown task succeeded")
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{}); err == nil {
		t.Error("an empty amendment succeeded")
	}
	// A task cannot be added with a duplicate name or an unknown dep.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "lint", Spec: "x"}}}); err == nil || !strings.Contains(err.Error(), "unique") {
		t.Errorf("duplicate name err = %v", err)
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{{Spec: "x", Deps: []string{"ghost"}}}}); err == nil {
		t.Error("an unknown dep succeeded")
	}
}

// TestAmendRepointsOffFailedTask: the dependent of a task that failed
// never starts on its own; re-pointed to a replacement it waits for that,
// re-pointed to nothing it starts in the amendment's own transaction.
func TestAmendRepointsOffFailedTask(t *testing.T) {
	e := newEnv(t)
	res := e.twoStep()
	build, ship := res.Tasks[0], res.Tasks[1]
	e.exec("UPDATE tasks SET effective_tier = 'heavy', effective_effort = 'high' WHERE plan_id = ?", res.PlanID)
	e.complete(e.leaseAny(e.runner1), Completion{Result: `{"status":"failed","summary":"no clone"}`})
	// The engine parks a failed task at needs_foreman; a task that
	// failed for good is the same row at failed.
	e.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", build.TaskID)

	// Depending on the failed task is refused outright.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "again", Spec: "again", Deps: []string{"build"}}},
	}); err == nil || !strings.Contains(err.Error(), "never be done") {
		t.Fatalf("dep on a failed task err = %v, want a refusal", err)
	}

	am := e.amend(res.PlanID, PlanAmendment{
		Add:      []PlanTask{{Name: "build2", Spec: "build it right", Class: "answer"}},
		Retarget: []PlanRetarget{{Task: "ship", Deps: []string{"build2"}}},
	})
	build2 := am.Added[0]
	if len(am.Retargeted) != 1 || am.Retargeted[0] != ship.TaskID {
		t.Fatalf("amendment = %+v, want ship re-pointed", am)
	}
	if got := e.taskState(ship.TaskID); got != taskPending {
		t.Errorf("ship state = %q, want pending behind build2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM task_deps WHERE task_id = ? AND depends_on_task_id = ?", ship.TaskID, build.TaskID); got != 0 {
		t.Errorf("ship still depends on the failed task")
	}
	g := e.leaseAny(e.runner1)
	if g == nil || g.TaskID != build2.TaskID {
		t.Fatalf("lease = %+v, want build2", g)
	}
	e.complete(g, done())
	if got := e.taskState(ship.TaskID); got != taskReady {
		t.Errorf("ship state = %q, want ready once build2 is done", got)
	}

	// Dropping the dependency starts the waiting task at once.
	e2 := newEnv(t)
	res2 := e2.twoStep()
	e2.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", res2.Tasks[0].TaskID)
	e2.amend(res2.PlanID, PlanAmendment{Retarget: []PlanRetarget{{Task: "ship", Deps: nil}}})
	if got := e2.taskState(res2.Tasks[1].TaskID); got != taskReady || e2.queuedWork(res2.Tasks[1].TaskID) != 1 {
		t.Errorf("ship = %q with %d queued jobs, want ready with its work job", got, e2.queuedWork(res2.Tasks[1].TaskID))
	}

	// Only a waiting task can be re-pointed.
	if _, err := e2.eng.AmendPlan(e2.ctx, e2.project, res2.PlanID, PlanAmendment{Retarget: []PlanRetarget{{Task: "ship", Deps: nil}}}); err == nil {
		t.Error("re-pointing a ready task succeeded")
	}
}

// TestAmendCycleRefusesWhole: a cycle through a re-pointed edge refuses
// the whole amendment — the task it adds does not land either.
func TestAmendCycleRefusesWhole(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "answer"},
		{Name: "b", Spec: "b", Class: "answer", Deps: []string{"a"}},
		{Name: "c", Spec: "c", Class: "answer", Deps: []string{"b"}},
	})
	before := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ?", res.PlanID)
	events := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_amended'")
	_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add:      []PlanTask{{Name: "d", Spec: "d", Class: "answer"}},
		Retarget: []PlanRetarget{{Task: "b", Deps: []string{"c"}}},
	})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cyclic amendment err = %v, want a cycle refusal", err)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ?", res.PlanID); got != before {
		t.Errorf("tasks = %d, want %d: the refusal was partial", got, before)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_amended'"); got != events {
		t.Errorf("a refused amendment left an event")
	}
	if got := e.int("SELECT COUNT(*) FROM task_deps WHERE task_id = ?", res.Tasks[1].TaskID); got != 1 {
		t.Errorf("b's deps = %d, want its original one", got)
	}
	// A cycle among added tasks is refused too.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "x", Spec: "x", Deps: []string{"y"}},
		{Name: "y", Spec: "y", Deps: []string{"x"}},
	}}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("added cycle err = %v", err)
	}
}

// TestAmendJudgesAddedTasks: an amendment of an active plan is judged by
// what it adds — and now against the task-count envelope too: growing the
// plan past approval_max_tasks holds the tasks it adds at the plan gate
// with the max_tasks reason naming the post-amendment total, the plan
// staying active while its earlier work runs on.
func TestAmendJudgesAddedTasks(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 3}`)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "answer"},
		{Name: "b", Spec: "b", Class: "answer"},
	})
	e.assertRuns(res, 2)

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "c", Spec: "c", Class: "answer"},
		{Name: "d", Spec: "d", Class: "answer", Deps: []string{"a"}},
	}})
	if am.State != "active" || len(am.Held) != 2 || len(am.Reasons) != 0 {
		t.Fatalf("amendment = %+v, want active with the two added tasks held and no reasons", am)
	}
	for _, h := range am.Held {
		if !strings.Contains(h.Reason, "4 tasks, over the limit of 3") {
			t.Errorf("held = %+v, want the max_tasks reason naming the post-amendment total", h)
		}
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Errorf("plan state = %q, want active", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_awaiting_approval'"); got != 0 {
		t.Errorf("plan_awaiting_approval events = %d, want none", got)
	}
	// The added tasks hold at the plan gate: neither runs, d's dependency
	// notwithstanding.
	for _, a := range am.Added {
		if got := e.taskState(a.TaskID); got != taskNeedsForeman || a.JobID != 0 {
			t.Errorf("added task %d = %q job %d, want needs_foreman with no job", a.TaskID, got, a.JobID)
		}
	}
	// The plan's earlier work is untouched: a and b are still ready.
	for _, task := range res.Tasks {
		if got := e.taskState(task.TaskID); got != taskReady {
			t.Errorf("existing task %d = %q, want ready", task.TaskID, got)
		}
	}
	// A plan grown under the limit is not held: the added tasks run.
	e.setSettings(`{"approval_max_tasks": 5}`)
	am2 := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "e", Spec: "e", Class: "answer"}}})
	if am2.State != "active" || len(am2.Held) != 0 {
		t.Fatalf("amendment under the limit = %+v, want active with nothing held", am2)
	}
	if got := e.taskState(am2.Added[0].TaskID); got != taskReady || am2.Added[0].JobID == 0 {
		t.Errorf("e = %q job %d, want ready with a job", got, am2.Added[0].JobID)
	}
}

// TestAmendMaxTasksHoldReleasesAndStopsAsking (§6.3): a task an amendment
// held for growing the plan past approval_max_tasks releases through
// brigada plan approve, and --and-stop-asking raises approval_max_tasks
// to the post-amendment total so the same shape no longer asks.
func TestAmendMaxTasksHoldReleasesAndStopsAsking(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 2}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
	e.assertRuns(res, 1)

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "b", Spec: "b", Class: "answer"},
		{Name: "c", Spec: "c", Class: "answer"},
	}})
	if am.State != "active" || len(am.Held) != 2 {
		t.Fatalf("amendment = %+v, want active with the two added tasks held", am)
	}

	dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if len(dec.Settings) != 1 || dec.Settings[0] != "approval_max_tasks=3" {
		t.Fatalf("settings = %v, want approval_max_tasks raised to the post-amendment total", dec.Settings)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"approval_max_tasks":3`) {
		t.Errorf("settings = %s, want approval_max_tasks 3", got)
	}
	// The held tasks release into the ready wave.
	for _, h := range am.Held {
		if got := e.taskState(h.TaskID); got != taskReady {
			t.Errorf("released task %d = %q, want ready", h.TaskID, got)
		}
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'queued'"); got != 3 {
		t.Errorf("queued work jobs = %d, want 3 after the release", got)
	}
}

// TestAmendHoldsTrippingAddedTask: an added task that trips a plan rule
// is held alone — parked at needs_foreman with a needs-you line naming
// the rule — while the plan stays active and the rest runs on.
func TestAmendHoldsTrippingAddedTask(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_protected_paths": ["go.mod"]}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
	e.assertRuns(res, 1)

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "touch", Spec: "edit go.mod", Class: "answer"},
		{Name: "clean", Spec: "do something else", Class: "answer"},
	}})
	if am.State != "active" || len(am.Held) != 1 {
		t.Fatalf("amendment = %+v, want active with one held task", am)
	}
	held := am.Held[0]
	if held.Name != "touch" || !strings.Contains(held.Reason, "protected paths: go.mod") {
		t.Errorf("held = %+v, want the touch task with the protected-path reason", held)
	}
	if got := e.taskState(held.TaskID); got != taskNeedsForeman {
		t.Errorf("held task state = %q, want needs_foreman", got)
	}
	if got := e.queuedWork(held.TaskID); got != 0 {
		t.Errorf("held task has %d queued jobs, want none", got)
	}
	// The clean task runs on.
	clean := am.Added[1]
	if got := e.taskState(clean.TaskID); got != taskReady || clean.JobID == 0 {
		t.Errorf("clean task = %q job %d, want ready with a job", got, clean.JobID)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Errorf("plan state = %q, want active", got)
	}
	if p, ok := e.eventPayloadOf(evTaskPlanHeld); !ok || !strings.Contains(p.Reason, "protected paths: go.mod") {
		t.Errorf("task_plan_held event = %+v, want the rule named", p)
	}

	// The needs-you queue names the held task and the rule.
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range st.NeedsYou {
		if it.Kind == "task" && it.ID == held.TaskID {
			found = true
			if it.State != taskNeedsForeman || !strings.Contains(it.Reason, "protected paths: go.mod") {
				t.Errorf("needs-you entry = %+v, want needs_foreman naming the rule", it)
			}
		}
	}
	if !found {
		t.Errorf("needs-you entries = %+v, want the held task", st.NeedsYou)
	}

	// A class outside approval_classes trips the same way.
	e2 := newEnv(t)
	e2.setSettings(`{"approval_classes": ["implement"]}`)
	res2 := e2.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "implement"}})
	am2 := e2.amend(res2.PlanID, PlanAmendment{Add: []PlanTask{{Name: "deploy", Spec: "deploy it", Class: "answer"}}})
	if am2.State != "active" || len(am2.Held) != 1 || !strings.Contains(am2.Held[0].Reason, "class answer outside") {
		t.Fatalf("amendment = %+v, want active with the answer task held for its class", am2)
	}
	if got := e2.taskState(am2.Held[0].TaskID); got != taskNeedsForeman {
		t.Errorf("answer task state = %q, want needs_foreman", got)
	}
}

// TestAmendCancellingRepointingRetieringNeverHolds: the per-task rules
// apply only to tasks the amendment adds; cancelling, re-pointing or
// retiering an existing task never holds it, whatever it trips.
func TestAmendCancellingRepointingRetieringNeverHolds(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_classes": ["implement"]}`)
	// A plan full of answer tasks would be held at creation, so build one
	// with an allowed class and then amend its tasks in place.
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "implement"},
		{Name: "b", Spec: "b", Class: "implement", Deps: []string{"a"}},
	})
	am := e.amend(res.PlanID, PlanAmendment{
		Retarget: []PlanRetarget{{Task: "b", Deps: nil}},
		Retier:   []PlanRetier{{Task: "a", Tier: "heavy"}},
	})
	if am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("amendment = %+v, want active with nothing held", am)
	}
	if got := e.taskState(res.Tasks[1].TaskID); got != taskReady {
		t.Errorf("b state = %q, want ready after the re-point", got)
	}
	if got := e.str("SELECT tier FROM tasks WHERE id = ?", res.Tasks[0].TaskID); got != "heavy" {
		t.Errorf("a tier = %q, want heavy", got)
	}
	am = e.amend(res.PlanID, PlanAmendment{Cancel: cancels("a")})
	if am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("cancelling amendment = %+v, want active with nothing held", am)
	}
}

// TestCancelledFailureIsNotPlannerSuccess: a task parked at needs_foreman
// and then cancelled by the foreman is an abandoned failure — the plan
// closes as a failure — while dropping a task before it started is a
// skip that leaves the plan a success.
func TestCancelledFailureIsNotPlannerSuccess(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	res := e.createPlan([]PlanTask{{Name: "solo", Spec: "do it", Class: "answer"}})
	e.complete(e.leaseAny(e.runner1), Completion{Result: `{"status":"failed","summary":"no clone"}`})
	am := e.amend(res.PlanID, PlanAmendment{Cancel: cancels("solo")})
	if am.State != planDone {
		t.Fatalf("amendment = %+v, want the plan closed", am)
	}
	if a, s := e.planOutcome(agent); a != 1 || s != 0 {
		t.Errorf("plan outcome = %d/%d, want one failure for an abandoned failed task", s, a)
	}
	if p := e.str("SELECT payload FROM events WHERE kind = 'plan_done'"); !strings.Contains(p, "without the user's approval") {
		t.Errorf("plan_done payload = %s, want the abandoned task named", p)
	}

	// A done task plus one the foreman alone dropped before it started:
	// no one approved the skip, so still a failure.
	res2 := e.createPlan([]PlanTask{
		{Name: "one", Spec: "one", Class: "answer"},
		{Name: "extra", Spec: "extra", Class: "answer", Deps: []string{"one"}},
	})
	e.complete(e.leaseAny(e.runner1), done())
	e.amend(res2.PlanID, PlanAmendment{Cancel: cancels("extra")})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res2.PlanID); got != planDone {
		t.Fatalf("plan 2 = %q, want done", got)
	}
	if a, s := e.planOutcome(agent); a != 2 || s != 0 {
		t.Errorf("plan outcome = %d/%d, want 0/2: an unapproved skip is no success", s, a)
	}

	// The same cancellation with the user's approval is a skip.
	res3 := e.createPlan([]PlanTask{
		{Name: "one", Spec: "one", Class: "answer"},
		{Name: "extra", Spec: "extra", Class: "answer", Deps: []string{"one"}},
	})
	e.complete(e.leaseAny(e.runner1), done())
	e.amend(res3.PlanID, PlanAmendment{Cancel: cancels("extra"), SkipApproved: true})
	if a, s := e.planOutcome(agent); a != 3 || s != 1 {
		t.Errorf("plan outcome = %d/%d, want 1/3: the approved skip is no failure", s, a)
	}
}

// TestRestartedThenCancelledIsNotLaundered: a failed task restarted to
// ready and then cancelled by the foreman is still an abandoned failure.
func TestRestartedThenCancelledIsNotLaundered(t *testing.T) {
	// The agent serves the heavy tier the task asks (issue #263's floor).
	e := newEnvCfg(t, func(c *Config) { c.Caps.Tier = map[string]string{"claude/sonnet": "heavy"} })
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	res := e.createPlan([]PlanTask{{Name: "solo", Spec: "do it", Class: "answer"}})
	e.exec("UPDATE tasks SET effective_tier = 'heavy', effective_effort = 'high' WHERE plan_id = ?", res.PlanID)
	e.complete(e.leaseAny(e.runner1), Completion{Result: `{"status":"failed","summary":"no clone"}`})
	if _, err := e.eng.RestartTask(e.ctx, e.project, res.TaskID, "try again"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := e.taskState(res.TaskID); got != taskReady {
		t.Fatalf("task = %q, want ready after the restart", got)
	}
	e.amend(res.PlanID, PlanAmendment{Cancel: cancels("solo")})
	if a, s := e.planOutcome(agent); a != 1 || s != 0 {
		t.Errorf("plan outcome = %d/%d, want a failure", s, a)
	}
}

// TestCancellationThenOtherTaskCompletes: the plan closes through another
// task's normal completion, and the earlier unapproved cancellation still
// counts against it.
func TestCancellationThenOtherTaskCompletes(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	res := e.createPlan([]PlanTask{
		{Name: "x", Spec: "x", Class: "answer"},
		{Name: "y", Spec: "y", Class: "answer"},
	})
	e.amend(res.PlanID, PlanAmendment{Cancel: cancels("x")})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan = %q, want active: y is live", got)
	}
	e.complete(e.leaseAny(e.runner1), done())
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planDone {
		t.Fatalf("plan = %q, want done", got)
	}
	if a, s := e.planOutcome(agent); a != 1 || s != 0 {
		t.Errorf("plan outcome = %d/%d, want a failure", s, a)
	}
}

// TestApproveFinishesAnEmptiedPlan: a plan held for approval whose tasks
// were all cancelled finishes at approval, with the plan_done event
// naming the plan and an outcome recorded.
func TestApproveFinishesAnEmptiedPlan(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}, {Name: "b", Spec: "b", Deps: []string{"a"}}})
	e.amend(res.PlanID, PlanAmendment{Cancel: cancels("a", "b"), SkipApproved: true})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		t.Fatalf("plan = %q, want still awaiting", got)
	}
	dec, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != planDone {
		t.Errorf("decision = %+v, want done", dec)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planDone {
		t.Errorf("plan = %q, want done", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_done' AND json_extract(payload, '$.plan') = ?", res.PlanID); got != 1 {
		t.Errorf("plan_done events naming the plan = %d, want 1", got)
	}
	if a, s := e.planOutcome(agent); a != 1 || s != 1 {
		t.Errorf("plan outcome = %d/%d, want a success: both tasks were dropped unstarted", s, a)
	}
	// The wake the completion caused carries the plan by id and title.
	if p := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1"); !strings.Contains(p, fmt.Sprintf("the plan is done (plan %d ", res.PlanID)) {
		t.Errorf("foreman wake = %q, want the finished plan named", p)
	}
}

// TestAmendWithNamesLikeStandIns: an unnamed task and another task
// literally named "task N" coexist in a plan, and amending it works.
func TestAmendWithNamesLikeStandIns(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{{Spec: "unnamed", Class: "answer"}})
	id := res.Tasks[0].TaskID
	e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: fmt.Sprintf("task %d", id), Spec: "lookalike", Class: "answer"},
	}})
	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "after", Spec: "after", Class: "answer", Deps: []string{fmt.Sprint(id)}},
	}})
	if len(am.Added) != 1 {
		t.Fatalf("amendment = %+v", am)
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Retarget: []PlanRetarget{{Task: "after", Deps: []string{"after"}}},
	}); err == nil {
		t.Error("a self-dependency succeeded")
	}
}

// TestFailedDependencyNamedInDoneReport: tasks left waiting behind a
// failed dependency are the plan's open end: the plan finishes, its
// done event names them, and the plan outcome is a failure on the
// foreman's agent. (The foreman cannot cancel the failed task out from
// under a waiting dependent: §6.2's cancel rule refuses unless the same
// amendment covers the dependent, so the open end is what a failed
// dependency leaves.)
func TestFailedDependencyNamedInDoneReport(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	res := e.twoStep()
	g := e.leaseAny(e.runner1)
	e.exec("UPDATE tasks SET effective_tier = 'heavy', effective_effort = 'high' WHERE plan_id = ?", res.PlanID)
	e.complete(g, Completion{Result: `{"status":"failed","summary":"no clone"}`})
	// The task failed for good: the row sits at failed, and ship waits
	// behind it forever.
	e.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", res.Tasks[0].TaskID)
	// Cancelling the failed task now would strand ship's edge, so the
	// amendment is refused; the plan closes through the waiting rule.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("build")}); err == nil {
		t.Fatal("cancelling a failed task with a waiting dependent succeeded")
	}
	e.amend(res.PlanID, PlanAmendment{Retier: []PlanRetier{{Task: "ship", Tier: "light"}}})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planDone {
		t.Errorf("plan state = %q, want done", got)
	}
	payload := e.str("SELECT payload FROM events WHERE kind = 'plan_done'")
	if !strings.Contains(payload, "never ran") || !strings.Contains(payload, "ship") || !strings.Contains(payload, "failed") {
		t.Errorf("plan_done payload = %s, want it to name ship as never run behind a failed task", payload)
	}
	var inbox ForemanInbox
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		inbox, err = pendingInboxTx(tx, e.project)
		return err
	}); err != nil {
		t.Fatalf("pending inbox: %v", err)
	}
	var line string
	for _, ev := range inbox.Events {
		if strings.HasPrefix(ev, "plan_done") {
			line = ev
		}
	}
	if !strings.Contains(line, "the plan is done") || !strings.Contains(line, "never ran: task") {
		t.Errorf("done report = %q, want it to name what never ran", line)
	}
	if a, s := e.planOutcome(agent); a != 1 || s != 0 {
		t.Errorf("plan outcome = %d/%d, want one failed attempt", s, a)
	}
	// A done plan is no longer amended.
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("ship")}); err == nil {
		t.Error("amending a done plan succeeded")
	}
}

// TestPlanOutcomeLandsOnForemanAgent: a plan whose tasks all end done
// counts a success on the foreman's own agent — the harness and model the
// project names — and no other; a rejected plan counts a failure; a
// failed task counts a failure. The stats list the plan class rows.
func TestPlanOutcomeLandsOnForemanAgent(t *testing.T) {
	e := newEnv(t)
	foreman := e.addAgent(e.runner1, "claude", "sonnet", "work")
	other := e.addAgent(e.runner2, "kimi", "k2", "home")

	res := e.twoStep()
	for i := 0; i < 2; i++ {
		g := e.leaseAny(e.runner1)
		if g == nil {
			t.Fatalf("no job to lease at step %d", i)
		}
		e.complete(g, done())
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planDone {
		t.Fatalf("plan state = %q, want done", got)
	}
	if a, s := e.planOutcome(foreman); a != 1 || s != 1 {
		t.Errorf("foreman plan outcome = %d/%d, want 1/1", s, a)
	}
	if a, _ := e.planOutcome(other); a != 0 {
		t.Errorf("another agent counted %d plan attempts", a)
	}

	// A task that failed out: the plan closes as a failure.
	res2 := e.twoStep()
	e.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", res2.Tasks[0].TaskID)
	e.amend(res2.PlanID, PlanAmendment{Cancel: cancels("ship")})
	if a, s := e.planOutcome(foreman); a != 2 || s != 1 {
		t.Errorf("foreman plan outcome = %d/%d, want 1/2 after a failed task", s, a)
	}

	// A rejected plan is a failure too.
	e.setSettings(`{"gate_plan": "ask"}`)
	held := e.createPlan(nTasks(1))
	if _, err := e.eng.RejectPlan(e.ctx, 0, held.PlanID); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if a, s := e.planOutcome(foreman); a != 3 || s != 1 {
		t.Errorf("foreman plan outcome = %d/%d, want 1/3 after a rejected plan", s, a)
	}

	stats, err := e.eng.Stats(e.ctx, e.project)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	var found bool
	for _, r := range stats[0].Rows {
		if r.Class == "plan" && r.AgentID == foreman {
			found = true
			if r.Attempts != 3 || r.Successes != 1 || r.Harness != "claude" {
				t.Errorf("plan row = %+v, want claude 1/3", r)
			}
		}
		if r.Class == "plan" && r.AgentID != foreman {
			t.Errorf("plan row for agent %d, want only the foreman's", r.AgentID)
		}
	}
	if !found {
		t.Errorf("stats = %+v, want a plan class row for the foreman", stats[0].Rows)
	}
}

func TestAmendValidatesTaskTierEffort(t *testing.T) {
	e := newEnv(t)
	res := e.twoStep()
	for _, tc := range []struct {
		task  PlanTask
		words string
	}{
		{PlanTask{Name: "invalid", Spec: "x", Tier: "big"}, "light, standard, heavy"},
		{PlanTask{Name: "invalid", Spec: "x", Effort: "ultra"}, "low, medium, high, max"},
	} {
		before := e.int("SELECT COUNT(*) FROM tasks")
		version := e.int("SELECT version FROM plans WHERE id = ?", res.PlanID)
		_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{{Spec: "valid"}, tc.task}, Cancel: cancels("build")})
		if err == nil || !strings.Contains(err.Error(), "invalid") || !strings.Contains(err.Error(), tc.words) {
			t.Fatalf("refusal = %v", err)
		}
		if e.int("SELECT COUNT(*) FROM tasks") != before || e.int("SELECT version FROM plans WHERE id = ?", res.PlanID) != version || e.taskState(res.Tasks[0].TaskID) == taskCancelled {
			t.Fatal("invalid amendment partially applied")
		}
	}
}

func TestAmendRetier(t *testing.T) {
	e := newEnv(t)
	res := e.twoStep()
	build, ship := res.Tasks[0].TaskID, res.Tasks[1].TaskID
	e.exec("UPDATE tasks SET state = 'needs_foreman', tier = 'standard', effective_tier = 'heavy', effort = 'max' WHERE id = ?", build)
	am := e.amend(res.PlanID, PlanAmendment{Retier: []PlanRetier{{Task: "build", Tier: "light", Effort: "low"}}})
	if len(am.Retiered) != 1 || am.Retiered[0] != build {
		t.Fatalf("retiered = %v", am.Retiered)
	}
	for col, want := range map[string]string{"tier": "light", "effective_tier": "light", "effort": "low", "effective_effort": "low", "state": taskNeedsForeman} {
		if got := e.str("SELECT "+col+" FROM tasks WHERE id = ?", build); got != want {
			t.Errorf("%s = %q, want %q", col, got, want)
		}
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ?", build); n != 1 {
		t.Errorf("retier restarted the task: %d jobs", n)
	}
	if p, ok := e.eventPayloadOf(evPlanAmended); !ok || len(p.Retiered) != 1 || p.Retiered[0] != build {
		t.Errorf("event = %+v", p)
	}
	// By id, effort alone preserves the foreman's and effective tiers.
	e.exec("UPDATE tasks SET effective_tier = 'heavy' WHERE id = ?", build)
	e.amend(res.PlanID, PlanAmendment{Retier: []PlanRetier{{Task: fmt.Sprint(build), Effort: "medium"}, {Task: "ship", Tier: "heavy"}}})
	if got := e.str("SELECT tier || '|' || effective_tier || '|' || effort || '|' || effective_effort FROM tasks WHERE id = ?", build); got != "light|heavy|medium|medium" {
		t.Errorf("effort-only = %s", got)
	}
	if e.taskState(ship) != taskPending || e.str("SELECT tier FROM tasks WHERE id = ?", ship) != "heavy" {
		t.Error("pending task not retiered in place")
	}
	// Tier alone preserves effort and resets an escalated effective effort
	// to it. A ready task can be changed as well.
	e.exec("UPDATE tasks SET state = 'ready', effective_effort = 'high' WHERE id = ?", build)
	e.amend(res.PlanID, PlanAmendment{Retier: []PlanRetier{{Task: "build", Tier: "standard"}}})
	if got := e.str("SELECT tier || '|' || effective_tier || '|' || effort || '|' || effective_effort FROM tasks WHERE id = ?", build); got != "standard|standard|medium|medium" {
		t.Errorf("tier-only = %s", got)
	}

	for _, state := range []string{taskRunning, taskChecking, taskReviewing, taskDone, taskCancelled, taskNeedsUser, taskFailed} {
		t.Run(state, func(t *testing.T) {
			e.exec("UPDATE tasks SET state = ? WHERE id = ?", state, build)
			_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
				Retier: []PlanRetier{{Task: "ship", Tier: "light"}, {Task: "build", Tier: "light"}},
				Add:    []PlanTask{{Name: "extra", Spec: "must not land"}},
			})
			if err == nil || !strings.Contains(err.Error(), "build") || !strings.Contains(err.Error(), state) {
				t.Fatalf("refusal = %v", err)
			}
			if e.str("SELECT tier FROM tasks WHERE id = ?", ship) != "heavy" || e.int("SELECT COUNT(*) FROM tasks WHERE name = 'extra'") != 0 {
				t.Error("refused amendment partially applied")
			}
		})
	}
	e.exec("UPDATE tasks SET state = 'ready' WHERE id = ?", build)
	for _, rt := range []PlanRetier{{Task: "build", Tier: "huge"}, {Task: "build", Effort: "ultra"}, {Task: "absent", Tier: "light"}} {
		if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Retier: []PlanRetier{rt}}); err == nil {
			t.Errorf("bad retier accepted: %+v", rt)
		}
	}
}

// TestDoneReportCarriesPlanActuals: a closing plan's done report names
// the plan's actuals beside the task names — tokens, dollars, wall time,
// restarts and rounds — matching the job records.
func TestDoneReportCarriesPlanActuals(t *testing.T) {
	e := newEnv(t)
	e.addAgent(e.runner1, "claude", "sonnet", "work")
	res := e.createPlan([]PlanTask{{Name: "solo", Spec: "do it", Class: "answer"}})
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("no work job")
	}
	in, out := int64(123), int64(45)
	cost, wall := 2.5, 90.0
	c := done()
	c.Usage = &adapter.Usage{InputTokens: &in, OutputTokens: &out, CostUSD: &cost}
	c.WallSeconds = &wall
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planDone {
		t.Fatalf("plan = %q, want done", got)
	}
	p, ok := e.eventPayloadOf(evPlanDone)
	if !ok {
		t.Fatal("no plan_done event")
	}
	want := "spent: 168 tokens and $2.5, 1m30s wall, 0 restarts, 0 rounds"
	if !strings.Contains(p.Reason, want) {
		t.Errorf("plan_done report = %q, want %q", p.Reason, want)
	}
}

// TestDoneReportUnknownUsageStaysUnknown: a counter no job's harness
// reported stays out of the done report — never zero — while the rounds
// the engine records itself always show.
func TestDoneReportUnknownUsageStaysUnknown(t *testing.T) {
	e := newEnv(t)
	e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.createPlan([]PlanTask{{Name: "solo", Spec: "do it", Class: "answer"}})
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("no work job")
	}
	in := int64(168)
	c := done()
	c.Usage = &adapter.Usage{InputTokens: &in}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatal(ans)
	}
	p, ok := e.eventPayloadOf(evPlanDone)
	if !ok {
		t.Fatal("no plan_done event")
	}
	if !strings.Contains(p.Reason, "spent: 168 tokens, 0 restarts, 0 rounds") {
		t.Errorf("plan_done report = %q, want the tokens and the known rounds", p.Reason)
	}
	if strings.Contains(p.Reason, "$0") || strings.Contains(p.Reason, "0s wall") {
		t.Errorf("plan_done report = %q, want unknown dollars and wall time left out, never zero", p.Reason)
	}
}

// TestAmendLegacyActivePlanBaselinesBeforeGrowth (§6.3): the first
// plan_amend of an active plan that has no approved-shape baseline — of
// any kind, a note-only one too — stores the shape the plan had before
// the amendment, and no later amendment rewrites it. With the plan review
// on, the verdict on that amendment does not either. The three estimate
// highs are left out when no cohort stands behind the plan's classes, and
// stored when a cohort of five stands behind each of them.
func TestAmendLegacyActivePlanBaselinesBeforeGrowth(t *testing.T) {
	const want = `{"tasks":2,"verification_runs":1}`
	// With a ladder cohort of five behind the implement and the review
	// class at the standard tier, each task's p85 is 500 tokens, 1.25
	// dollars and 300 wall seconds.
	const known = `{"tasks":2,"verification_runs":1,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600}`
	withHistory := func(e *env) {
		e.t.Helper()
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classReview, "standard", 5, theLadder)
	}
	legacy := func(e *env) int64 {
		e.t.Helper()
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: classReview}})
		e.exec(`INSERT INTO tasks (plan_id, name, title, spec, class, state, base_ref, created_at, updated_at)
			VALUES (?, 'b', 'b', 'b', 'implement', 'pending', 'main', ?, ?)`, res.PlanID, seedTS, seedTS)
		e.exec("UPDATE plans SET approved_shape_json = NULL WHERE id = ?", res.PlanID)
		return res.PlanID
	}
	add := PlanAmendment{Add: []PlanTask{{Name: "c", Spec: "c", Class: classReview}}}

	t.Run("an added task", func(t *testing.T) {
		e := newEnv(t)
		plan := legacy(e)
		e.amend(plan, add)
		e.wantBaseline(plan, "after the first amendment", want)
		if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ?", plan); got != 3 {
			t.Errorf("tasks = %d, want the added one too", got)
		}
		e.amend(plan, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "d"}}})
		e.wantBaseline(plan, "after a second amendment", want)
	})

	t.Run("an added task, the estimates known", func(t *testing.T) {
		e := newEnv(t)
		withHistory(e)
		plan := legacy(e)
		e.amend(plan, add)
		e.wantBaseline(plan, "after the first amendment", known)
		e.amend(plan, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "d"}}})
		e.wantBaseline(plan, "after a second amendment", known)
	})

	t.Run("a note only", func(t *testing.T) {
		e := newEnv(t)
		plan := legacy(e)
		note := PlanAmendment{Note: []PlanNote{{Task: "b", Note: "look twice"}}}
		e.amend(plan, note)
		e.wantBaseline(plan, "after the note", want)
		e.amend(plan, add)
		e.amend(plan, note)
		e.wantBaseline(plan, "after a later addition and note", want)
	})

	t.Run("a note only, the estimates known", func(t *testing.T) {
		e := newEnv(t)
		withHistory(e)
		plan := legacy(e)
		e.amend(plan, PlanAmendment{Note: []PlanNote{{Task: "b", Note: "look twice"}}})
		e.wantBaseline(plan, "after the note", known)
	})

	t.Run("a refused amendment stores nothing", func(t *testing.T) {
		e := newEnv(t)
		plan := legacy(e)
		if _, err := e.eng.AmendPlan(e.ctx, e.project, plan, PlanAmendment{Cancel: cancels("ghost")}); err == nil {
			t.Fatal("an amendment naming an unknown task was accepted")
		}
		e.wantBaseline(plan, "after a refused amendment", "")
	})

	t.Run("under the plan review", func(t *testing.T) {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		plan := legacy(e)
		// Only the amendment's review is left to lease.
		e.exec("UPDATE jobs SET status = 'cancelled' WHERE kind = 'work'")
		if am := e.amend(plan, add); am.State != planReviewing {
			t.Fatalf("amended plan = %s, want %s", am.State, planReviewing)
		}
		e.wantBaseline(plan, "under review", want)
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		if got := e.str("SELECT state FROM plans WHERE id = ?", plan); got != "active" {
			t.Fatalf("plan state = %q, want active", got)
		}
		e.wantBaseline(plan, "after the verdict", want)
	})
}

// namedAnswers is one answer-class task per name, its spec its name.
func namedAnswers(names ...string) []PlanTask {
	out := make([]PlanTask, len(names))
	for i, n := range names {
		out[i] = PlanTask{Name: n, Spec: n, Class: classAnswer}
	}
	return out
}

// growthPlan is an active plan of n answer tasks, t1 to tn and all ready,
// under amendment_growth_max_pct pct: its baseline is n tasks and no
// verification run, which it also returns.
func growthPlan(e *env, pct, n int) (CreatePlanResult, string) {
	e.t.Helper()
	e.setSettings(fmt.Sprintf(`{"amendment_growth_max_pct": %d}`, pct))
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("t%d", i+1)
	}
	res := e.createPlan(namedAnswers(names...))
	baseline := fmt.Sprintf(`{"tasks":%d,"verification_runs":0}`, n)
	e.wantBaseline(res.PlanID, "at creation", baseline)
	return res, baseline
}

// heldKindsOf reads what the latest settling event of a task persisted:
// the hold kinds, and whether a plan rule holds it.
func (e *env) heldKindsOf(task int64) ([]string, bool) {
	e.t.Helper()
	var kinds []string
	var held bool
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		kinds, held, err = ruleHeldKindsTx(tx, task)
		return err
	}); err != nil {
		e.t.Fatalf("read the hold kinds of task %d: %v", task, err)
	}
	return kinds, held
}

// TestGrowthLimitFloorsInIntegers (§6.3): the limit is base + (base*pct)/100
// in integer arithmetic — base 1 at 50 gives 1, base 4 at 50 gives 6 and
// base 0 gives 0.
func TestGrowthLimitFloorsInIntegers(t *testing.T) {
	for _, c := range []struct {
		base int64
		pct  int
		want int64
	}{
		{0, 50, 0}, {1, 50, 1}, {4, 50, 6}, {5, 50, 7}, {2, 50, 3}, {5, 19, 5}, {5, 20, 6},
		{100, 33, 133}, {101, 33, 134}, {841, 19, 1000}, {1000, 50, 1500}, {1_000_000_000, 100, 2_000_000_000},
	} {
		if got := growthLimit(c.base, c.pct); got != c.want {
			t.Errorf("growthLimit(%d, %d) = %d, want %d", c.base, c.pct, got, c.want)
		}
	}
}

// TestGrowthHoldReasonBoundAndPrefixes (§6.3): a growth reason opens with
// growthHoldPrefix, exactly the setting's key and one space, which is
// neither maxTasksHoldReason's opening nor budgetHoldPrefix; it spells each
// exceeded dimension `word current/limit` in the rule's order, joined by
// one space; and its longest form over signed 64-bit values, all three
// dimensions exceeded, is exactly 160 bytes, never truncated while built.
func TestGrowthHoldReasonBoundAndPrefixes(t *testing.T) {
	if growthHoldPrefix != "amendment_growth_max_pct " {
		t.Fatalf("growthHoldPrefix = %q, want the setting's key and one trailing space", growthHoldPrefix)
	}
	// The design's example: every dimension over the limit its base gives
	// it at 19 percent — 5, 3 and 841 + (841*19)/100 = 1000.
	ask, reason, ok := growthHoldEval(
		&approvedShape{Tasks: 5, VerificationRuns: 3, EstTokensHigh: int64Ptr(841)},
		PlanShape{Tasks: 6, VerificationRuns: 4, EstTokensHigh: int64Ptr(1200)}, 1, 19)
	const example = "amendment_growth_max_pct task 6/5 run 4/3 tokens 1200/1000"
	if !ok || ask != (holdAsk{kind: holdAmendGrowth}) || reason != example {
		t.Fatalf("growthHoldEval = %+v %q %v, want the growth kind and %q", ask, reason, ok, example)
	}

	// The three openings are apart: a growth reason starts with neither
	// existing one, and neither existing reason starts with the growth's.
	count := maxTasksHoldReason(6, 5)
	budget := budgetHoldReason(&planBudget{usd: 5}, 0, 5.5)
	// The longest form: the widest signed 64-bit values, all three
	// dimensions exceeded, are exactly 160 bytes — the needs-you line's
	// whole render bound — and nothing is cut while building.
	widest := func(word string) growthDim { return growthDim{word, math.MaxInt64, math.MaxInt64 - 1} }
	longest := growthHoldReason(widest("task"), widest("run"), widest("tokens"))
	if want := "amendment_growth_max_pct task 9223372036854775807/9223372036854775806" +
		" run 9223372036854775807/9223372036854775806 tokens 9223372036854775807/9223372036854775806"; longest != want {
		t.Errorf("longest reason = %q, want %q", longest, want)
	}
	if len(longest) != 160 {
		t.Errorf("longest reason = %d bytes, want exactly 160, the needs-you line's render bound (%d)", len(longest), needsYouReasonLimit)
	}
	countOpening := regexp.MustCompile(`^\d+ tasks, over the limit of \d+`)
	for name, r := range map[string]string{"the example": reason, "the longest form": longest} {
		if !strings.HasPrefix(r, growthHoldPrefix) || strings.HasPrefix(r, budgetHoldPrefix) || countOpening.MatchString(r) {
			t.Errorf("%s = %q: want the growth opening alone, neither the count's nor the budget's", name, r)
		}
	}
	if strings.HasPrefix(count, growthHoldPrefix) || strings.HasPrefix(budget, growthHoldPrefix) {
		t.Error("an existing reason starts with the growth prefix")
	}
	// The rule truncates nothing either: a token baseline of 9e18 at one
	// percent allows 9.09e18, and 9.1e18 is over it.
	const base, over, limit = 9_000_000_000_000_000_000, 9_100_000_000_000_000_000, 9_090_000_000_000_000_000
	if ask, reason, ok = growthHoldEval(&approvedShape{EstTokensHigh: int64Ptr(base)},
		PlanShape{EstTokensHigh: int64Ptr(over)}, 1, 1); !ok || ask != (holdAsk{kind: holdAmendGrowth}) {
		t.Fatalf("growthHoldEval over the widest tokens = %+v %q %v, want the growth kind", ask, reason, ok)
	}
	if want := fmt.Sprintf("amendment_growth_max_pct tokens %d/%d", over, limit); reason != want {
		t.Errorf("reason over the widest tokens = %q, want %q", reason, want)
	}
}

// TestGrowthHoldEvalDimensions (§6.3 "The growth rule"): each dimension
// is compared with the limit its own baseline value allows and names
// itself only when over it, in the order tasks, verification_runs and
// est_tokens_high; the tokens are a dimension only for an amendment that
// adds a task and over two known estimates; and without a baseline or with
// the setting off nothing is held.
func TestGrowthHoldEvalDimensions(t *testing.T) {
	known := approvedShape{Tasks: 5, VerificationRuns: 3, EstTokensHigh: int64Ptr(1000)}
	unknown := approvedShape{Tasks: 5, VerificationRuns: 3}
	within := PlanShape{Tasks: 7, VerificationRuns: 4, EstTokensHigh: int64Ptr(1500)}
	for _, c := range []struct {
		name    string
		base    *approvedShape
		current PlanShape
		added   int
		pct     int
		want    string // the reason; "" when nothing is held
	}{
		{"within every limit", &known, within, 1, 50, ""},
		{"at the limit is within it", &known, within, 1, 50, ""},
		{"the tasks alone", &known, PlanShape{Tasks: 8, VerificationRuns: 4, EstTokensHigh: int64Ptr(1500)}, 1, 50,
			"amendment_growth_max_pct task 8/7"},
		{"the runs alone", &known, PlanShape{Tasks: 7, VerificationRuns: 5, EstTokensHigh: int64Ptr(1500)}, 1, 50,
			"amendment_growth_max_pct run 5/4"},
		{"the tokens alone", &known, PlanShape{Tasks: 7, VerificationRuns: 4, EstTokensHigh: int64Ptr(1501)}, 1, 50,
			"amendment_growth_max_pct tokens 1501/1500"},
		{"every dimension, in order", &known, PlanShape{Tasks: 8, VerificationRuns: 5, EstTokensHigh: int64Ptr(1501)}, 1, 50,
			"amendment_growth_max_pct task 8/7 run 5/4 tokens 1501/1500"},
		{"no addition leaves the tokens unevaluated", &known, PlanShape{Tasks: 7, VerificationRuns: 4, EstTokensHigh: int64Ptr(9999)}, 0, 50, ""},
		{"an unknown baseline estimate is never zero", &unknown, PlanShape{Tasks: 7, VerificationRuns: 4, EstTokensHigh: int64Ptr(9999)}, 1, 50, ""},
		{"an unknown current estimate is never zero", &known, PlanShape{Tasks: 7, VerificationRuns: 4}, 1, 50, ""},
		{"a smaller allowance tightens every limit", &known, within, 1, 19, "amendment_growth_max_pct task 7/5 run 4/3 tokens 1500/1190"},
		{"the setting off", &known, PlanShape{Tasks: 99}, 1, 0, ""},
		{"a negative setting", &known, PlanShape{Tasks: 99}, 1, -5, ""},
		{"no baseline", nil, PlanShape{Tasks: 99}, 1, 50, ""},
	} {
		ask, reason, ok := growthHoldEval(c.base, c.current, c.added, c.pct)
		if c.want == "" {
			if ok || ask != (holdAsk{}) || reason != "" {
				t.Errorf("%s: growthHoldEval = %+v %q %v, want nothing held", c.name, ask, reason, ok)
			}
			continue
		}
		if !ok || ask != (holdAsk{kind: holdAmendGrowth}) || reason != c.want {
			t.Errorf("%s: growthHoldEval = %+v %q %v, want the growth kind and %q", c.name, ask, reason, ok, c.want)
		}
	}
}

// TestAmendGrowthHoldHoldsAddedTasks (§6.3): on the unreviewed path an
// amendment that grows an active plan past its baseline's allowance holds
// the tasks it adds, alone — parked at needs_foreman with the reason naming
// the dimension, the plan active and its other tasks running — and its
// event records the growth kind; the baseline stands until the owner's
// approve, which releases the hold and re-baselines the plan.
func TestAmendGrowthHoldHoldsAddedTasks(t *testing.T) {
	e := newEnv(t)
	res, baseline := growthPlan(e, 50, 5) // the allowance is 5 + 2: limit 7
	plan := res.PlanID
	running := append([]CreatedTask{}, res.Tasks...)

	// Within the allowance the additions start like any other.
	am := e.amend(plan, PlanAmendment{Add: namedAnswers("t6", "t7")})
	if am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("amendment within the allowance = %+v, want active with nothing held", am)
	}
	running = append(running, am.Added...)

	// The eighth task is over it: held alone.
	am = e.amend(plan, PlanAmendment{Add: namedAnswers("t8")})
	if am.State != "active" || len(am.Held) != 1 {
		t.Fatalf("amendment over the allowance = %+v, want active with the added task held alone", am)
	}
	held := am.Held[0]
	if held.Name != "t8" || held.Reason != "amendment_growth_max_pct task 8/7" {
		t.Errorf("held = %+v, want t8 with the growth reason naming the task dimension", held)
	}
	if got := e.taskState(held.TaskID); got != taskNeedsForeman || e.queuedWork(held.TaskID) != 0 {
		t.Errorf("t8 = %s with %d queued jobs, want needs_foreman with none", got, e.queuedWork(held.TaskID))
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", plan); got != "active" {
		t.Errorf("plan = %s, want active", got)
	}
	// The plan's other tasks run on: each ready with its work job.
	for _, c := range running {
		if got := e.taskState(c.TaskID); got != taskReady || e.queuedWork(c.TaskID) != 1 {
			t.Errorf("task %s = %s with %d queued jobs, want ready with its work job", c.Name, got, e.queuedWork(c.TaskID))
		}
	}
	// The hold is the growth kind alone, no foreman tool passes it, and
	// nothing rewrote the baseline.
	if kinds, ok := e.heldKindsOf(held.TaskID); !ok || !slices.Equal(kinds, []string{holdAmendGrowth}) {
		t.Errorf("hold kinds = %v (held %v), want [%s]", kinds, ok, holdAmendGrowth)
	}
	if _, err := e.eng.RestartTask(e.ctx, e.project, held.TaskID, "the user agreed"); !errors.Is(err, ErrTaskRuleHeld) {
		t.Errorf("restart of the growth-held task: err = %v, want ErrTaskRuleHeld", err)
	}
	e.wantBaseline(plan, "while the growth hold stands", baseline)

	// The owner's approve releases it into the ready wave and resets the
	// baseline; the same shape holds nothing more.
	dec, err := e.eng.ApprovePlan(e.ctx, e.project, plan)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != "active" || len(dec.Tasks) != 1 || dec.Tasks[0].TaskID != held.TaskID || dec.Tasks[0].JobID == 0 {
		t.Errorf("decision = %+v, want t8 queued and the plan active", dec)
	}
	if got := e.taskState(held.TaskID); got != taskReady {
		t.Errorf("released task = %s, want ready", got)
	}
	if _, ok := e.heldKindsOf(held.TaskID); ok {
		t.Error("a released task still reads as held")
	}
	e.wantBaseline(plan, "after the release", `{"tasks":8,"verification_runs":0}`)
	if am = e.amend(plan, PlanAmendment{Add: namedAnswers("t9")}); am.State != "active" || len(am.Held) != 0 {
		t.Errorf("amendment under the new baseline = %+v, want nothing held", am)
	}
}

// TestAmendGrowthHoldNamesEachDimension (§6.3): verification_runs and
// est_tokens_high are dimensions beside the task count, each over the
// limit its own baseline value allows, and a reason names the ones over.
func TestAmendGrowthHoldNamesEachDimension(t *testing.T) {
	t.Run("the verification runs", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		res := e.createPlan(nTasks(2))
		e.wantBaseline(res.PlanID, "at creation", `{"tasks":2,"verification_runs":0}`)
		// The third task is within the task allowance, limit 3; planned
		// as a verification run, it is over the limit of none.
		am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "check", Spec: "check it", Class: classReview}}})
		if am.State != "active" || len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct run 1/0" {
			t.Fatalf("amendment = %+v, want the review task held for the run dimension alone", am)
		}
	})
	t.Run("the tokens", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classAnswer, "standard", 5, theLadder) // a p85 of 500 tokens a task
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		res := e.createPlan(namedAnswers("a", "b"))
		e.wantBaseline(res.PlanID, "at creation", `{"tasks":2,"verification_runs":0,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600}`)
		// History raises the estimate: five later answer tasks at 2000
		// tokens make the cohort's p85 2000.
		f.cohort(classAnswer, "standard", 5, func(int) jobUsage { return jobUsage{in: int64Ptr(2000), wall: float64Ptr(60)} })
		// The third task is within the task allowance; the plan's 6000
		// tokens are over the 1500 the baseline's 1000 allows.
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("c")})
		if am.State != "active" || len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct tokens 6000/1500" {
			t.Fatalf("amendment = %+v, want the added task held for the tokens dimension alone", am)
		}
	})
}

// TestAmendGrowthHoldNeedsTheSettingAndABaseline (§6.3): the same growth
// holds nothing with the setting off, unset or a stored 0, or with no
// baseline — a plan that was never active is not judged for growth, and an
// older active plan's first amendment is judged against the baseline it
// stores first, never against zero.
func TestAmendGrowthHoldNeedsTheSettingAndABaseline(t *testing.T) {
	for _, settings := range []string{`{}`, `{"amendment_growth_max_pct": 0}`} {
		e := newEnv(t)
		e.setSettings(settings)
		res := e.createPlan(namedAnswers("t1", "t2"))
		e.wantBaseline(res.PlanID, "at creation", `{"tasks":2,"verification_runs":0}`)
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3", "t4")})
		if am.State != "active" || len(am.Held) != 0 {
			t.Fatalf("amendment with the setting off (%s) = %+v, want nothing held", settings, am)
		}
		// The same plan with the setting on holds its next addition: the
		// baseline of 2 allows 3, and the fifth task is over it.
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		am = e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t5")})
		if am.State != "active" || len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct task 5/3" {
			t.Fatalf("amendment with the setting on = %+v, want t5 held for growth", am)
		}
	}

	// A plan awaiting approval was never active: it has no baseline, its
	// amendment is judged whole as at creation, and nothing is held.
	e := newEnv(t)
	e.setSettings(`{"gate_plan": "ask", "amendment_growth_max_pct": 50}`)
	res := e.createPlan(namedAnswers("t1"))
	e.wantBaseline(res.PlanID, "while awaiting", "")
	am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t2", "t3")})
	if am.State != planAwaitingApproval || len(am.Held) != 0 || e.countEvents(evTaskPlanHeld) != 0 {
		t.Fatalf("amendment of an awaiting plan = %+v with %d holds, want still awaiting with none", am, e.countEvents(evTaskPlanHeld))
	}
	e.wantBaseline(res.PlanID, "after the amendment", "")

	// An older active plan stores its pre-amendment baseline first, then
	// is judged against it: the third task is within the allowance of 3.
	e = newEnv(t)
	e.setSettings(`{"amendment_growth_max_pct": 50}`)
	res = e.createPlan(namedAnswers("t1", "t2"))
	e.exec("UPDATE plans SET approved_shape_json = NULL WHERE id = ?", res.PlanID)
	if am = e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3")}); am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("the first amendment of an older plan = %+v, want nothing held against the stored baseline", am)
	}
	e.wantBaseline(res.PlanID, "after the first amendment", `{"tasks":2,"verification_runs":0}`)
	am = e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t4")})
	if am.State != "active" || len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct task 4/3" {
		t.Fatalf("the next amendment = %+v, want t4 held for growth", am)
	}
}

// TestAmendGrowthHoldNeverHoldsAmendmentsWithoutAdditions (§6.3): with a
// plan over its allowance, an amendment that respecifies, notes, retiers or
// cancels only holds nothing and leaves the baseline unchanged: only an
// added task is holdable, and what an earlier amendment held stands.
func TestAmendGrowthHoldNeverHoldsAmendmentsWithoutAdditions(t *testing.T) {
	e := newEnv(t)
	res, baseline := growthPlan(e, 50, 5) // limit 7
	plan := res.PlanID
	// p and q wait on t1; the eighth task is held, the plan over its
	// allowance.
	first := e.amend(plan, PlanAmendment{Add: []PlanTask{
		{Name: "p", Spec: "p", Class: classAnswer, Deps: []string{"t1"}},
		{Name: "q", Spec: "q", Class: classAnswer, Deps: []string{"t1"}},
	}})
	second := e.amend(plan, PlanAmendment{Add: namedAnswers("r")})
	if len(second.Held) != 1 {
		t.Fatalf("amendment = %+v, want r held for growth", second)
	}
	r := second.Added[0].TaskID
	holds := e.countEvents(evTaskPlanHeld)
	for _, c := range []struct {
		name string
		am   PlanAmendment
	}{
		{"a respec only", PlanAmendment{Respec: []PlanRespec{{Task: "p", Spec: "p, carefully"}}}},
		{"a note only", PlanAmendment{Note: []PlanNote{{Task: "q", Note: "look twice"}}}},
		{"a retier only", PlanAmendment{Retier: []PlanRetier{{Task: "q", Tier: "heavy"}}}},
		{"a cancel only", PlanAmendment{Cancel: cancels("q")}},
	} {
		am := e.amend(plan, c.am)
		if am.State != "active" || len(am.Held) != 0 {
			t.Errorf("%s: amendment = %+v, want active with nothing held", c.name, am)
		}
		if got := e.countEvents(evTaskPlanHeld); got != holds {
			t.Errorf("%s: task_plan_held events = %d, want the %d that stood", c.name, got, holds)
		}
		e.wantBaseline(plan, "after "+c.name, baseline)
	}
	if got := e.taskState(r); got != taskNeedsForeman {
		t.Errorf("r = %s after them, want still held", got)
	}
	if got := e.taskState(first.Added[0].TaskID); got != taskPending {
		t.Errorf("p = %s, want pending after its respec", got)
	}
	if got := e.str("SELECT tier FROM tasks WHERE id = ?", first.Added[1].TaskID); got != "heavy" {
		t.Errorf("q tier = %s, want heavy", got)
	}
}

// TestAmendGrowthHoldTokensNeedAKnownEstimate (§6.3): a baseline stored
// with a null est_tokens_high never exceeds on tokens, however large the
// current estimate grows; estimator drift alone never holds, while an
// addition over a known baseline estimate is held for the tokens alone.
func TestAmendGrowthHoldTokensNeedAKnownEstimate(t *testing.T) {
	big := func(int) jobUsage { return jobUsage{in: int64Ptr(2000), wall: float64Ptr(60)} }

	// No history stood behind the plan at creation.
	e := newEnv(t)
	res, _ := growthPlan(e, 50, 2)
	f := newCohortFixture(e)
	f.cohort(classAnswer, "standard", 5, big)
	// The third task is within the task allowance, and 6000 known tokens
	// are no dimension against a baseline that never knew its estimate.
	if am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3")}); am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("amendment = %+v, want nothing held", am)
	}
	// The fourth is over the task allowance: the reason names the tasks
	// alone, though the plan's 8000 tokens are known.
	am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t4")})
	if len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct task 4/3" {
		t.Fatalf("amendment = %+v, want t4 held for the task dimension alone", am)
	}

	// A known baseline estimate, then history that raises it.
	e = newEnv(t)
	f = newCohortFixture(e)
	f.cohort(classAnswer, "standard", 5, theLadder)
	e.setSettings(`{"amendment_growth_max_pct": 50}`)
	res = e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: classAnswer},
		{Name: "b", Spec: "b", Class: classAnswer, Deps: []string{"a"}},
		{Name: "c", Spec: "c", Class: classAnswer},
		{Name: "d", Spec: "d", Class: classAnswer},
		{Name: "e", Spec: "e", Class: classAnswer},
	})
	const baseline = `{"tasks":5,"verification_runs":0,"est_tokens_high":2500,"est_usd_high":6.25,"est_wall_seconds_high":1500}`
	e.wantBaseline(res.PlanID, "at creation", baseline)
	f.cohort(classAnswer, "standard", 5, big) // the p85 is now 2000 a task: 10000 over the 3750 allowed
	// Drift alone holds nothing: b is respecified and noted, and the plan
	// stays as it was.
	holds := e.countEvents(evTaskPlanHeld)
	for _, am := range []PlanAmendment{
		{Note: []PlanNote{{Task: "b", Note: "look twice"}}},
		{Respec: []PlanRespec{{Task: "b", Spec: "b, carefully"}}},
	} {
		if got := e.amend(res.PlanID, am); got.State != "active" || len(got.Held) != 0 {
			t.Fatalf("amendment %+v = %+v, want nothing held for drift alone", am, got)
		}
	}
	if got := e.countEvents(evTaskPlanHeld); got != holds {
		t.Errorf("task_plan_held events = %d, want the %d that stood", got, holds)
	}
	e.wantBaseline(res.PlanID, "after the drift", baseline)
	// An addition is judged over the drifted estimate: the sixth task is
	// within the task allowance, and the plan's 12000 tokens over theirs.
	am = e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("g")})
	if len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct tokens 12000/3750" {
		t.Fatalf("amendment = %+v, want the added task held for the tokens dimension alone", am)
	}
}

// TestAmendGrowthHoldCancelShrinkingKeptSetNeverTrips (§6.3): an
// amendment whose cancels keep the kept set at or under the allowance
// holds nothing; only growth past the allowance does.
func TestAmendGrowthHoldCancelShrinkingKeptSetNeverTrips(t *testing.T) {
	e := newEnv(t)
	res, _ := growthPlan(e, 50, 5) // limit 7
	plan := res.PlanID
	e.amend(plan, PlanAmendment{Add: namedAnswers("t6", "t7")})
	// Two cancelled, two added: the kept set stays at the allowance.
	am := e.amend(plan, PlanAmendment{Add: namedAnswers("t8", "t9"), Cancel: cancels("t1", "t2")})
	if am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("amendment keeping the kept set = %+v, want nothing held", am)
	}
	// Three cancelled, two added: the kept set shrinks.
	am = e.amend(plan, PlanAmendment{Add: namedAnswers("t10", "t11"), Cancel: cancels("t3", "t4", "t5")})
	if am.State != "active" || len(am.Held) != 0 {
		t.Fatalf("amendment shrinking the kept set = %+v, want nothing held", am)
	}
	for _, c := range am.Added {
		if got := e.taskState(c.TaskID); got != taskReady || c.JobID == 0 {
			t.Errorf("%s = %s with job %d, want ready with its work job", c.Name, got, c.JobID)
		}
	}
	// One cancelled, three added: eight tasks, over the allowance, and
	// every added task is held.
	am = e.amend(plan, PlanAmendment{Add: namedAnswers("t12", "t13", "t14"), Cancel: cancels("t6")})
	if am.State != "active" || len(am.Held) != 3 {
		t.Fatalf("amendment growing the kept set = %+v, want the three added tasks held", am)
	}
	for _, h := range am.Held {
		if h.Reason != "amendment_growth_max_pct task 8/7" {
			t.Errorf("held = %+v, want the growth reason naming the task dimension", h)
		}
	}
}

// TestAmendGrowthProjectionReadsCapsLikeTheRows (§6.3): the kept shape the
// unreviewed path projects before the write is the one planShapeTx reads
// from the rows once the amendment is written, field for field — a kept
// task's caps override as stored, a retier's caps merged over them and its
// new effective tier, an added task's own caps — and the unreviewed and the
// reviewed path leave a plan of capped tasks the same shape, verification
// runs included.
func TestAmendGrowthProjectionReadsCapsLikeTheRows(t *testing.T) {
	am := PlanAmendment{
		Add: []PlanTask{{Name: "c", Spec: "do c", Caps: map[string]int{roundRestart: 2}}},
		// b, which waits on a, is retiered to heavy with a fix cap added
		// and its restart cap lowered over its recorded caps.
		Retier: []PlanRetier{{Task: "b", Tier: "heavy", Caps: map[string]int{roundFix: 3, roundRestart: 0}}},
	}
	capped := func(e *env) CreatePlanResult {
		e.t.Helper()
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		return e.createPlan([]PlanTask{
			{Name: "a", Spec: "do a", Caps: map[string]int{roundFix: 0}},
			{Name: "b", Spec: "do b", Deps: []string{"a"}, Caps: map[string]int{roundReview: 2, roundRestart: 1}},
		})
	}

	// The projection before anything is written: the amend state as
	// amendPlanTx carries it through its pre-write phases into the rules.
	e := newEnv(t)
	res := capped(e)
	now := e.clock.Now()
	var projected PlanShape
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		s := &amendPlanState{e: e.eng, tx: tx, project: e.project, plan: res.PlanID, am: am, now: now, nowStr: fmtTime(now)}
		for _, step := range []func() error{
			s.prepareTx, s.prepareAddedTasksTx,
			s.planCancels, s.planRetargetsTx, s.planRetiers, s.planRespecs, s.planNotes, s.repointDepsTx, s.checkCycle, s.checkCancelledDependents,
		} {
			if err := step(); err != nil {
				return err
			}
		}
		var err error
		projected, err = s.keptShapeTx()
		return err
	}); err != nil {
		t.Fatalf("project the kept shape: %v", err)
	}
	// The same amendment written: the rows' shape is the projection's.
	e.amend(res.PlanID, am)
	stored := e.shapeOf(res.PlanID, planShapeKept)
	if !reflect.DeepEqual(projected, stored) {
		t.Errorf("the projected kept shape = %+v, want the stored rows' %+v", projected, stored)
	}
	// Both read the caps: a's fix cap of none, b's merged cap of 3 under
	// one restart allowance, and c's default cap under three.
	rc := e.eng.cfg.RoundCaps
	if want := 0 + 3*(0+1) + rc.Fix*(2+1); stored.ExpectedFix != want {
		t.Errorf("expected_fix = %d, want %d from the caps", stored.ExpectedFix, want)
	}
	if want := rc.Review*(rc.Restart+1) + 2*(0+1) + rc.Review*(2+1); stored.ExpectedReview != want {
		t.Errorf("expected_review = %d, want %d from the caps", stored.ExpectedReview, want)
	}
	if got := parseTaskCaps(e.str("SELECT caps FROM tasks WHERE id = ?", res.Tasks[1].TaskID)); !reflect.DeepEqual(got, map[string]int{roundFix: 3, roundReview: 2, roundRestart: 0}) {
		t.Errorf("b's stored caps = %v, want the retier's merged over the recorded ones", got)
	}
	if got := e.str("SELECT effective_tier FROM tasks WHERE id = ?", res.Tasks[1].TaskID); got != "heavy" {
		t.Errorf("b's effective tier = %s, want heavy", got)
	}

	// The reviewed path over the same plan: the verdict's release holds
	// nothing within the allowance and leaves the rows the same shape,
	// verification runs included.
	e2 := newPlanReviewEnv(t)
	e2.offerForeman(e2.runner1)
	e2.offerReviewer()
	res2 := capped(e2)
	e2.amend(res2.PlanID, am)
	e2.reviewVerdict(e2.lease(e2.runner2, nil, nil), verdictApprove, theFindings)
	reviewed := e2.shapeOf(res2.PlanID, planShapeKept)
	if !reflect.DeepEqual(reviewed, stored) || reviewed.VerificationRuns != stored.VerificationRuns {
		t.Errorf("the reviewed path's kept shape = %+v, want the unreviewed path's %+v", reviewed, stored)
	}
	if got := e2.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskPlanHeld); got != 0 {
		t.Errorf("task_plan_held events = %d, want none within the allowance", got)
	}
}
