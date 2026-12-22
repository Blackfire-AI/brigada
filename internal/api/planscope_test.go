package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
)

// TestStatusAndHistoryPlanScope covers the plan parameter of
// /v1/status and /v1/history (§10, §9): the plan's own status and
// timeline, a 404 for an unknown plan and a 400 for a malformed one.
func TestStatusAndHistoryPlanScope(t *testing.T) {
	e := newEnv(t)
	e.submitWork()
	e.exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
		VALUES ('plan_done', ?, NULL, NULL, ?, ?)`, e.project1, fmt.Sprintf(`{"plan":%d}`, e.plan), seedTS)

	code, _, data := e.do(http.MethodGet, fmt.Sprintf("/v1/status?plan=%d", e.plan), "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("plan status: %d %s", code, data)
	}
	st := decode[Status](t, data)
	if len(st.Plans) != 1 || st.Plans[0].ID != e.plan || st.PlanScope == nil || st.PlanScope.PlanID != e.plan {
		t.Errorf("plan status = %+v", st)
	}
	if len(st.Jobs) != 0 || len(st.Skills) != 0 {
		t.Errorf("global sections in the plan status: %+v", st)
	}
	// The remaining shape rides as plan_scope.shape (§6.2 "Plan shape"):
	// the twelve keys in the design's order, an unknown estimate absent,
	// never zero.
	var scoped struct {
		PlanScope *struct {
			Shape json.RawMessage `json:"shape"`
		} `json:"plan_scope"`
	}
	if err := json.Unmarshal(data, &scoped); err != nil || scoped.PlanScope == nil || len(scoped.PlanScope.Shape) == 0 {
		t.Fatalf("plan status carries no plan_scope.shape: %v\n%s", err, data)
	}
	if want := `{"tasks":1,"critical_path":1,"expected_work":4,"expected_fix":8,"expected_review":8,"verification_runs":0}`; string(scoped.PlanScope.Shape) != want {
		t.Errorf("plan_scope.shape = %s, want %s", scoped.PlanScope.Shape, want)
	}
	if code, _, _ := e.do(http.MethodGet, "/v1/status?plan=9999", "alice", "", nil); code != http.StatusNotFound {
		t.Errorf("unknown plan status: %d, want 404", code)
	}
	if code, _, _ := e.do(http.MethodGet, "/v1/status?plan=x", "alice", "", nil); code != http.StatusBadRequest {
		t.Errorf("malformed plan: %d, want 400", code)
	}

	code, _, data = e.do(http.MethodGet, fmt.Sprintf("/v1/history?plan=%d", e.plan), "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("plan history: %d %s", code, data)
	}
	page := decode[history.Page](t, data)
	var done bool
	for _, it := range page.Items {
		done = done || it.Kind == "plan_done"
	}
	if !done || len(page.Items) < 2 {
		t.Errorf("plan history = %+v", page.Items)
	}
	if code, _, _ := e.do(http.MethodGet, "/v1/history?plan=x", "alice", "", nil); code != http.StatusBadRequest {
		t.Errorf("malformed history plan: %d, want 400", code)
	}
}

// TestPlanStatusSections renders the compact summary: counts, blockers,
// land head, spend, the remaining shape, and recent transitions, with
// none of the global sections.
func TestPlanStatusSections(t *testing.T) {
	tokensLow, tokensHigh := int64(1200), int64(5400)
	wallLow, wallHigh := float64(300), float64(900)
	st := Status{
		Jobs: map[string]int{"queued": 3},
		Plans: []engine.StatusPlan{{ID: 7, State: "active", Title: "ship it", Tasks: []engine.StatusTask{
			{ID: 1, State: "done", Class: "implement", Landed: true, LandedCommit: "abc1234"},
			{ID: 2, State: "needs_foreman", LandReady: "held by rule land_ready: no"},
			{ID: 3, State: "needs_foreman"},
		}}},
		NeedsYou: []engine.NeedsYouItem{{Kind: "task", ID: 2, State: "needs_foreman", Reason: "which API?"}},
		Skills:   []engine.StatusSkill{{Name: "cli-flag"}},
		PlanScope: &engine.PlanScope{PlanID: 7, Tokens: 1200, CostUSD: 0.5, LandHead: "abc1234",
			Shape: engine.PlanShape{Tasks: 3, CriticalPath: 2, ExpectedWork: 18, ExpectedFix: 36, ExpectedReview: 36, VerificationRuns: 1,
				EstTokensLow: &tokensLow, EstTokensHigh: &tokensHigh, EstWallSecondsLow: &wallLow, EstWallSecondsHigh: &wallHigh},
			Recent: []history.Item{{Type: history.TypeEvent, Kind: "plan_done", CreatedAt: "2026-11-09T10:00:00Z"}}},
	}
	out := PlanStatusSections(st, time.Now())
	for _, want := range []string{"plan #7 active ship it", "tasks (3): done 1, needs_foreman 2", "task #2 needs_foreman: which API?",
		"gate: task #2 held by rule land_ready: no", "land head: abc1234", "spend: 1200 tokens, $0.50", "recent:"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
	// The remaining shape (§6.2 "Plan shape"): its label line and the
	// shape line, right after the spend line, once.
	block := "spend: 1200 tokens, $0.50\nremaining shape (tasks not done, cancelled or retired):\n" +
		"shape: tasks 3; critical_path 2; expected_work 18; expected_fix 36; expected_review 36; verification_runs 1; " +
		"est_tokens 1200..5400; est_usd insufficient_history; est_wall_seconds 300..900"
	if !strings.Contains(out, block) {
		t.Errorf("summary lacks the remaining shape after the spend:\n%s", out)
	}
	if n := strings.Count(out, "\nshape: "); n != 1 {
		t.Errorf("summary prints %d shape lines, want 1:\n%s", n, out)
	}
	for _, unwanted := range []string{"jobs:", "cli-flag", "foreman report"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("summary holds the global %q:\n%s", unwanted, out)
		}
	}
	// The unscoped sections print no shape, whatever the status carries.
	if global := StatusSections(st); strings.Contains(global, "shape:") || strings.Contains(global, "remaining shape") {
		t.Errorf("the unscoped sections print a shape:\n%s", global)
	}
}

// TestStatusPlanScopeOmitsVersions pins that GET /v1/status?plan=N omits
// engine_version and runner_versions from the wire answer while the
// unscoped status reports both.
func TestStatusPlanScopeOmitsVersions(t *testing.T) {
	e := newEnv(t)
	e.submitWork()
	h := e.api.Handler()
	registerRunnerVersion(t, h, "r1", e.secrets["r1"], strPtr("9.9.9-runner"))

	code, raw := versionRequest(t, h, http.MethodGet, "/v1/status", e.secrets["alice"], nil, "")
	if code != http.StatusOK {
		t.Fatalf("unscoped status: %d %s", code, raw)
	}
	var global map[string]any
	if err := json.Unmarshal(raw, &global); err != nil {
		t.Fatal(err)
	}
	if v, ok := global["engine_version"].(string); !ok || v == "" {
		t.Fatalf("unscoped engine_version = %v, want a non-empty version", global["engine_version"])
	}
	if list, ok := global["runner_versions"].([]any); !ok || len(list) == 0 {
		t.Fatalf("unscoped runner_versions = %v, want one connected runner", global["runner_versions"])
	}

	code, raw = versionRequest(t, h, http.MethodGet, fmt.Sprintf("/v1/status?plan=%d", e.plan), e.secrets["alice"], nil, "")
	if code != http.StatusOK {
		t.Fatalf("plan status: %d %s", code, raw)
	}
	var scoped map[string]any
	if err := json.Unmarshal(raw, &scoped); err != nil {
		t.Fatal(err)
	}
	if _, ok := scoped["plan_scope"]; !ok {
		t.Errorf("plan status lacks plan_scope: %s", raw)
	}
	for _, key := range []string{"engine_version", "runner_versions"} {
		if _, ok := scoped[key]; ok {
			t.Errorf("plan status carries %s: %s", key, raw)
		}
	}
	st := decode[Status](t, raw)
	if st.EngineVersion != "" || len(st.RunnerVersions) != 0 {
		t.Errorf("decoded plan status versions = %q / %+v, want both empty", st.EngineVersion, st.RunnerVersions)
	}
}
