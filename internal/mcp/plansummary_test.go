package mcp

import (
	"strings"
	"testing"
)

// TestServePlanToolsCarryShapeAndGrowth (§6.2 "Plan shape", §6.3
// "Summaries and invariants"): plan_create's text ends with the plan's
// kept shape as a `shape:` line of JSON, and plan_amend's with the kept
// shape the amendment leaves and a `growth:` line — baseline, current and
// exceeded — the objects the API sends, through the bridge to the caller:
// exceeded a list, empty when nothing is over or the setting is off, and
// never null; a plan that was never active reads a null baseline with
// current still filled.
func TestServePlanToolsCarryShapeAndGrowth(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"amendment_growth_max_pct": 50}`)
	s := start(t, e)
	call := func(id int, name string, args map[string]any) string {
		t.Helper()
		text, isErr := toolText(t, s.call(id, "tools/call", map[string]any{"name": name, "arguments": args}))
		if isErr {
			t.Fatalf("%s errored: %s", name, text)
		}
		return text
	}
	// line reads the tool's answer line that opens with label, "" when
	// none does.
	line := func(text, label string) string {
		t.Helper()
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, label+" ") {
				return l
			}
		}
		return ""
	}

	// The creation: every answer ends with the kept shape, the estimates
	// unknown and so left out — the JSON form, never insufficient_history.
	text := call(1, "plan_create", map[string]any{"title": "two steps", "tasks": []any{
		map[string]any{"name": "a", "spec": "one"},
		map[string]any{"name": "b", "spec": "two", "deps": []any{"a"}},
	}})
	const want = `shape: {"tasks":2,"critical_path":2,"expected_work":8,"expected_fix":16,"expected_review":16,"verification_runs":0}`
	if line(text, "shape:") != want {
		t.Errorf("plan_create shape line = %q, want %q:\n%s", line(text, "shape:"), want, text)
	}
	if !strings.HasSuffix(text, "\n"+want) || strings.Contains(text, "growth:") {
		t.Errorf("plan_create text does not end with the shape alone:\n%s", text)
	}

	// The amendment: the shape it leaves, and the growth against the plan's
	// approved shape — the fourth task over the allowance of three, held
	// by the dimension the summary lists.
	text = call(2, "plan_amend", map[string]any{"plan": 1, "add": []any{
		map[string]any{"name": "c", "spec": "three"},
		map[string]any{"name": "d", "spec": "four"},
	}})
	shape := `shape: {"tasks":4,"critical_path":2,"expected_work":16,"expected_fix":32,"expected_review":32,"verification_runs":0}`
	growth := `growth: {"baseline":{"tasks":2,"verification_runs":0},"current":{"tasks":4,"verification_runs":0},"exceeded":["tasks"]}`
	if line(text, "shape:") != shape || line(text, "growth:") != growth {
		t.Errorf("plan_amend lines = %q and %q, want %q and %q:\n%s", line(text, "shape:"), line(text, "growth:"), shape, growth, text)
	}
	if !strings.HasSuffix(text, "\n"+shape+"\n"+growth) || strings.Count(text, "amendment_growth_max_pct task 4/3") != 2 {
		t.Errorf("plan_amend text does not end with the shape and the growth, after the two holds naming the listed dimension:\n%s", text)
	}
	// A repeated identical call replays the first answer, summaries and all.
	if again := call(3, "plan_amend", map[string]any{"plan": 1, "add": []any{
		map[string]any{"name": "c", "spec": "three"},
		map[string]any{"name": "d", "spec": "four"},
	}}); again != text {
		t.Errorf("a repeated plan_amend = %q, want the first answer", again)
	}

	// With the setting off, exceeded is an empty list — never null —
	// while baseline and current are still filled.
	setProjectDefault(t, e, `{}`)
	text = call(4, "plan_amend", map[string]any{"plan": 1, "add": []any{map[string]any{"name": "f", "spec": "six"}}})
	if want := `growth: {"baseline":{"tasks":2,"verification_runs":0},"current":{"tasks":5,"verification_runs":0},"exceeded":[]}`; line(text, "growth:") != want {
		t.Errorf("plan_amend growth with the setting off = %q, want %q:\n%s", line(text, "growth:"), want, text)
	}
	if line(text, "shape:") != `shape: {"tasks":5,"critical_path":2,"expected_work":20,"expected_fix":40,"expected_review":40,"verification_runs":0}` {
		t.Errorf("plan_amend shape with the setting off = %q:\n%s", line(text, "shape:"), text)
	}

	// A plan that was never active — awaiting approval — has no baseline:
	// null, with current still filled and exceeded empty; the creation's
	// answer carries its shape there too.
	setProjectDefault(t, e, `{"gate_plan": "ask", "amendment_growth_max_pct": 50}`)
	text = call(5, "plan_create", map[string]any{"title": "waiting", "tasks": []any{map[string]any{"name": "x", "spec": "x"}}})
	if !strings.Contains(text, "awaiting approval") || line(text, "shape:") != `shape: {"tasks":1,"critical_path":1,"expected_work":4,"expected_fix":8,"expected_review":8,"verification_runs":0}` {
		t.Errorf("plan_create of an awaiting plan lacks its shape:\n%s", text)
	}
	text = call(6, "plan_amend", map[string]any{"plan": 2, "add": []any{map[string]any{"name": "y", "spec": "y"}, map[string]any{"name": "z", "spec": "z"}}})
	if want := `growth: {"baseline":null,"current":{"tasks":3,"verification_runs":0},"exceeded":[]}`; line(text, "growth:") != want {
		t.Errorf("plan_amend growth of a plan that was never active = %q, want %q:\n%s", line(text, "growth:"), want, text)
	}
	if line(text, "shape:") != `shape: {"tasks":3,"critical_path":1,"expected_work":12,"expected_fix":24,"expected_review":24,"verification_runs":0}` {
		t.Errorf("plan_amend shape of a plan that was never active = %q:\n%s", line(text, "shape:"), text)
	}

	// Both tools say what their answers end with.
	for _, tool := range tools {
		if (tool.Name == "plan_create" || tool.Name == "plan_amend") && !strings.Contains(tool.Description, "kept shape") {
			t.Errorf("%s's description does not say the answer carries the kept shape", tool.Name)
		}
		if tool.Name == "plan_amend" && !strings.Contains(tool.Description, "growth summary") {
			t.Errorf("plan_amend's description does not say the answer carries the growth summary")
		}
	}
}
