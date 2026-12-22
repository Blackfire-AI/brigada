package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/version"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestStatusToolVersionWithoutBuildLine covers the status tool's engine
// line: the first line carries the version exactly as the
// CLI's does — including "(version not reported)" for an engine that
// sends none — but the another-build line never appears, since the
// foreman cannot stop an engine. Driven over a canned status answer so
// the engine can pose as another build without a second binary.
func TestStatusToolVersionWithoutBuildLine(t *testing.T) {
	call := func(t *testing.T, s *Server) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"name": "status", "arguments": map[string]any{}})
		line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": json.RawMessage(raw)})
		resp := s.handleLine(context.Background(), line)
		b, _ := json.Marshal(resp)
		var out struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool `json:"isError"`
			}
			Error *rpcError
		}
		if err := json.Unmarshal(b, &out); err != nil || out.Error != nil || len(out.Result.Content) != 1 {
			t.Fatalf("status tool answered %s", b)
		}
		if out.Result.IsError {
			t.Fatalf("status tool errored: %s", out.Result.Content[0].Text)
		}
		return out.Result.Content[0].Text
	}
	for _, tc := range []struct {
		name        string
		version     string
		wantVersion string
	}{
		{"another build", "1.4.1", "(1.4.1)"},
		{"no version reported", "", "(version not reported)"},
		{"same build", version.String(), "(" + version.String() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := api.Status{Pid: 42, Jobs: map[string]int{}}
			st.EngineVersion = tc.version
			// A mismatching connected runner in the status still adds no
			// extra line and no runner mention to the status tool.
			st.RunnerVersions = []engine.RunnerVersion{{Name: "mismatching-runner-name", Version: "runner-other-build"}}
			body, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			client := api.NewClientWithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})}, "secret")
			text := call(t, &Server{Client: client})
			first := strings.SplitN(text, "\n", 2)[0]
			if !strings.HasPrefix(first, "engine pid ") || !strings.HasSuffix(first, tc.wantVersion) {
				t.Errorf("first line = %q, want it to end with %s", first, tc.wantVersion)
			}
			if strings.Contains(text, "another build") || strings.Contains(text, "brigada stop --engine") || strings.Contains(text, "report its version") {
				t.Errorf("the status tool prints the another-build line:\n%s", text)
			}
			if strings.Contains(text, "mismatching-runner-name") || strings.Contains(text, "runner-other-build") || strings.Contains(text, "start your own runner") {
				t.Errorf("the status tool names a runner's build mismatch:\n%s", text)
			}
		})
	}
}

// TestStatusToolPlanScopeOmitsVersions pins that plan-scoped status on the
// MCP tool leaves engine_version and runner_versions out of the JSON answer
// and prints no version note in the plan summary, while the unscoped answer
// still reports engine_version. The plan summary carries the plan's
// remaining shape — plan_scope.shape in the JSON, the label and shape lines
// in the text — and the unscoped answer carries none.
func TestStatusToolPlanScopeOmitsVersions(t *testing.T) {
	e := newEnv(t)
	err := e.st.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'fix the frobnicator', 'active', ?, ?)`, seedTS, seedTS)
		return err
	})
	if err != nil {
		t.Fatalf("seed the plan: %v", err)
	}
	s := startClient(t, e)

	a := s.call(1, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{"plan": 1, "json": true}})
	raw, isErr := toolText(t, a)
	if isErr {
		t.Fatalf("plan status json errored: %s", raw)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("plan status json: %v", err)
	}
	if _, ok := fields["plan_scope"]; !ok {
		t.Errorf("plan status json lacks plan_scope: %s", raw)
	}
	// The remaining shape rides as plan_scope.shape (§6.2 "Plan shape"):
	// the twelve keys in the design's order, the six estimates at 0, for
	// a scope with no task sums to 0 everywhere — a known sum, never an
	// unknown (§6.2 "Historical estimate ranges").
	var scope struct {
		Shape json.RawMessage `json:"shape"`
	}
	if err := json.Unmarshal(fields["plan_scope"], &scope); err != nil || len(scope.Shape) == 0 {
		t.Errorf("plan status json carries no plan_scope.shape: %v: %s", err, raw)
	}
	if want := compactJSON(t, scope.Shape); want != `{"tasks":0,"critical_path":0,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":0,`+
		`"est_tokens_low":0,"est_tokens_high":0,"est_usd_low":0,"est_usd_high":0,"est_wall_seconds_low":0,"est_wall_seconds_high":0}` {
		t.Errorf("plan status json plan_scope.shape = %s, want %s", scope.Shape, want)
	}
	for _, key := range []string{"engine_version", "runner_versions"} {
		if _, ok := fields[key]; ok {
			t.Errorf("plan status json carries %s: %s", key, raw)
		}
	}

	a = s.call(2, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{"plan": 1}})
	text, isErr := toolText(t, a)
	if isErr {
		t.Fatalf("plan status errored: %s", text)
	}
	for _, unwanted := range []string{"engine pid", "version not reported", version.String(), "another build", "report its version"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("plan status text contains %q:\n%s", unwanted, text)
		}
	}
	// The same shape as text: the label line and the shape line after the
	// spend line, as `brigada status --plan` prints them — the ranges of
	// no task as 0..0, not insufficient_history.
	block := "spend: 0 tokens, $0.00\nremaining shape (tasks not done, cancelled or retired):\n" +
		"shape: tasks 0; critical_path 0; expected_work 0; expected_fix 0; expected_review 0; verification_runs 0; " +
		"est_tokens 0..0; est_usd 0..0; est_wall_seconds 0..0"
	if !strings.Contains(text, block) {
		t.Errorf("plan status text lacks the remaining shape after the spend:\n%s", text)
	}

	a = s.call(3, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{"json": true}})
	unscoped, isErr := toolText(t, a)
	if isErr {
		t.Fatalf("unscoped status json errored: %s", unscoped)
	}
	var globalFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(unscoped), &globalFields); err != nil {
		t.Fatalf("unscoped status json: %v", err)
	}
	if _, ok := globalFields["engine_version"]; !ok {
		t.Errorf("unscoped status json omits engine_version: %s", unscoped)
	}
	if _, ok := globalFields["plan_scope"]; ok {
		t.Errorf("unscoped status json carries plan_scope: %s", unscoped)
	}

	a = s.call(4, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{}})
	globalText, isErr := toolText(t, a)
	if isErr {
		t.Fatalf("unscoped status errored: %s", globalText)
	}
	if strings.Contains(globalText, "shape:") || strings.Contains(globalText, "remaining shape") {
		t.Errorf("unscoped status text prints a shape:\n%s", globalText)
	}
}
