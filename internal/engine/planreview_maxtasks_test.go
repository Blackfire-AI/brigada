package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// maxTasksPlan is an active, running one-task plan under
// approval_max_tasks, whose creation skipped the plan review (§6.2).
func maxTasksPlan(e *env, limit int) int64 {
	e.t.Helper()
	e.setSettings(fmt.Sprintf(`{"approval_max_tasks": %d}`, limit))
	res := e.createPlan([]PlanTask{{Name: "solo", Spec: "look at the branch", Class: "review"}})
	if res.State != "active" {
		e.t.Fatalf("plan state = %q, want active", res.State)
	}
	return res.PlanID
}

func twoAdditions() PlanAmendment {
	return PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "do b"}, {Name: "c", Spec: "do c"}}}
}

// TestPlanReviewAmendmentPastMaxTasksHolds (§6.3): every verdict that
// releases an amendment batch holds the added tasks of a plan grown past
// approval_max_tasks, and the user's approval releases them.
func TestPlanReviewAmendmentPastMaxTasksHolds(t *testing.T) {
	verdict := func(e *env, v string) {
		e.t.Helper()
		e.reviewVerdict(e.lease(e.runner2, nil, nil), v, theFindings)
	}
	paths := []struct {
		name     string
		reviewer bool
		conclude func(e *env, plan int64)
	}{
		{"approve", true, func(e *env, _ int64) { verdict(e, verdictApprove) }},
		{"spent round cap", true, func(e *env, plan int64) {
			verdict(e, verdictChanges)
			// The answer respecifies an addition, which stays one.
			e.amend(plan, PlanAmendment{Respec: []PlanRespec{{Task: "b", Spec: "do b, carefully"}}})
			verdict(e, verdictChanges)
		}},
		{"forced conclusion", false, func(*env, int64) {}},
		{"plan_accept", true, func(e *env, plan int64) {
			verdict(e, verdictChanges)
			if _, err := e.eng.AcceptPlan(e.ctx, e.project, plan, "good as it is"); err != nil {
				e.t.Fatalf("accept: %v", err)
			}
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			e := newPlanReviewEnv(t)
			e.offerForeman(e.runner1)
			if p.reviewer {
				e.offerReviewer()
			}
			plan := maxTasksPlan(e, 2)
			am := e.amend(plan, twoAdditions())
			p.conclude(e, plan)

			if got := e.str("SELECT state FROM plans WHERE id = ?", plan); got != "active" {
				t.Fatalf("plan state = %q, want active", got)
			}
			for _, a := range am.Added {
				if got := e.taskState(a.TaskID); got != taskNeedsForeman {
					t.Errorf("added task %d = %q, want held", a.TaskID, got)
				}
			}
			if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND payload LIKE '%3 tasks, over the limit of 2%'", evTaskPlanHeld); got != 2 {
				t.Errorf("max_tasks holds = %d, want the two additions", got)
			}

			dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, plan, 0, true)
			if err != nil {
				t.Fatalf("approve: %v", err)
			}
			if strings.Join(dec.Settings, " ") != "approval_max_tasks=3" {
				t.Errorf("settings = %v, want the limit raised to the total", dec.Settings)
			}
			for _, a := range am.Added {
				if got := e.taskState(a.TaskID); got != taskReady {
					t.Errorf("released task %d = %q, want ready", a.TaskID, got)
				}
			}
		})
	}
}

// TestPlanReviewAmendmentWithinMaxTasksHoldsNothing (§6.3): additions
// that leave the plan at the limit start, and an amendment that only
// respecifies never trips the count, on a plan already past it or on a
// task an earlier amendment added.
func TestPlanReviewAmendmentWithinMaxTasksHoldsNothing(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	plan := maxTasksPlan(e, 3)
	e.amend(plan, PlanAmendment{Add: []PlanTask{
		{Name: "b", Spec: "do b"},
		{Name: "c", Spec: "do c", Deps: []string{"b"}},
	}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)

	e.setSettings(`{"approval_max_tasks": 1}`)
	e.amend(plan, PlanAmendment{Respec: []PlanRespec{{Task: "c", Spec: "do c, carefully"}}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)

	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskPlanHeld); got != 0 {
		t.Errorf("task_plan_held events = %d, want none", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'b'", plan); got != taskReady {
		t.Errorf("task b = %q, want ready", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'c'", plan); got != taskPending {
		t.Errorf("task c = %q, want pending behind b", got)
	}
}

// TestPlanReviewAwaitingPlanClearsAddedMarks (§6.3): a verdict that holds
// the whole plan for approval has judged its additions too.
func TestPlanReviewAwaitingPlanClearsAddedMarks(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)
	e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "do b"}}})
	const marked = "SELECT COUNT(*) FROM tasks WHERE amend_added = 1"
	if got := e.int(marked); got != 1 {
		t.Fatalf("marked tasks under review = %d, want the addition", got)
	}
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		t.Fatalf("plan state = %q, want %s", got, planAwaitingApproval)
	}
	if got := e.int(marked); got != 0 {
		t.Errorf("marked tasks after the verdict = %d, want none", got)
	}
}

