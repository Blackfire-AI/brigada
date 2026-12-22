package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// nTasks is n implement tasks with distinct specs, no dependencies.
func nTasks(n int) []PlanTask {
	tasks := make([]PlanTask, n)
	for i := range tasks {
		tasks[i] = PlanTask{Spec: fmt.Sprintf("do thing %d", i+1)}
	}
	return tasks
}

func (e *env) setSettings(json string) {
	e.t.Helper()
	e.exec("UPDATE projects SET settings = ? WHERE id = ?", json, e.project)
}

func (e *env) createPlan(tasks []PlanTask) CreatePlanResult {
	e.t.Helper()
	res, err := e.eng.CreatePlan(e.ctx, e.project, "a plan to judge", tasks)
	if err != nil {
		e.t.Fatalf("create plan: %v", err)
	}
	return res
}

func (e *env) assertRuns(res CreatePlanResult, jobs int) {
	e.t.Helper()
	if res.State != "active" || len(res.Reasons) != 0 {
		e.t.Errorf("plan = %s %v, want active, no reasons", res.State, res.Reasons)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != int64(jobs) {
		e.t.Errorf("work jobs = %d, want %d", got, jobs)
	}
}

func (e *env) assertAwaits(res CreatePlanResult, want string) {
	e.t.Helper()
	if res.State != planAwaitingApproval {
		e.t.Fatalf("plan state = %q, want %s", res.State, planAwaitingApproval)
	}
	if !strings.Contains(strings.Join(res.Reasons, "; "), want) {
		e.t.Errorf("reasons = %v, want one naming %q", res.Reasons, want)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		e.t.Errorf("stored plan state = %q", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		e.t.Errorf("work jobs = %d, want none queued", got)
	}
	if res.JobID != 0 || res.TaskID != 0 {
		e.t.Errorf("answer names task %d job %d, want none", res.TaskID, res.JobID)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ? AND state <> 'pending'", res.PlanID); got != 0 {
		e.t.Errorf("%d tasks left pending, want all held", got)
	}
}

// The count rule is off unless the project sets a count: with 5 set,
// five tasks run and six await; with nothing set, six run.
func TestApprovalFiveTasksRunSixAwait(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 5}`)
	e.assertRuns(e.createPlan(nTasks(5)), 5)

	e = newEnv(t)
	e.setSettings(`{"approval_max_tasks": 5}`)
	res := e.createPlan(nTasks(6))
	e.assertAwaits(res, "6 tasks, over the limit of 5")
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = 'plan_awaiting_approval'"); got != 1 {
		t.Errorf("plan_awaiting_approval events = %d, want 1", got)
	}

	e = newEnv(t)
	e.assertRuns(e.createPlan(nTasks(6)), 6)
}

func TestApprovalClasses(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{"implement", "review", "answer", ""} {
		e = newEnv(t)
		e.assertRuns(e.createPlan([]PlanTask{{Spec: "x", Class: c}}), 1)
	}
	// A class left out of approval_classes holds the plan.
	e = newEnv(t)
	e.setSettings(`{"approval_classes": "implement"}`)
	e.assertAwaits(e.createPlan([]PlanTask{{Spec: "x"}, {Spec: "y", Class: "answer"}}), "class answer")

	// The set is the project's to change.
	e = newEnv(t)
	e.setSettings(`{"approval_classes": "implement, answer"}`)
	e.assertRuns(e.createPlan([]PlanTask{{Spec: "x", Class: "answer"}}), 1)
}

func TestApprovalProtectedPaths(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_protected_paths": ["internal/store/migrations/*", ".github/**", "go.mod"], "default_check": "go test ./internal/engine"}`)
	e.assertRuns(e.createPlan([]PlanTask{{Spec: "touch internal/engine/plans.go", Check: "go test ./internal/engine"}}), 1)

	for name, task := range map[string]PlanTask{
		"glob in spec":      {Spec: "add internal/store/migrations/0021_x.sql with a column"},
		"glob in check":     {Spec: "harmless", Check: "test -f ./internal/store/migrations/0001_init.sql"},
		"dir glob":          {Spec: "edit `.github/workflows/ci.yml`."},
		"containment":       {Spec: "bump a dependency in go.mod"},
		"quoted, trailing.": {Spec: `edit "go.mod".`},
	} {
		e = newEnv(t)
		e.setSettings(`{"approval_protected_paths": ["internal/store/migrations/*", ".github/**", "go.mod"]}`)
		res := e.createPlan([]PlanTask{task})
		if res.State != planAwaitingApproval || len(res.Reasons) == 0 || !strings.Contains(res.Reasons[0], "protected paths") {
			t.Errorf("%s: plan = %s %v, want held for a protected path", name, res.State, res.Reasons)
		}
	}
	// A glob does not reach a deeper path than it names.
	e = newEnv(t)
	e.setSettings(`{"approval_protected_paths": ["internal/store/migrations/*"]}`)
	e.assertRuns(e.createPlan([]PlanTask{{Spec: "see internal/store/migrations/deep/x.sql"}}), 1)
}

