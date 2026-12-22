package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestPlanResultsCarryShapeAndGrowth (§6.2 "Plan shape", §6.3 "Summaries
// and invariants"): POST /v1/plans answers with the plan's kept shape as
// `shape`, and POST /v1/plans/{id}/amend with the kept shape the
// amendment leaves and a compact `growth` object — baseline, current and
// exceeded — over the client's codecs as well. exceeded is a list, empty
// when nothing is over or the setting is off, and never null; a plan that
// was never active reads a null baseline with current still filled.
func TestPlanResultsCarryShapeAndGrowth(t *testing.T) {
	e := newEnv(t)
	settings := func(s string) {
		t.Helper()
		e.exec(`UPDATE projects SET settings = ? WHERE id = ?`, s, e.project1)
	}
	settings(`{"amendment_growth_max_pct": 50}`)
	const twoTasks = `{"tasks":2,"critical_path":2,"expected_work":8,"expected_fix":16,"expected_review":16,"verification_runs":0}`
	var created struct {
		PlanID int64           `json:"plan_id"`
		Shape  json.RawMessage `json:"shape"`
	}
	var amended struct {
		Shape  json.RawMessage `json:"shape"`
		Growth json.RawMessage `json:"growth"`
	}
	create := func(token, key, body string) int64 {
		t.Helper()
		code, _, data := e.do(http.MethodPost, "/v1/plans", token, key, []byte(body))
		if code != http.StatusOK {
			t.Fatalf("create plan: %d %s", code, data)
		}
		created.PlanID, created.Shape = 0, nil
		if err := json.Unmarshal(data, &created); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		return created.PlanID
	}
	amendCall := func(plan int64, token, key, body string) {
		t.Helper()
		amended.Shape, amended.Growth = nil, nil
		path := "/v1/plans/" + strconv.FormatInt(plan, 10) + "/amend"
		code, _, data := e.do(http.MethodPost, path, token, key, []byte(body))
		if code != http.StatusOK {
			t.Fatalf("amend plan %d: %d %s", plan, code, data)
		}
		if err := json.Unmarshal(data, &amended); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
	}

	// The creation answers with the kept shape: the whole plan, the six
	// estimates unknown and so left out.
	plan := create("foreman1", "shape-1", `{"title":"the plan","tasks":[{"name":"a","spec":"a"},{"name":"b","spec":"b","deps":["a"]}]}`)
	if string(created.Shape) != twoTasks {
		t.Errorf("plan_create shape = %s, want %s", created.Shape, twoTasks)
	}
	// The amendment answers with the shape it leaves and the growth
	// against the plan's approved shape: the fourth task is over the
	// allowance of three, and the hold names the same dimension.
	amendCall(plan, "foreman1", "shape-2", `{"add":[{"name":"c","spec":"c"},{"name":"d","spec":"d"}]}`)
	if want := `{"tasks":4,"critical_path":2,"expected_work":16,"expected_fix":32,"expected_review":32,"verification_runs":0}`; string(amended.Shape) != want {
		t.Errorf("plan_amend shape = %s, want %s", amended.Shape, want)
	}
	if want := `{"baseline":{"tasks":2,"verification_runs":0},"current":{"tasks":4,"verification_runs":0},"exceeded":["tasks"]}`; string(amended.Growth) != want {
		t.Errorf("plan_amend growth = %s, want %s", amended.Growth, want)
	}
	if got := e.str(`SELECT json_extract(payload, '$.reason') FROM events WHERE kind = 'task_plan_held' AND task_id = (SELECT id FROM tasks WHERE plan_id = ? AND name = 'd')`, plan); got != "amendment_growth_max_pct task 4/3" {
		t.Errorf("d held for %q, want the tasks dimension the growth listed", got)
	}

	// The client's codecs carry the same objects.
	c := e.roleClient("foreman1")
	res, err := c.AmendPlan(e.ctx, plan, PlanAmend{Add: []PlanTask{{Name: "e", Spec: "e"}}}, "shape-3")
	if err != nil {
		t.Fatalf("client amend: %v", err)
	}
	if res.Shape.Tasks != 5 || res.Growth.Baseline == nil || res.Growth.Baseline.Tasks != 2 || res.Growth.Current.Tasks != 5 || !slices.Equal(res.Growth.Exceeded, []string{"tasks"}) {
		t.Errorf("client amend = shape %+v growth %+v, want five tasks over a baseline of two and the tasks dimension exceeded", res.Shape, res.Growth)
	}
	made, err := c.CreatePlan(e.ctx, PlanCreate{Title: "by client", Tasks: []PlanTask{{Spec: "one"}}}, "shape-4")
	if err != nil || made.Shape.Tasks != 1 || made.Shape.ExpectedWork != 4 {
		t.Errorf("client create = %+v %v, want the kept shape of one task", made.Shape, err)
	}

	// With the setting off, exceeded is an empty list — never null —
	// while baseline and current are still filled.
	settings(`{}`)
	amendCall(plan, "foreman1", "shape-5", `{"add":[{"name":"f","spec":"f"}]}`)
	if want := `{"baseline":{"tasks":2,"verification_runs":0},"current":{"tasks":6,"verification_runs":0},"exceeded":[]}`; string(amended.Growth) != want {
		t.Errorf("plan_amend growth with the setting off = %s, want %s", amended.Growth, want)
	}
	// An amendment adding no task lists nothing either.
	amendCall(plan, "foreman1", "shape-6", `{"cancel":[{"task":"f","reason":"not needed"}]}`)
	if want := `{"baseline":{"tasks":2,"verification_runs":0},"current":{"tasks":5,"verification_runs":0},"exceeded":[]}`; string(amended.Growth) != want {
		t.Errorf("plan_amend growth of a cancel-only amendment = %s, want %s", amended.Growth, want)
	}

	// A plan that was never active has no baseline: null, with current
	// still filled and exceeded empty.
	settings(`{"gate_plan": "ask", "amendment_growth_max_pct": 50}`)
	waiting := create("foreman1", "shape-7", `{"title":"awaiting","tasks":[{"name":"x","spec":"x"}]}`)
	if got := e.str(`SELECT state FROM plans WHERE id = ?`, waiting); got != "pending_approval" {
		t.Fatalf("plan %d = %s, want pending_approval", waiting, got)
	}
	amendCall(waiting, "foreman1", "shape-8", `{"add":[{"name":"y","spec":"y"},{"name":"z","spec":"z"}]}`)
	if want := `{"baseline":null,"current":{"tasks":3,"verification_runs":0},"exceeded":[]}`; string(amended.Growth) != want {
		t.Errorf("plan_amend growth of a plan that was never active = %s, want %s", amended.Growth, want)
	}
	if !strings.Contains(string(amended.Shape), `"tasks":3`) {
		t.Errorf("plan_amend shape = %s, want three tasks", amended.Shape)
	}
	if res, err = c.AmendPlan(e.ctx, waiting, PlanAmend{Add: []PlanTask{{Name: "w", Spec: "w"}}}, "shape-9"); err != nil || res.Growth.Baseline != nil ||
		res.Growth.Exceeded == nil || len(res.Growth.Exceeded) != 0 || res.Growth.Current.Tasks != 4 {
		t.Errorf("client amend of a plan that was never active = %+v %v, want a null baseline, four tasks and an empty exceeded", res.Growth, err)
	}
}
