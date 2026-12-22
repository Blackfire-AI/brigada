package engine

import (
	"slices"
	"strings"
	"testing"
)

// TestCommitLinesRoundTrip: commit_lines round-trip through plan_create,
// plan_amend's add and respec and the task read, reach the worker prompt,
// and a respec keeps them when omitted, replaces them and clears them
// with [] (§6.1).
func TestCommitLinesRoundTrip(t *testing.T) {
	e := newEnv(t)
	const line = "Refs org/private#6"
	res := e.createPlan([]PlanTask{
		{Name: "build", Spec: "build it", Class: "answer", CommitLines: []string{line, "second"}},
		{Name: "ship", Spec: "ship it", Class: "answer", Deps: []string{"build"}},
	})
	build, ship := res.Tasks[0], res.Tasks[1]
	col := func(task int64) string { return e.str("SELECT commit_lines FROM tasks WHERE id = ?", task) }
	info, err := e.eng.Task(e.ctx, build.TaskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if !slices.Equal(info.CommitLines, []string{line, "second"}) {
		t.Errorf("task read commit_lines = %q", info.CommitLines)
	}
	if p := e.str("SELECT prompt FROM jobs WHERE id = ?", build.JobID); !strings.Contains(p, "<commit-lines>\n"+line+"\nsecond\n</commit-lines>") {
		t.Errorf("the work job's prompt lacks the lines:\n%s", p)
	}
	if got := col(ship.TaskID); got != "[]" {
		t.Errorf("task without lines = %q, want []", got)
	}

	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{
		{Name: "extra", Spec: "extra work", Class: "answer", Deps: []string{"build"}, CommitLines: []string{"added"}},
	}})
	if got := col(am.Added[0].TaskID); got != `["added"]` {
		t.Errorf("added commit_lines = %q", got)
	}
	for _, step := range []struct {
		lines []string
		want  string
	}{
		{[]string{"one"}, `["one"]`},
		{nil, `["one"]`},
		{[]string{"two", "three"}, `["two","three"]`},
		{[]string{}, "[]"},
	} {
		e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "again", CommitLines: step.lines}}})
		if got := col(ship.TaskID); got != step.want {
			t.Errorf("respec %#v: commit_lines = %q, want %q", step.lines, got, step.want)
		}
	}
}

// TestCommitLinesRefusals: an empty line, a newline, a line over 200
// bytes and more than 5 lines each refuse plan_create and plan_amend's
// add and respec, naming the field; the limits themselves are accepted.
func TestCommitLinesRefusals(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{{Name: "root", Spec: "r", Class: "answer"}, {Name: "a", Spec: "a", Class: "answer", Deps: []string{"root"}}})
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"empty", []string{"ok", ""}, "commit_lines: line 2 is empty"},
		{"blank", []string{"  "}, "commit_lines: line 1 is empty"},
		{"newline", []string{"a\nb"}, "commit_lines: line 1 holds a newline"},
		{"carriage return", []string{"a\rb"}, "commit_lines: line 1 holds a newline"},
		{"long", []string{strings.Repeat("x", 201)}, "commit_lines: line 1 is 201 bytes, at most 200"},
		{"many", []string{"1", "2", "3", "4", "5", "6"}, "commit_lines: 6 lines, at most 5"},
	} {
		_, err := e.eng.CreatePlan(e.ctx, e.project, "bad", []PlanTask{{Spec: "s", CommitLines: c.lines}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: create err = %v, want %q", c.name, err, c.want)
		}
		_, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{{Spec: "s", CommitLines: c.lines}}, Caller: "foreman"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: amend add err = %v, want %q", c.name, err, c.want)
		}
		_, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "a", Spec: "s", CommitLines: c.lines}}, Caller: "foreman"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: respec err = %v, want %q", c.name, err, c.want)
		}
	}
	long := strings.Repeat("x", 200)
	e.createPlan([]PlanTask{{Spec: "s", Class: "answer", CommitLines: []string{long, "2", "3", "4", "5"}}})
}