// growthReviewPlan is an active plan of five implement tasks — a, c, d
// and e ready, b waiting on a — under amendment_growth_max_pct pct, its
// baseline of five tasks. With a reviewer the creation's review runs and
// is approved here; without one it is skipped and the plan is active at
// once.
func growthReviewPlan(e *env, pct int, reviewed bool) CreatePlanResult {
	e.t.Helper()
	e.setSettings(fmt.Sprintf(`{"amendment_growth_max_pct": %d}`, pct))
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Deps: []string{"a"}},
		{Name: "c", Spec: "do c"}, {Name: "d", Spec: "do d"}, {Name: "e", Spec: "do e"},
	})
	if reviewed {
		if res.State != planReviewing {
			e.t.Fatalf("plan state = %q, want %s", res.State, planReviewing)
		}
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		e.t.Fatalf("plan state after the creation's review = %q, want active", got)
	}
	e.wantBaseline(res.PlanID, "after the creation's review", `{"tasks":5,"verification_runs":0}`)
	return res
}

// threeAdditions grows a plan by f, g and h, none depending on another.
func threeAdditions() PlanAmendment {
	return PlanAmendment{Add: []PlanTask{{Name: "f", Spec: "do f"}, {Name: "g", Spec: "do g"}, {Name: "h", Spec: "do h"}}}
}

// wantRunning fails unless each named task of the plan is ready with its
// queued work job.
func wantRunning(e *env, plan int64, names ...string) {
	e.t.Helper()
	for _, name := range names {
		id := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = ?", plan, name)
		if got := e.taskState(id); got != taskReady || e.queuedWork(id) != 1 {
			e.t.Errorf("task %s = %s with %d queued jobs, want ready with its work job", name, got, e.queuedWork(id))
		}
	}
}