// TestApprovalCheckRule (§6.3): a task whose check is not the project's
// default_check holds the plan, naming the rule; an omitted check, or one
// equal to the default, holds nothing.
func TestApprovalCheckRule(t *testing.T) {
	e := newEnv(t)
	e.assertRuns(e.createPlan([]PlanTask{{Spec: "x"}}), 1)

	e = newEnv(t)
	e.assertAwaits(e.createPlan([]PlanTask{{Spec: "x", Check: "make lint"}}),
		`check_command: check "make lint" differs from default_check none`)

	e = newEnv(t)
	e.setSettings(`{"default_check": "go test ./..."}`)
	e.assertRuns(e.createPlan([]PlanTask{{Spec: "x"}, {Spec: "y", Check: "go test ./..."}}), 2)

	e = newEnv(t)
	e.setSettings(`{"default_check": "go test ./..."}`)
	res := e.createPlan([]PlanTask{{Spec: "x"}, {Spec: "y", Check: "make release"}})
	e.assertAwaits(res, `check_command: check "make release" differs from default_check "go test ./..."`)

	// A negative approval_max_tasks leaves the rule on.
	e = newEnv(t)
	e.setSettings(`{"default_check": "go test ./...", "approval_max_tasks": -1}`)
	e.assertAwaits(e.createPlan([]PlanTask{{Spec: "y", Check: "make release"}}), "check_command")
}

// TestAmendHoldsAddedTaskWithOtherCheck (§6.3): an amendment of an active
// plan whose added task carries a check other than default_check holds
// that task alone at the plan gate, its needs-you line naming the rule,
// while the plan stays active and the rest runs on. A respec of a pending
// task with such a check holds it the same way.
func TestAmendHoldsAddedTaskWithOtherCheck(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"default_check": "go test ./..."}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}})
	e.assertRuns(res, 1)

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "plain", Spec: "b"},
		{Name: "same", Spec: "c", Check: "go test ./..."},
		{Name: "other", Spec: "d", Check: "make release"},
	}})
	if am.State != "active" || len(am.Held) != 1 || am.Held[0].Name != "other" ||
		!strings.Contains(am.Held[0].Reason, `check_command: check "make release"`) {
		t.Fatalf("amendment = %+v, want active with the other-check task held", am)
	}
	if got := e.taskState(am.Held[0].TaskID); got != taskNeedsForeman {
		t.Errorf("held task state = %q, want needs_foreman", got)
	}
	for _, c := range am.Added[:2] {
		if got := e.taskState(c.TaskID); got != taskReady || c.JobID == 0 {
			t.Errorf("task %s = %q job %d, want ready with a job", c.Name, got, c.JobID)
		}
	}
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range st.NeedsYou {
		if it.Kind == "task" && it.ID == am.Held[0].TaskID {
			found = true
			if !strings.Contains(it.Reason, "check_command") || !strings.Contains(it.Reason, "release:") {
				t.Errorf("needs-you entry = %+v, want the rule and how to release it", it)
			}
		}
	}
	if !found {
		t.Errorf("needs-you entries = %+v, want the held task", st.NeedsYou)
	}

	// A respec of a pending task whose check is not the default holds it.
	e = newEnv(t)
	e.setSettings(`{"default_check": "go test ./..."}`)
	res = e.createPlan([]PlanTask{{Name: "a", Spec: "a"}, {Name: "b", Spec: "b", Check: "make release", Deps: []string{"a"}}})
	e.assertAwaits(res, "check_command")
	if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	re := e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "b", Spec: "b, and more", Mode: RespecReplace}}})
	if re.State != "active" || len(re.Held) != 1 || !strings.Contains(re.Held[0].Reason, "check_command") {
		t.Fatalf("respec = %+v, want the task held for its check", re)
	}
}

