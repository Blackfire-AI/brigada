package engine

import (
	"slices"
	"strings"
	"testing"
)

// TestIssueLinesRoundTrip: closes and refs round-trip through
// plan_create, plan_amend's add and respec, and the task read; a task
// without them records '[]' and reads none; a respec without a list keeps
// it and [] clears it (§6.1).
func TestIssueLinesRoundTrip(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{
		{Name: "build", Spec: "build it", Class: "answer", Closes: []int64{3, 4}, Refs: []int64{9}},
		{Name: "ship", Spec: "ship it", Class: "answer", Deps: []string{"build"}},
	})
	build, ship := res.Tasks[0], res.Tasks[1]
	if got := e.str("SELECT closes FROM tasks WHERE id = ?", build.TaskID); got != "[3,4]" {
		t.Errorf("created closes = %q, want [3,4]", got)
	}
	if got := e.str("SELECT refs FROM tasks WHERE id = ?", build.TaskID); got != "[9]" {
		t.Errorf("created refs = %q, want [9]", got)
	}
	info, err := e.eng.Task(e.ctx, build.TaskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if !slices.Equal(info.Closes, []int64{3, 4}) || !slices.Equal(info.Refs, []int64{9}) {
		t.Errorf("task read closes/refs = %v/%v, want [3 4]/[9]", info.Closes, info.Refs)
	}
	if got := e.str("SELECT closes || refs FROM tasks WHERE id = ?", ship.TaskID); got != "[][]" {
		t.Errorf("task without issue lines = %q, want '[]' for both", got)
	}
	info, err = e.eng.Task(e.ctx, ship.TaskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if len(info.Closes) != 0 || len(info.Refs) != 0 {
		t.Errorf("task without issue lines reads %v/%v, want none", info.Closes, info.Refs)
	}

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "extra", Spec: "extra work", Class: "answer", Deps: []string{"build"}, Closes: []int64{7}},
	}})
	if got := e.str("SELECT closes FROM tasks WHERE id = ?", am.Added[0].TaskID); got != "[7]" {
		t.Errorf("added closes = %q, want [7]", got)
	}

	// respec: replaces what it names, keeps the other list, [] clears.
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "again", Closes: []int64{11}}}})
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "more", Refs: []int64{12}}}})
	if got := e.str("SELECT closes || refs FROM tasks WHERE id = ?", ship.TaskID); got != "[11][12]" {
		t.Errorf("respecced closes/refs = %q, want [11][12]", got)
	}
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "plain"}}})
	if got := e.str("SELECT closes || refs FROM tasks WHERE id = ?", ship.TaskID); got != "[11][12]" {
		t.Errorf("respec without lists = %q, want them kept", got)
	}
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "clear", Closes: []int64{}}}})
	if got := e.str("SELECT closes || refs FROM tasks WHERE id = ?", ship.TaskID); got != "[][12]" {
		t.Errorf("respec with [] closes = %q, want closes cleared", got)
	}
}

// TestIssueLinesRefusals: a number that is not a positive integer, one in
// both lists and more than ten together each refuse plan_create, plan_amend's
// add and respec, naming the field.
func TestIssueLinesRefusals(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{{Name: "root", Spec: "r", Class: "answer"}, {Name: "a", Spec: "a", Class: "answer", Deps: []string{"root"}, Refs: []int64{2}}})
	eleven := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	cases := []struct {
		name         string
		closes, refs []int64
		want         string
	}{
		{"zero in closes", []int64{0}, nil, "closes: 0 is not a positive integer"},
		{"negative in refs", nil, []int64{-3}, "refs: -3 is not a positive integer"},
		{"in both", []int64{5}, []int64{5}, "refs: issue 5 is also in closes"},
		{"too many", eleven[:6], eleven[6:], "closes and refs: 11 numbers, at most 10"},
	}
	for _, c := range cases {
		_, err := e.eng.CreatePlan(e.ctx, e.project, "bad", []PlanTask{{Spec: "s", Closes: c.closes, Refs: c.refs}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: create err = %v, want %q", c.name, err, c.want)
		}
		_, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{{Spec: "s", Closes: c.closes, Refs: c.refs}}, Caller: "foreman"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: amend add err = %v, want %q", c.name, err, c.want)
		}
		_, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "a", Spec: "s", Closes: c.closes, Refs: c.refs}}, Caller: "foreman"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: respec err = %v, want %q", c.name, err, c.want)
		}
	}
	// A respec's list is judged with the list it keeps: closes [2] meets
	// the recorded refs [2].
	_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "a", Spec: "s", Closes: []int64{2}}}, Caller: "foreman"})
	if err == nil || !strings.Contains(err.Error(), "refs: issue 2 is also in closes") {
		t.Errorf("respec against the kept refs: err = %v, want the both-lists refusal", err)
	}
	if got := e.str("SELECT closes FROM tasks WHERE id = ?", res.Tasks[1].TaskID); got != "[]" {
		t.Errorf("closes = %q after refusals, want untouched", got)
	}
}
