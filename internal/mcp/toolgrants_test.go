package mcp

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

// TestServeCallPlanToolGrants: the plan tools carry a task's tool_grants
// to the store — plan_create's task, plan_amend's add and respec — and a
// pattern outside the allowlist refuses the call, named (§6.1).
func TestServeCallPlanToolGrants(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"default_check": "go test ./..."}`)
	s := start(t, e)
	grantsOf := func(name string) string {
		t.Helper()
		var grants string
		err := e.st.View(t.Context(), func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT tool_grants FROM tasks WHERE name = ?", name).Scan(&grants)
		})
		if err != nil {
			t.Fatalf("read %s's grants: %v", name, err)
		}
		return grants
	}

	call := map[string]any{
		"title": "grants",
		"tasks": []any{
			map[string]any{"name": "build", "spec": "build it", "check": "go test ./..."},
			map[string]any{"name": "ship", "spec": "ship it", "check": "go test ./...", "deps": []any{"build"},
				"tool_grants": []any{"Bash(git merge --no-commit:*)"}},
		},
	}
	a := s.call(1, "tools/call", map[string]any{"name": "plan_create", "arguments": call})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_create with grants errored: %s", text)
	}
	if got := grantsOf("ship"); got != `["Bash(git merge --no-commit:*)"]` {
		t.Errorf("created tool_grants = %q, want the merge grant", got)
	}
	if got := grantsOf("build"); got != "" {
		t.Errorf("grantless tool_grants = %q, want ''", got)
	}

	// amend-add and amend-respec carry theirs.
	amend := map[string]any{
		"plan": 1,
		"add": []any{map[string]any{"name": "extra", "spec": "extra work", "check": "go test ./...", "deps": []any{"build"},
			"tool_grants": []any{"Bash(git restore:*)"}}},
		"respec": []any{map[string]any{"task": "ship", "spec": "ship it again", "tool_grants": []any{"Bash(git cherry-pick -n:*)"}}},
	}
	a = s.call(2, "tools/call", map[string]any{"name": "plan_amend", "arguments": amend})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_amend with grants errored: %s", text)
	}
	if got := grantsOf("extra"); got != `["Bash(git restore:*)"]` {
		t.Errorf("added tool_grants = %q, want the restore grant", got)
	}
	if got := grantsOf("ship"); got != `["Bash(git cherry-pick -n:*)"]` {
		t.Errorf("respecced tool_grants = %q, want the cherry-pick grant", got)
	}

	// An old prefix spelling (issue #277) is accepted and stored as its
	// narrow form.
	legacy := map[string]any{
		"plan":   1,
		"respec": []any{map[string]any{"task": "ship", "spec": "ship it the old way", "tool_grants": []any{"Bash(git merge:*)"}}},
	}
	a = s.call(4, "tools/call", map[string]any{"name": "plan_amend", "arguments": legacy})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_amend with an old spelling errored: %s", text)
	}
	if got := grantsOf("ship"); got != `["Bash(git merge --no-commit:*)"]` {
		t.Errorf("old-spelled tool_grants = %q, want the narrow merge grant", got)
	}

	// A pattern outside the allowlist refuses the whole call, named.
	bad := map[string]any{
		"title": "bad grants",
		"tasks": []any{map[string]any{"spec": "s", "check": "go test ./...", "tool_grants": []any{"Bash(git push:*)"}}},
	}
	a = s.call(3, "tools/call", map[string]any{"name": "plan_create", "arguments": bad})
	text, isError := toolText(t, a)
	if !isError || !strings.Contains(text, "Bash(git push:*)") || !strings.Contains(text, "Bash(git cherry-pick -n:*)") {
		t.Errorf("off-allowlist pattern: isError=%v text=%q, want the refusal naming it", isError, text)
	}
}

// TestServeCallPlanIssueLines: plan_create's task, plan_amend's add and
// respec carry closes and refs to the store, a refusal names the field,
// and the tool schemas offer both as integer arrays (§6.1).
func TestServeCallPlanIssueLines(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"default_check": "go test ./..."}`)
	s := start(t, e)
	linesOf := func(name string) string {
		t.Helper()
		var got string
		err := e.st.View(t.Context(), func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT closes || refs FROM tasks WHERE name = ?", name).Scan(&got)
		})
		if err != nil {
			t.Fatalf("read %s's issue lines: %v", name, err)
		}
		return got
	}
	create := map[string]any{
		"title": "lines",
		"tasks": []any{
			map[string]any{"name": "build", "spec": "build it", "check": "go test ./...", "closes": []any{3, 4}, "refs": []any{9}},
			map[string]any{"name": "ship", "spec": "ship it", "check": "go test ./...", "deps": []any{"build"}},
		},
	}
	a := s.call(1, "tools/call", map[string]any{"name": "plan_create", "arguments": create})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_create with issue lines errored: %s", text)
	}
	if got := linesOf("build"); got != "[3,4][9]" {
		t.Errorf("created closes/refs = %q, want [3,4][9]", got)
	}
	if got := linesOf("ship"); got != "[][]" {
		t.Errorf("task without lines = %q, want [][]", got)
	}
	amend := map[string]any{
		"plan":   1,
		"add":    []any{map[string]any{"name": "extra", "spec": "extra", "check": "go test ./...", "deps": []any{"build"}, "refs": []any{5}}},
		"respec": []any{map[string]any{"task": "ship", "spec": "ship again", "closes": []any{8}}},
	}
	a = s.call(2, "tools/call", map[string]any{"name": "plan_amend", "arguments": amend})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_amend with issue lines errored: %s", text)
	}
	if got := linesOf("extra"); got != "[][5]" {
		t.Errorf("added closes/refs = %q, want [][5]", got)
	}
	if got := linesOf("ship"); got != "[8][]" {
		t.Errorf("respecced closes/refs = %q, want [8][]", got)
	}

	refuse := func(id int, tool string, args map[string]any, want string) {
		t.Helper()
		text, isError := toolText(t, s.call(id, "tools/call", map[string]any{"name": tool, "arguments": args}))
		if !isError || !strings.Contains(text, want) {
			t.Errorf("%s: isError=%v text=%q, want the refusal naming %q", tool, isError, text, want)
		}
	}
	task := func(extra map[string]any) []any {
		m := map[string]any{"spec": "s", "check": "go test ./..."}
		for k, v := range extra {
			m[k] = v
		}
		return []any{m}
	}
	refuse(3, "plan_create", map[string]any{"title": "x", "tasks": task(map[string]any{"closes": []any{0}})}, "closes: 0 is not a positive integer")
	refuse(4, "plan_create", map[string]any{"title": "x", "tasks": task(map[string]any{"refs": []any{-2}})}, "refs: -2 is not a positive integer")
	refuse(5, "plan_create", map[string]any{"title": "x", "tasks": task(map[string]any{"closes": []any{6}, "refs": []any{6}})}, "refs: issue 6 is also in closes")
	refuse(6, "plan_create", map[string]any{"title": "x", "tasks": task(map[string]any{"closes": []any{1, 2, 3, 4, 5, 6}, "refs": []any{7, 8, 9, 10, 11}})}, "closes and refs: 11 numbers")
	refuse(7, "plan_amend", map[string]any{"plan": 1, "add": task(map[string]any{"closes": []any{0}})}, "closes: 0 is not a positive integer")
	refuse(8, "plan_amend", map[string]any{"plan": 1, "respec": []any{map[string]any{"task": "ship", "spec": "s", "refs": []any{8}}}}, "refs: issue 8 is also in closes")

	// The tool schemas carry both fields as integer arrays.
	for _, tool := range tools {
		if tool.Name != "plan_create" && tool.Name != "plan_amend" {
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{`"closes":{`, `"refs":{`} {
			if !strings.Contains(string(raw), f) {
				t.Errorf("%s schema lacks %s", tool.Name, f)
			}
		}
		if !strings.Contains(string(raw), `"items":{"minimum":1,"type":"integer"}`) {
			t.Errorf("%s schema lacks the integer items of closes/refs", tool.Name)
		}
	}
}
