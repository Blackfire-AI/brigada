package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The five decisions the user makes — a plan's yes or no, a landing's yes
// or no, a push's yes — are role-checked calls: a client token (and the
// admin's) makes them, a foreman token is refused.

// decisionAct is one decision endpoint, with its seed and its check that the
// act ran.
type decisionAct struct {
	name   string
	path   func(e *env) string
	fields string
	seed   func(e *env)
	ran    func(e *env) bool
}

func (e *env) awaitingPlan() int64 {
	e.t.Helper()
	e.exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at) VALUES (?, 'to approve', 'pending_approval', ?, ?)`, e.project1, seedTS, seedTS)
	id := int64(e.count(e.t, "SELECT MAX(id) FROM plans"))
	e.exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
		VALUES (?, 'its task', 'spec', 'go test ./...', 'implement', 'pending', 'main', '{}', ?, ?)`, id, seedTS, seedTS)
	return id
}

// TestPlanApproveAnswersUnchangedGrowth: a stop-asking approval of an
// active plan whose amendment a growth hold holds answers, in
// `unchanged`, the line saying why amendment_growth_max_pct was left
// alone, with no `settings_changed` — the line the CLI and the
// coordinator's plan_approve both show, carried whole by the API (§6.3).
func TestPlanApproveAnswersUnchangedGrowth(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE projects SET settings = '{"amendment_growth_max_pct": 50}' WHERE id = ?`, e.project1)
	res, err := e.eng.CreatePlan(e.ctx, e.project1, "grow", []engine.PlanTask{{Spec: "x", Class: "answer"}})
	if err != nil || res.State != "active" {
		t.Fatalf("create plan = %+v, %v; want it active with its baseline", res, err)
	}
	am, err := e.eng.AmendPlan(e.ctx, e.project1, res.PlanID, engine.PlanAmendment{Add: []engine.PlanTask{{Spec: "y", Class: "answer"}}})
	if err != nil || len(am.Held) != 1 {
		t.Fatalf("amend plan = %+v, %v; want the added task held for growth", am, err)
	}
	code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/plans/%d/approve", res.PlanID), "alice", "", []byte(`{"and_stop_asking":true}`))
	if code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, data)
	}
	line := "amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance"
	if !strings.Contains(string(data), `"unchanged":["`+line+`"]`) || strings.Contains(string(data), "settings_changed") {
		t.Errorf("answer %s lacks unchanged %q alone", data, line)
	}
	got := decode[planDecisionResponse](t, data).result()
	if len(got.Unchanged) != 1 || got.Unchanged[0] != line || len(got.Settings) != 0 {
		t.Errorf("client result = unchanged %q settings %q, want [%q] and none", got.Unchanged, got.Settings, line)
	}
}

func decisionActs() []decisionAct {
	var plan int64
	return []decisionAct{
		{
			name: "plan approve",
			seed: func(e *env) { plan = e.awaitingPlan() },
			path: func(e *env) string { return fmt.Sprintf("/v1/plans/%d/approve", plan) },
			ran:  func(e *env) bool { return e.str("SELECT state FROM plans WHERE id = ?", plan) == "active" },
		},
		{
			name: "plan reject",
			seed: func(e *env) { plan = e.awaitingPlan() },
			path: func(e *env) string { return fmt.Sprintf("/v1/plans/%d/reject", plan) },
			ran:  func(e *env) bool { return e.str("SELECT state FROM plans WHERE id = ?", plan) == "cancelled" },
		},
		{
			name: "land approve",
			seed: func(e *env) { e.seedLandHold() },
			path: func(e *env) string { return fmt.Sprintf("/v1/tasks/%d/land/approve", e.task) },
			ran: func(e *env) bool {
				return e.count(e.t, "SELECT COUNT(*) FROM land_holds WHERE state = 'held'") == 0 &&
					e.count(e.t, "SELECT COUNT(*) FROM land_holds WHERE state = 'rejected'") == 0
			},
		},
		{
			name: "land reject",
			seed: func(e *env) { e.seedLandHold() },
			path: func(e *env) string { return fmt.Sprintf("/v1/tasks/%d/land/reject", e.task) },
			ran: func(e *env) bool {
				return e.str("SELECT state FROM land_holds WHERE task_id = ?", e.task) == "rejected"
			},
		},
		{
			name: "push approve",
			seed: func(e *env) {
				e.exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
					VALUES (?, ?, 'main', 'abc123', 'waiting', ?)`, e.task, e.project1, seedTS)
			},
			path:   func(e *env) string { return "/v1/push/approve" },
			fields: `{"repo_url":"https://example.invalid/one.git"}`,
			ran: func(e *env) bool {
				return e.count(e.t, fmt.Sprintf("SELECT COUNT(*) FROM jobs WHERE task_id = %d AND kind = 'land' AND status = 'queued'", e.task)) == 1
			},
		},
	}
}

// TestDecisionsAreRoleChecked: for every decision, a foreman token is
// refused and the act does not run; a client token makes it in one call.
func TestDecisionsAreRoleChecked(t *testing.T) {
	for _, act := range decisionActs() {
		t.Run(act.name, func(t *testing.T) {
			e := newEnv(t)
			act.seed(e)
			path := act.path(e)
			var body []byte
			if act.fields != "" {
				body = []byte(act.fields)
			}

			code, _, data := e.do(http.MethodPost, path, "foreman1", "", body)
			if code != http.StatusForbidden {
				t.Fatalf("foreman = %d %s, want 403", code, data)
			}
			if act.ran(e) {
				t.Fatal("the act ran for a foreman token")
			}

			code, _, data = e.do(http.MethodPost, path, "alice", "", body)
			if code != http.StatusOK {
				t.Fatalf("client = %d %s, want 200", code, data)
			}
			if !act.ran(e) {
				t.Error("the act did not run for a client token")
			}
		})
	}
}