func TestApprovalLimitZeroAndNegative(t *testing.T) {
	// 0 is the default and means off: the count rule holds nothing.
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 0}`)
	e.assertRuns(e.createPlan(nTasks(9)), 9)

	// A negative limit is off as well, for the count rule alone: the
	// per-task rules still hold.
	e = newEnv(t)
	e.setSettings(`{"approval_max_tasks": -1}`)
	e.assertRuns(e.createPlan(nTasks(9)), 9)

	e = newEnv(t)
	e.setSettings(`{"approval_max_tasks": -1, "approval_protected_paths": ["go.mod"], "approval_classes": "implement"}`)
	tasks := nTasks(9)
	tasks[0].Class = "answer"
	tasks[1].Spec = "edit go.mod"
	res := e.createPlan(tasks)
	e.assertAwaits(res, "class answer")
	e.assertAwaits(res, "protected paths: go.mod")

	e = newEnv(t)
	e.setSettings(`{"approval_max_tasks": 2}`)
	e.assertAwaits(e.createPlan(nTasks(3)), "3 tasks, over the limit of 2")
}

// TestPlanDecisionVersion: a decision naming the plan version the user
// was shown is applied only while the plan is still at it; an amendment
// of any kind moves the version and the old decision is refused whole.
// Version 0 names none and checks nothing (the CLI's decisions).
func TestPlanDecisionVersion(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan(nTasks(1))
	e.assertAwaits(res, "gate_plan is ask")
	if got := e.int("SELECT version FROM plans WHERE id = ?", res.PlanID); got != 1 {
		t.Fatalf("new plan version = %d, want 1", got)
	}
	e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "more", Spec: "one more"}}})
	if got := e.int("SELECT version FROM plans WHERE id = ?", res.PlanID); got != 2 {
		t.Fatalf("version after an amendment = %d, want 2", got)
	}
	if _, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 1, false); !errors.Is(err, ErrPlanVersionStale) {
		t.Fatalf("approve at the old version: %v, want ErrPlanVersionStale", err)
	}
	if _, err := e.eng.RejectPlanVersion(e.ctx, 0, res.PlanID, 1); !errors.Is(err, ErrPlanVersionStale) {
		t.Fatalf("reject at the old version: %v, want ErrPlanVersionStale", err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		t.Fatalf("a stale decision moved the plan to %q", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Fatalf("a stale decision queued %d work jobs", got)
	}
	dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 2, false)
	if err != nil || dec.State != "active" {
		t.Fatalf("approve at the current version: %+v, %v", dec, err)
	}

	other := e.createPlan(nTasks(1))
	if _, err := e.eng.RejectPlanVersion(e.ctx, 0, other.PlanID, 0); err != nil {
		t.Fatalf("reject with no version: %v", err)
	}
}

func TestApprovePlanQueuesFirstWaveOnly(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "first"},
		{Name: "b", Spec: "second", Deps: []string{"a"}},
		{Name: "c", Spec: "third"},
	})
	e.assertAwaits(res, "gate_plan is ask")

	dec, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != "active" || len(dec.Tasks) != 2 {
		t.Fatalf("decision = %+v, want active with the two dependency-free tasks", dec)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Errorf("plan state = %q", got)
	}
	states := []string{"ready", "pending", "ready"}
	for i, want := range states {
		if got := e.str("SELECT state FROM tasks WHERE id = ?", res.Tasks[i].TaskID); got != want {
			t.Errorf("task %d state = %q, want %q", i+1, got, want)
		}
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'queued'"); got != 2 {
		t.Errorf("queued work jobs = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ?", res.Tasks[1].TaskID); got != 0 {
		t.Errorf("the dependent task has %d jobs, want none", got)
	}

	// A second yes is refused, and so is a no after it.
	if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err == nil {
		t.Error("approving an active plan succeeded")
	}
	if _, err := e.eng.RejectPlan(e.ctx, 0, res.PlanID); err == nil {
		t.Error("rejecting an active plan succeeded")
	}
	if _, err := e.eng.ApprovePlan(e.ctx, 0, 9999); err == nil {
		t.Error("approving a missing plan succeeded")
	}
	if _, err := e.eng.ApprovePlan(e.ctx, e.project+1, res.PlanID); err == nil {
		t.Error("approving across projects succeeded")
	}
}

func TestRejectPlanCancelsTasks(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 1}`)
	res := e.createPlan(nTasks(2))
	e.assertAwaits(res, "2 tasks")

	dec, err := e.eng.RejectPlan(e.ctx, 0, res.PlanID)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if dec.State != "cancelled" {
		t.Errorf("decision = %+v", dec)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "cancelled" {
		t.Errorf("plan state = %q", got)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ? AND state = 'cancelled'", res.PlanID); got != 2 {
		t.Errorf("cancelled tasks = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none", got)
	}
	if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err == nil {
		t.Error("approving a rejected plan succeeded")
	}
	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.NeedsYou) != 0 {
		t.Errorf("needs you = %+v, want the rejected plan gone", st.NeedsYou)
	}
}

