package mcp

import (
	"strings"
	"testing"
)

// TestServeCallPlanCreateRequireIssue: with the project's require_issue
// on, plan_create answers a task naming no issue with the refusal as a
// tool error, at once (a 400, which the bridge never retries), and the
// tool's description says what the setting asks (§6.1).
func TestServeCallPlanCreateRequireIssue(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"default_check": "go test ./...", "require_issue": true}`)
	s := start(t, e)
	text, isError := toolText(t, s.call(1, "tools/call", map[string]any{"name": "plan_create", "arguments": map[string]any{
		"title": "x", "tasks": []any{map[string]any{"name": "fix", "spec": "s", "check": "go test ./..."}},
	}}))
	if !isError || !strings.Contains(text, `task 1 "fix": require_issue is on for this project: an implement task names its change's issue`) {
		t.Errorf("plan_create = %v %s", isError, text)
	}
	var desc string
	for _, tl := range tools {
		if tl.Name == "plan_create" {
			desc = tl.Description
		}
	}
	for _, want := range []string{"require_issue is on", "'Refs <owner>/<repo>#<n>'", "review and answer tasks are exempt", "Never invent a number"} {
		if !strings.Contains(desc, want) {
			t.Errorf("plan_create's description lacks %q", want)
		}
	}
}

// TestServeCallPlanAmendRequireIssue: plan_amend answers an added task
// naming no issue, and a respec that clears the lists, with the refusal
// as a tool error, and its description says what the setting asks (§6.1).
func TestServeCallPlanAmendRequireIssue(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"default_check": "go test ./..."}`)
	s := start(t, e)
	task := func(name string, more map[string]any) map[string]any {
		m := map[string]any{"name": name, "spec": "s", "check": "go test ./..."}
		for k, v := range more {
			m[k] = v
		}
		return m
	}
	if text, isError := toolText(t, s.call(1, "tools/call", map[string]any{"name": "plan_create", "arguments": map[string]any{
		"title": "x", "tasks": []any{task("build", nil), task("ship", map[string]any{"deps": []any{"build"}, "refs": []any{7}})},
	}})); isError {
		t.Fatalf("plan_create: %s", text)
	}
	setProjectDefault(t, e, `{"default_check": "go test ./...", "require_issue": true}`)
	for i, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"plan": 1, "add": []any{task("fix", nil)}}, `task 1 "fix": require_issue is on for this project: an implement task names its change's issue`},
		{map[string]any{"plan": 1, "respec": []any{map[string]any{"task": "ship", "spec": "s", "refs": []any{}}}}, `"ship": require_issue is on for this project: an implement task names its change's issue`},
	} {
		text, isError := toolText(t, s.call(2+i, "tools/call", map[string]any{"name": "plan_amend", "arguments": c.args}))
		if !isError || !strings.Contains(text, c.want) {
			t.Errorf("plan_amend = %v %s, want %q", isError, text, c.want)
		}
	}
	// A respec that replaces none of the three lists is not checked.
	if text, isError := toolText(t, s.call(4, "tools/call", map[string]any{"name": "plan_amend", "arguments": map[string]any{
		"plan": 1, "respec": []any{map[string]any{"task": "ship", "spec": "s again"}}}})); isError {
		t.Errorf("plan_amend of the spec alone: %s", text)
	}
	var desc string
	for _, tl := range tools {
		if tl.Name == "plan_amend" {
			desc = tl.Description
		}
	}
	for _, want := range []string{"require_issue is on", "'Refs <owner>/<repo>#<n>'", "replaces refs, closes or commit_lines", "review and answer tasks are exempt", "Never invent a number"} {
		if !strings.Contains(desc, want) {
			t.Errorf("plan_amend's description lacks %q", want)
		}
	}
}
