package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The characterization of the plan_amend write (amendPlanTx), whose
// phases decide and write over one amendPlanState: the refusal
// precedence of calls with several faults at once, with the exact text
// and sentinel of each refusal, and — for one amendment that does
// everything at once — the order of the result's slices and of the
// events. The code may move between the phases; what they decide and
// write may not.

// planAmendSentinels are the errors an amendment's refusal wraps: each
// refusal below says which of them errors.Is holds for.
var planAmendSentinels = []error{ErrNoPlan, ErrPlanNotLive, ErrInvalidClass}

// amendCycle is two added tasks that wait on each other.
var amendCycle = []PlanTask{
	{Name: "x", Spec: "x", Class: "answer", Deps: []string{"y"}},
	{Name: "y", Spec: "y", Class: "answer", Deps: []string{"x"}},
}

// TestPlanAmendCharacterizeRefusalPrecedence: a call with several faults
// at once is refused by the first one the write meets, in the order it
// meets them — the empty amendment, the plan and its state, each added
// task, the cancel, retarget, retier, respec and note rules, the
// dependencies, the cycle, a cancel's dependents, the approval rules —
// and never by a hold the rules would have made.
func TestPlanAmendCharacterizeRefusalPrecedence(t *testing.T) {
	for _, c := range []struct {
		name string
		// setup seeds an env and returns the call's scope, plan and
		// amendment, the refusal's exact text and the sentinels it wraps.
		setup func(t *testing.T, e *env) (project, plan int64, am PlanAmendment, want string, is []error)
	}{
		{
			"a missing plan under the wrong project",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				return e.project + 100, 424242, PlanAmendment{Cancel: cancels("x")}, "amend plan 424242: no such plan", []error{ErrNoPlan}
			},
		},
		{
			"another project's plan under that project's scope, with a cycle",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				return e.project + 100, res.PlanID, PlanAmendment{Add: amendCycle}, fmt.Sprintf("amend plan %d: no such plan", res.PlanID), []error{ErrNoPlan}
			},
		},
		{
			"a done plan under no scope, with a cycle",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				e.exec("UPDATE plans SET state = 'done' WHERE id = ?", res.PlanID)
				return 0, res.PlanID, PlanAmendment{Add: amendCycle},
					fmt.Sprintf("amend plan %d: plan is not live: plan %d is done; only an active, awaiting, reviewing or parked plan is amended", res.PlanID, res.PlanID), []error{ErrPlanNotLive}
			},
		},
		{
			"a done plan, with a cycle",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				e.exec("UPDATE plans SET state = 'done' WHERE id = ?", res.PlanID)
				return e.project, res.PlanID, PlanAmendment{Add: amendCycle},
					fmt.Sprintf("amend plan %d: plan is not live: plan %d is done; only an active, awaiting, reviewing or parked plan is amended", res.PlanID, res.PlanID), []error{ErrPlanNotLive}
			},
		},
		{
			"a cycle behind a duplicate name",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				am := PlanAmendment{Add: append(slices.Clone(amendCycle), PlanTask{Name: "a", Spec: "again", Class: "answer"})}
				return e.project, res.PlanID, am,
					fmt.Sprintf("amend plan %d: task name %q is already used by task %d a: names are unique in a plan", res.PlanID, "a", res.Tasks[0].TaskID), nil
			},
		},
		{
			"a cycle behind an added task of no class",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				am := PlanAmendment{Add: append(slices.Clone(amendCycle), PlanTask{Name: "z", Spec: "z", Class: "sorcery"})}
				return e.project, res.PlanID, am,
					fmt.Sprintf("amend plan %d: added task 3 %q: %s", res.PlanID, "z", ClassRefusal("sorcery")), []error{ErrInvalidClass}
			},
		},
		{
			"the retier of a running task over approval_max_tasks",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				e.setSettings(`{"approval_max_tasks": 1}`)
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				if g := e.leaseAny(e.runner1); g == nil || g.TaskID != res.Tasks[0].TaskID {
					t.Fatalf("lease = %+v, want a's job running", g)
				}
				am := PlanAmendment{
					Add:    []PlanTask{{Name: "f", Spec: "f", Class: "answer"}},
					Retier: []PlanRetier{{Task: "a", Tier: "light"}},
				}
				return e.project, res.PlanID, am,
					fmt.Sprintf("amend plan %d: retier: task %d a is running; only pending, ready or needs_foreman tasks can change tier or effort", res.PlanID, res.Tasks[0].TaskID), nil
			},
		},
		{
			"a cancel with a dependent, with a cycle",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{
					{Name: "a", Spec: "a", Class: "answer"},
					{Name: "b", Spec: "b", Class: "answer", Deps: []string{"a"}},
				})
				am := PlanAmendment{Add: amendCycle, Cancel: cancels("a")}
				return e.project, res.PlanID, am,
					fmt.Sprintf("amend plan %d: dependency cycle: x -> y -> x", res.PlanID), nil
			},
		},
		{
			"the empty amendment on a done plan",
			func(t *testing.T, e *env) (int64, int64, PlanAmendment, string, []error) {
				res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
				e.exec("UPDATE plans SET state = 'done' WHERE id = ?", res.PlanID)
				return e.project, res.PlanID, PlanAmendment{},
					fmt.Sprintf("amend plan %d: nothing to amend: give tasks to add, cancel, retarget, retier, respec or note", res.PlanID), nil
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			project, plan, am, want, is := c.setup(t, e)
			_, err := e.eng.AmendPlan(e.ctx, project, plan, am)
			if err == nil {
				t.Fatalf("the amendment succeeded, want the refusal %q", want)
			}
			if got := err.Error(); got != want {
				t.Errorf("refusal = %q, want %q", got, want)
			}
			for _, s := range planAmendSentinels {
				if got := errors.Is(err, s); got != slices.Contains(is, s) {
					t.Errorf("errors.Is(refusal, %v) = %v, want %v", s, got, !got)
				}
			}
		})
	}
}