func TestAwaitingPlanInNeedsYouWithReasons(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 5, "approval_protected_paths": ["go.mod"], "approval_classes": "implement"}`)
	tasks := nTasks(6)
	tasks[2].Class = "answer"
	tasks[3].Check = "git diff go.mod"
	res := e.createPlan(tasks)

	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.NeedsYou) != 1 {
		t.Fatalf("needs you = %+v, want the awaiting plan", st.NeedsYou)
	}
	got := st.NeedsYou[0]
	if got.Kind != "plan" || got.ID != res.PlanID || got.State != planAwaitingApproval {
		t.Errorf("entry = %+v", got)
	}
	for _, want := range []string{"6 tasks, over the limit of 5", "class answer", "protected paths: go.mod"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason %q lacks %q", got.Reason, want)
		}
	}
	// The awaiting plan lists in full beside the seeded active one:
	// every live plan shows, awaiting approval or not.
	if len(st.Plans) != 2 || st.Plans[0].ID != e.plan || st.Plans[1].ID != res.PlanID {
		t.Errorf("plans = %+v, want the seeded active plan and the awaiting one", st.Plans)
	}
	if awaiting := st.Plans[1]; awaiting.State != planAwaitingApproval || len(awaiting.Tasks) != 6 {
		t.Errorf("the awaiting plan = %+v, want its six tasks listed", awaiting)
	}
	// The event payload is the source: it carries the structure too.
	payload := e.str("SELECT payload FROM events WHERE kind = 'plan_awaiting_approval'")
	for _, want := range []string{`"classes":["answer"]`, `"paths":["go.mod"]`, fmt.Sprintf(`"plan":%d`, res.PlanID), `"count":6`} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload %s lacks %s", payload, want)
		}
	}
}

// TestApprovalRetroHoldsARetroPlan (§14.3): under approval_retro a retro
// plan waits with its needs-you line and no job; approval releases it,
// rejection cancels it with the offer's cursor left moved, and
// stop-asking turns the rule off.
func TestApprovalRetroHoldsARetroPlan(t *testing.T) {
	const why = "held by rule approval_retro: a retro of 3 offered tasks"
	held := func(t *testing.T) (*env, []int64, CreatePlanResult) {
		e := newEnv(t)
		ids := e.offerOpen(3)
		e.setSettings(`{"retro_min_tasks": 1, "approval_retro": true}`)
		res := e.createPlan([]PlanTask{retroTask()})
		// assertAwaits counts every work job, the seeded tasks' included.
		if res.State != planAwaitingApproval || !slices.Equal(res.Reasons, []string{why}) {
			t.Fatalf("plan = %s %v, want %s for %q", res.State, res.Reasons, planAwaitingApproval, why)
		}
		if got := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ?", res.Tasks[0].TaskID); got != 0 {
			t.Fatalf("retro task jobs = %d, want none", got)
		}
		st, err := e.eng.Status(e.ctx, e.project)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.NeedsYou) != 1 || st.NeedsYou[0].Reason != why {
			t.Fatalf("needs you = %+v, want the plan held with %q", st.NeedsYou, why)
		}
		return e, ids, res
	}

	for _, stop := range []bool{false, true} {
		e, _, res := held(t)
		dec, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, stop)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if dec.State != "active" || len(dec.Tasks) != 1 || dec.Tasks[0].JobID == 0 {
			t.Errorf("decision = %+v, want active with the retro queued", dec)
		}
		var want []string
		if stop {
			want = []string{"approval_retro=false"}
		}
		if !slices.Equal(dec.Settings, want) {
			t.Errorf("stop-asking %t changed %v, want %v", stop, dec.Settings, want)
		}
	}

	e, ids, res := held(t)
	if _, err := e.eng.RejectPlan(e.ctx, 0, res.PlanID); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if got := e.str("SELECT state FROM tasks WHERE id = ?", res.Tasks[0].TaskID); got != taskCancelled {
		t.Errorf("retro task = %s, want cancelled", got)
	}
	if got := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); got != ids[2] {
		t.Errorf("cursor at %d, want the offer's last task %d", got, ids[2])
	}
	if _, ok := e.openOffer(); ok {
		t.Error("the rejected retro's offer is open again")
	}
}

// TestApprovalRetroAfterPlanReview (§14.3, §6.2): a reviewed retro plan
// meets the rule at the verdict, and its work waits for the user.
func TestApprovalRetroAfterPlanReview(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.offerOpen(2)
	e.setSettings(`{"retro_min_tasks": 1, "approval_retro": true}`)
	res := e.createPlan([]PlanTask{retroTask()})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		t.Fatalf("plan state after approve = %q, want %s", got, planAwaitingApproval)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ?", res.Tasks[0].TaskID); got != 0 {
		t.Errorf("retro task jobs = %d, want none", got)
	}
	want := "held by rule approval_retro: a retro of 2 offered tasks"
	if p, ok := e.eventPayloadOf(evPlanAwaitingApproval); !ok || p.Reason != want {
		t.Errorf("awaiting event = %+v (%t), want reason %q", p, ok, want)
	}
}

// TestApprovePlanReleasesAllRuleHoldsAndRebaselines (§6.3): one approval
// of an active plan releases every task a rule holds, a check_command hold
// beside a max_tasks one, and resets the approved-shape baseline to the
// kept shape for all of them; an approval that releases nothing leaves the
// baseline as it is. The baseline's three estimate highs are left out when
// no cohort stands behind the plan, and stored when a cohort of five
// stands behind each kept class.
func TestApprovePlanReleasesAllRuleHoldsAndRebaselines(t *testing.T) {
	cases := []struct {
		name              string
		history           bool
		created, released string
	}{
		{"estimates unknown", false, `{"tasks":1,"verification_runs":0}`, `{"tasks":3,"verification_runs":1}`},
		// One implement task's p85, then two beside one review task's:
		// each is 500 tokens, 1.25 dollars and 300 wall seconds.
		{"estimates known", true,
			`{"tasks":1,"verification_runs":0,"est_tokens_high":500,"est_usd_high":1.25,"est_wall_seconds_high":300}`,
			`{"tasks":3,"verification_runs":1,"est_tokens_high":1500,"est_usd_high":3.75,"est_wall_seconds_high":900}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			if c.history {
				f := newCohortFixture(e)
				f.cohort(classImplement, "standard", 5, theLadder)
				f.cohort(classReview, "standard", 5, theLadder)
			}
			e.setSettings(`{"approval_max_tasks": 2, "default_check": "go test ./..."}`)
			res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}})
			// What assertRuns checks, the work jobs counted over the plan's
			// own tasks: the seeded history holds work jobs too.
			if res.State != "active" || len(res.Reasons) != 0 {
				t.Errorf("plan = %s %v, want active, no reasons", res.State, res.Reasons)
			}
			if got := e.int("SELECT COUNT(*) FROM jobs j JOIN tasks t ON t.id = j.task_id WHERE t.plan_id = ? AND j.kind = 'work'", res.PlanID); got != 1 {
				t.Errorf("the plan's work jobs = %d, want 1", got)
			}
			e.wantBaseline(res.PlanID, "after the creation", c.created)

			check := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "b", Check: "make release"}}})
			if len(check.Held) != 1 || !strings.Contains(check.Held[0].Reason, "check_command") {
				t.Fatalf("amendment = %+v, want the task held for its check", check)
			}
			count := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "c", Spec: "c", Class: classReview}}})
			if len(count.Held) != 1 || !strings.Contains(count.Held[0].Reason, "over the limit of 2") {
				t.Fatalf("amendment = %+v, want the task held for the task count", count)
			}
			e.wantBaseline(res.PlanID, "while the tasks are held", c.created)

			if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err != nil {
				t.Fatalf("approve: %v", err)
			}
			for _, h := range []HeldTask{check.Held[0], count.Held[0]} {
				if got := e.taskState(h.TaskID); got != taskReady {
					t.Errorf("released task %s = %q, want ready", h.Name, got)
				}
				if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND task_id = ?", evTaskPlanReleased, h.TaskID); got != 1 {
					t.Errorf("task_plan_released events of %s = %d, want 1", h.Name, got)
				}
			}
			e.wantBaseline(res.PlanID, "after the release", c.released)

			// The plan grows with nothing held, and the approval has nothing to
			// release: the baseline stays the released one.
			e.setSettings(`{"default_check": "go test ./..."}`)
			if am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "d"}}}); len(am.Held) != 0 {
				t.Fatalf("amendment = %+v, want nothing held", am)
			}
			if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); !errors.Is(err, ErrPlanNotAwaiting) {
				t.Fatalf("approve with nothing held = %v, want ErrPlanNotAwaiting", err)
			}
			e.wantBaseline(res.PlanID, "after an approval that released nothing", c.released)
		})
	}
}