// TestPlanReviewAmendmentGrowthHoldsAddedTasks (§6.3): on the reviewed path
// the verdict's release holds the added tasks of an amendment that grew the
// plan past its baseline's allowance — never a task the batch only
// respecified — with the growth reason and kind, while the plan goes
// active and its other work runs on; the same verdict holds nothing with
// the setting off, with no baseline or within the allowance; and the
// owner's approve releases the hold and re-baselines the plan.
func TestPlanReviewAmendmentGrowthHoldsAddedTasks(t *testing.T) {
	reviewed := func(t *testing.T) (*env, CreatePlanResult, func()) {
		t.Helper()
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		res := growthReviewPlan(e, 50, true) // the allowance is 5 + 2: limit 7
		return e, res, func() {
			e.t.Helper()
			e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		}
	}

	t.Run("an approve verdict", func(t *testing.T) {
		e, res, approve := reviewed(t)
		plan := res.PlanID
		// Within the allowance the verdict releases the additions.
		e.amend(plan, PlanAmendment{Add: []PlanTask{{Name: "f", Spec: "do f"}, {Name: "g", Spec: "do g"}}})
		approve()
		wantRunning(e, plan, "f", "g")

		// The eighth task, beside a respec of the waiting b.
		am := e.amend(plan, PlanAmendment{
			Add:    []PlanTask{{Name: "h", Spec: "do h"}},
			Respec: []PlanRespec{{Task: "b", Spec: "do b, carefully"}},
		})
		if am.State != planReviewing {
			t.Fatalf("amended plan = %s, want %s", am.State, planReviewing)
		}
		approve()
		if got := e.str("SELECT state FROM plans WHERE id = ?", plan); got != "active" {
			t.Fatalf("plan state = %q, want active", got)
		}
		h := am.Added[0].TaskID
		if got := e.taskState(h); got != taskNeedsForeman || e.queuedWork(h) != 0 {
			t.Errorf("h = %s with %d queued jobs, want needs_foreman with none", got, e.queuedWork(h))
		}
		if kinds, ok := e.heldKindsOf(h); !ok || !slices.Equal(kinds, []string{holdAmendGrowth}) {
			t.Errorf("hold kinds = %v (held %v), want [%s]", kinds, ok, holdAmendGrowth)
		}
		if p, ok := e.eventPayloadOf(evTaskPlanHeld); !ok || p.Reason != "amendment_growth_max_pct task 8/7" {
			t.Errorf("task_plan_held event = %+v (%t), want the growth reason naming the task dimension", p, ok)
		}
		if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskPlanHeld); got != 1 {
			t.Errorf("task_plan_held events = %d, want h's alone", got)
		}
		// The respecified task is never held for growth; the plan's other
		// work runs on.
		b := res.Tasks[1].TaskID
		if _, ok := e.heldKindsOf(b); ok || e.taskState(b) != taskPending {
			t.Errorf("the respecified task reads held: a respec-only task never carries the growth kind")
		}
		wantRunning(e, plan, "a", "c", "d", "e", "f", "g")
		e.wantBaseline(plan, "while the growth hold stands", `{"tasks":5,"verification_runs":0}`)

		// The owner's approve releases h and re-baselines the plan.
		if _, err := e.eng.ApprovePlan(e.ctx, e.project, plan); err != nil {
			t.Fatalf("approve: %v", err)
		}
		if got := e.taskState(h); got != taskReady {
			t.Errorf("released task = %s, want ready", got)
		}
		e.wantBaseline(plan, "after the release", `{"tasks":8,"verification_runs":0}`)
	})

	t.Run("the setting off", func(t *testing.T) {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		plan := growthReviewPlan(e, 0, true).PlanID
		e.amend(plan, threeAdditions())
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskPlanHeld); got != 0 {
			t.Errorf("task_plan_held events = %d, want none with the setting off", got)
		}
		wantRunning(e, plan, "f", "g", "h")
	})

	t.Run("no baseline", func(t *testing.T) {
		// A plan restored reviewing before a baseline was stored: the
		// verdict holds nothing for growth, and stores the baseline as it
		// activates the plan.
		e, res, approve := reviewed(t)
		plan := res.PlanID
		e.amend(plan, threeAdditions())
		e.exec("UPDATE plans SET approved_shape_json = NULL WHERE id = ?", plan)
		approve()
		if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskPlanHeld); got != 0 {
			t.Errorf("task_plan_held events = %d, want none without a baseline", got)
		}
		wantRunning(e, plan, "f", "g", "h")
		e.wantBaseline(plan, "after the verdict", `{"tasks":8,"verification_runs":0}`)
	})

	t.Run("a forced conclusion", func(t *testing.T) {
		// No reviewer can be had: the amendment's review concludes at once
		// over its own batch.
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		plan := growthReviewPlan(e, 50, false).PlanID
		am := e.amend(plan, threeAdditions())
		// The verdict's release holds within the amendment's own
		// transaction, so the result names the plan active; the task
		// states and events tell the hold. Every added task carries it.
		if am.State != "active" {
			t.Fatalf("amended plan = %s, want active", am.State)
		}
		for _, a := range am.Added {
			if got := e.taskState(a.TaskID); got != taskNeedsForeman || e.queuedWork(a.TaskID) != 0 {
				t.Errorf("%s = %s with %d queued jobs, want needs_foreman with none", a.Name, got, e.queuedWork(a.TaskID))
			}
			if kinds, ok := e.heldKindsOf(a.TaskID); !ok || !slices.Equal(kinds, []string{holdAmendGrowth}) {
				t.Errorf("hold kinds of %s = %v (held %v), want [%s]", a.Name, kinds, ok, holdAmendGrowth)
			}
		}
		if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND payload LIKE '%amendment_growth_max_pct task 8/7%'", evTaskPlanHeld); got != 3 {
			t.Errorf("growth holds = %d, want the three additions with the growth reason", got)
		}
		wantRunning(e, plan, "a", "c", "d", "e")
	})
}