// TestPlanAmendCharacterizeRefusalTwins: the faults the precedence table
// stacks behind an earlier one refuse alone too, each with its own text,
// or — for the task count — hold instead of refuse: the table's
// refusals are the first of several, not the only fault.
func TestPlanAmendCharacterizeRefusalTwins(t *testing.T) {
	// A cancel whose dependent stays.
	e := newEnv(t)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "answer"},
		{Name: "b", Spec: "b", Class: "answer", Deps: []string{"a"}},
	})
	_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("a")})
	want := fmt.Sprintf("amend plan %d: cancel: task %d a has dependents built on its branch: task %d b (pending); cancel each in this same amendment, or re-point a pending one off it",
		res.PlanID, res.Tasks[0].TaskID, res.Tasks[1].TaskID)
	if err == nil || err.Error() != want {
		t.Errorf("cancel with a dependent: err = %v, want %q", err, want)
	}
	for _, s := range planAmendSentinels {
		if errors.Is(err, s) {
			t.Errorf("errors.Is(refusal, %v) = true, want false", s)
		}
	}

	// Over approval_max_tasks, the added task holds and the plan stays
	// active: the task count never refuses an amendment.
	e2 := newEnv(t)
	e2.setSettings(`{"approval_max_tasks": 1}`)
	res2 := e2.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
	if g := e2.leaseAny(e2.runner1); g == nil || g.TaskID != res2.Tasks[0].TaskID {
		t.Fatalf("lease = %+v, want a's job running", g)
	}
	am := e2.amend(res2.PlanID, PlanAmendment{Add: []PlanTask{{Name: "f", Spec: "f", Class: "answer"}}})
	if am.State != "active" || len(am.Added) != 1 || len(am.Held) != 1 || am.Held[0].Name != "f" || am.Held[0].Reason != "2 tasks, over the limit of 1" {
		t.Errorf("amendment over the limit = %+v, want active, f added and held for the task count", am)
	}
}

