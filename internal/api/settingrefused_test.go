package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestStatusShowsARefusedSettingWhole: the status text and its JSON carry
// the whole reason of an agent whose adapter refused a setting, with the
// reset command of this very agent and no advice about its model.
func TestStatusShowsARefusedSettingWhole(t *testing.T) {
	e := newEnv(t)
	runner, err := e.eng.Register(e.ctx, "opencode-runner", 0, []engine.AgentAdvert{{
		Adapter: "opencode", Harness: "opencode", Model: "opencode-go/glm-5.3", Family: "glm", Account: "go", Classes: []string{"implement"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.submitWork()
	g, err := e.eng.Lease(e.ctx, runner, nil, nil)
	if err != nil || g == nil {
		t.Fatalf("lease = %+v, %v", g, err)
	}
	text := "unusable setting OPENCODE_CONFIG_CONTENT: not valid JSON: " + strings.Repeat("a long explanation ", 30) + "and its end"
	if _, err := e.eng.Complete(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, engine.Completion{Error: text, ErrorKind: "setting"}); err != nil {
		t.Fatal(err)
	}
	code, _, data := e.do(http.MethodGet, "/v1/status", "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, data)
	}
	st := decode[Status](t, data)
	reason := text + "; fix it, then `brigada agents reset opencode/opencode-go/glm-5.3`"
	want := "agent opencode/opencode-go/glm-5.3 broken: " + reason
	found := false
	for _, line := range strings.Split(StatusSections(st), "\n") {
		found = found || line == want
	}
	if !found {
		t.Errorf("status text lacks the line\n%s\n%s", want, StatusSections(st))
	}
	printed, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(printed), `"reason": "`+reason+`"`) {
		t.Errorf("status JSON lacks the whole reason: %s", printed)
	}
}

// TestStatusShowsCLITooOldWhole: the status text and its JSON carry the
// whole reason of an agent whose Claude Code is older than --tools.
func TestStatusShowsCLITooOldWhole(t *testing.T) {
	e := newEnv(t)
	runner, err := e.eng.Register(e.ctx, "claude-runner", 0, []engine.AgentAdvert{{
		Adapter: "claude", Harness: "claude", Model: "opus", Family: "claude", Account: "work", Classes: []string{"implement"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.submitWork()
	g, err := e.eng.Lease(e.ctx, runner, nil, nil)
	if err != nil || g == nil {
		t.Fatalf("lease = %+v, %v", g, err)
	}
	if _, err := e.eng.Complete(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, engine.Completion{
		Error: "foreman CLI failed (cli_too_old): error: unknown option '--tools'", ErrorKind: "cli_too_old"}); err != nil {
		t.Fatal(err)
	}
	code, _, data := e.do(http.MethodGet, "/v1/status", "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, data)
	}
	st := decode[Status](t, data)
	reason := "CLI too old: Claude Code has no `--tools`, which limits a turn's tools; update it, then `brigada agents reset claude/opus`"
	if want := "agent claude/opus broken: " + reason; !strings.Contains(StatusSections(st), want) {
		t.Errorf("status text lacks %q:\n%s", want, StatusSections(st))
	}
	printed, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(printed), `"reason": "`+reason+`"`) {
		t.Errorf("status JSON lacks the whole reason: %s", printed)
	}
}
