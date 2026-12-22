package mcp

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

// TestServeCallPlanCommitLines: plan_create and plan_amend carry
// commit_lines to the store, respec [] clears them, a refusal names the
// field, and both tool schemas offer it (§6.1).
func TestServeCallPlanCommitLines(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	setProjectDefault(t, e, `{"default_check": "go test ./..."}`)
	s := start(t, e)
	linesOf := func(name string) string {
		t.Helper()
		var got string
		err := e.st.View(t.Context(), func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT commit_lines FROM tasks WHERE name = ?", name).Scan(&got)
		})
		if err != nil {
			t.Fatalf("read %s's commit_lines: %v", name, err)
		}
		return got
	}
	call := func(id int, tool string, args map[string]any) (string, bool) {
		t.Helper()
		return toolText(t, s.call(id, "tools/call", map[string]any{"name": tool, "arguments": args}))
	}
	task := func(name string, deps []any, lines ...any) map[string]any {
		return map[string]any{"name": name, "spec": "s", "check": "go test ./...", "deps": deps, "commit_lines": lines}
	}
	if text, isError := call(1, "plan_create", map[string]any{"title": "x", "tasks": []any{
		task("build", nil), task("ship", []any{"build"}, "Refs o/r#6"),
	}}); isError {
		t.Fatalf("plan_create: %s", text)
	}
	if got := linesOf("ship"); got != `["Refs o/r#6"]` {
		t.Errorf("created = %q", got)
	}
	if text, isError := call(2, "plan_amend", map[string]any{"plan": 1,
		"add":    []any{task("extra", []any{"build"}, "a")},
		"respec": []any{map[string]any{"task": "ship", "spec": "again"}},
	}); isError {
		t.Fatalf("plan_amend: %s", text)
	}
	if got := linesOf("extra") + linesOf("ship"); got != `["a"]["Refs o/r#6"]` {
		t.Errorf("added and kept = %q", got)
	}
	if text, isError := call(3, "plan_amend", map[string]any{"plan": 1,
		"respec": []any{map[string]any{"task": "ship", "spec": "s", "commit_lines": []any{}}},
	}); isError {
		t.Fatalf("plan_amend clear: %s", text)
	}
	if got := linesOf("ship"); got != "[]" {
		t.Errorf("cleared = %q", got)
	}
	for i, c := range []struct {
		lines []any
		want  string
	}{
		{[]any{""}, "commit_lines: line 1 is empty"},
		{[]any{"a\nb"}, "commit_lines: line 1 holds a newline"},
		{[]any{strings.Repeat("x", 201)}, "commit_lines: line 1 is 201 bytes"},
		{[]any{"1", "2", "3", "4", "5", "6"}, "commit_lines: 6 lines"},
	} {
		for j, args := range []struct {
			tool string
			args map[string]any
		}{
			{"plan_create", map[string]any{"title": "x", "tasks": []any{task("bad", nil, c.lines...)}}},
			{"plan_amend", map[string]any{"plan": 1, "add": []any{task("bad", nil, c.lines...)}}},
			{"plan_amend", map[string]any{"plan": 1, "respec": []any{map[string]any{"task": "ship", "spec": "s", "commit_lines": c.lines}}}},
		} {
			if text, isError := call(10+i*3+j, args.tool, args.args); !isError || !strings.Contains(text, c.want) {
				t.Errorf("%s: isError=%v text=%q, want %q", args.tool, isError, text, c.want)
			}
		}
	}
	for _, tool := range tools {
		if tool.Name != "plan_create" && tool.Name != "plan_amend" {
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"commit_lines":{`) {
			t.Errorf("%s schema lacks commit_lines", tool.Name)
		}
	}
}