// eventsAfter lists, in write order, the events written after the given
// id: each as its kind and, for a task's event, the task's name.
func (e *env) eventsAfter(after int64) []string {
	e.t.Helper()
	var out []string
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT e.kind, COALESCE(t.name, '') FROM events e
			LEFT JOIN tasks t ON t.id = e.task_id WHERE e.id > ? ORDER BY e.id`, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, name string
			if err := rows.Scan(&kind, &name); err != nil {
				return err
			}
			out = append(out, strings.TrimSpace(kind+" "+name))
		}
		return rows.Err()
	})
	if err != nil {
		e.t.Fatalf("read the events: %v", err)
	}
	return out
}

// sameCreated reports whether two task lists agree on id, name and job,
// in order.
func sameCreated(got, want []CreatedTask) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].TaskID != want[i].TaskID || got[i].Name != want[i].Name || got[i].JobID != want[i].JobID {
			return false
		}
	}
	return true
}

// TestPlanAmendCharacterizeResultOrder: one amendment that cancels,
// retargets, retiers, respecs, notes and adds — an add that starts at
// once, one that waits and one a rule holds, a respec a rule holds —
// pins the result's slices in their order, the plan_amended event's
// payload and the events in write order: a task's events ride its own
// writes, cancels first, and the held tasks come in the order the write
// meets them, respecified before added.
func TestPlanAmendCharacterizeResultOrder(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_protected_paths": ["go.mod"]}`)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a", Class: "answer"},
		{Name: "b", Spec: "b", Class: "answer", Deps: []string{"a"}},
		{Name: "c", Spec: "c", Class: "answer", Deps: []string{"a"}},
		{Name: "d", Spec: "d", Class: "answer", Deps: []string{"a"}},
		{Name: "e", Spec: "e", Class: "answer", Deps: []string{"a"}},
	})
	b, c, d, ee := res.Tasks[1].TaskID, res.Tasks[2].TaskID, res.Tasks[3].TaskID, res.Tasks[4].TaskID
	f, g, h := ee+1, ee+2, ee+3
	before := e.int("SELECT COALESCE(MAX(id), 0) FROM events")

	am, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{
			{Name: "f", Spec: "f", Class: "answer"},
			{Name: "g", Spec: "g", Class: "answer", Deps: []string{"c"}},
			{Name: "h", Spec: "edit go.mod", Class: "answer"},
		},
		Cancel:   []PlanCancel{{Task: "b", Reason: "not needed"}},
		Retarget: []PlanRetarget{{Task: "e", Deps: []string{"d"}}},
		Retier:   []PlanRetier{{Task: "e", Tier: "light"}},
		Respec:   []PlanRespec{{Task: "c", Spec: "edit go.mod"}, {Task: "d", Spec: "d twice", Mode: RespecAppend}},
		Note:     []PlanNote{{Task: "c", Note: "mind the cache"}},
		Caller:   "foreman",
	})
	if err != nil {
		t.Fatalf("amend plan %d: %v", res.PlanID, err)
	}
	jobF := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work'", f)

	if am.PlanID != res.PlanID || am.State != "active" {
		t.Errorf("amendment = plan %d %s, want plan %d active", am.PlanID, am.State, res.PlanID)
	}
	if !sameCreated(am.Added, []CreatedTask{{TaskID: f, Name: "f", JobID: jobF}, {TaskID: g, Name: "g"}, {TaskID: h, Name: "h"}}) {
		t.Errorf("added = %+v, want f started, then g and h without a job", am.Added)
	}
	if !slices.Equal(am.Cancelled, []int64{b}) {
		t.Errorf("cancelled = %v, want [b]", am.Cancelled)
	}
	if !slices.Equal(am.Retargeted, []int64{ee}) {
		t.Errorf("retargeted = %v, want [e]", am.Retargeted)
	}
	if !slices.Equal(am.Retiered, []int64{ee}) {
		t.Errorf("retiered = %v, want [e]", am.Retiered)
	}
	if !slices.Equal(am.Respecced, []int64{c, d}) {
		t.Errorf("respecced = %v, want [c d]", am.Respecced)
	}
	if !slices.Equal(am.Noted, []int64{c}) {
		t.Errorf("noted = %v, want [c]", am.Noted)
	}
	if !sameCreated(am.Started, []CreatedTask{{TaskID: f, Name: "f", JobID: jobF}}) {
		t.Errorf("started = %+v, want f's work alone", am.Started)
	}
	if want := []HeldTask{{TaskID: c, Name: "c", Reason: "protected paths: go.mod"}, {TaskID: h, Name: "h", Reason: "protected paths: go.mod"}}; !slices.Equal(am.Held, want) {
		t.Errorf("held = %+v, want the respecified c before the added h, each for the protected path", am.Held)
	}
	if len(am.Reasons) != 0 {
		t.Errorf("reasons = %q, want none: an active plan's amendment never waits for approval", am.Reasons)
	}

	// Each task's events ride its own writes: a respec's recorded spec,
	// its hold, then its note; each add's recorded spec and its hold;
	// the started add's job; the plan's one event last.
	if got, want := e.eventsAfter(before), []string{
		"task_cancelled_by_amend b",
		"task_spec_recorded c", "task_plan_held c",
		"task_spec_recorded d",
		"task_note_set c",
		"task_spec_recorded f", "task_spec_recorded g", "task_spec_recorded h", "task_plan_held h",
		"job_created f",
		"plan_amended",
	}; !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q in write order", got, want)
	}
	p, ok := e.eventPayloadOf(evPlanAmended)
	if !ok {
		t.Fatalf("no %s event", evPlanAmended)
	}
	if want := fmt.Sprintf("added task %d f, task %d g, task %d h; cancelled task %d; re-pointed task %d e to wait on task %d d; retiered task %d; "+
		"respecified task %d, task %d; noted task %d; held task %d c for approval: protected paths: go.mod; held task %d h for approval: protected paths: go.mod",
		f, g, h, b, ee, d, ee, c, d, c, c, h); p.Reason != want {
		t.Errorf("plan_amended reason = %q, want %q", p.Reason, want)
	}
	if p.Count != 9 || p.Status != "active" || !slices.Equal(p.Retiered, []int64{ee}) || p.Plan != res.PlanID {
		t.Errorf("plan_amended payload = count %d, status %q, retiered %v, plan %d; want count 9, active, [e], plan %d",
			p.Count, p.Status, p.Retiered, p.Plan, res.PlanID)
	}
}
