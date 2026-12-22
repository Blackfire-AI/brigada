package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestTaskSubmitRefusesUnknownClass: the debug submit checks its class
// against the closed class table before anything is written (§6.1
// "Checked writes"): a class outside it is the caller's mistake, a 400
// naming the bad class and the three valid ones, and no task is created.
func TestTaskSubmitRefusesUnknownClass(t *testing.T) {
	e := newEnv(t)
	before := e.count(t, "SELECT COUNT(*) FROM tasks")
	body := `{"repo_url":"https://example.invalid/classes.git","base_ref":"main","spec":"the spec","class":"nosuch"}`
	code, _, data := e.do(http.MethodPost, "/v1/tasks", "root", "", []byte(body))
	if code != http.StatusBadRequest {
		t.Fatalf("submit class nosuch = %d %s, want 400", code, data)
	}
	for _, want := range []string{`nosuch`, "implement", "review", "answer"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("refusal %s lacks %q", data, want)
		}
	}
	if after := e.count(t, "SELECT COUNT(*) FROM tasks"); after != before {
		t.Errorf("tasks = %d after the refusal, want %d", after, before)
	}
}

// TestPlanApproveAnswersUnchanged: a stop-asking approval of a plan held
// for a stored class outside the table answers, in `unchanged`, why it
// left approval_classes alone, and the client's result carries the
// lines; an approval with nothing left alone omits the field.
func TestPlanApproveAnswersUnchanged(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE projects SET settings = '{"plan_review": false, "approval_classes": ["implement"]}' WHERE id = ?`, e.project1)
	res, err := e.eng.CreatePlan(e.ctx, e.project1, "held", []engine.PlanTask{{Spec: "x", Class: "answer"}})
	if err != nil || res.State != "pending_approval" {
		t.Fatalf("create plan = %+v, %v; want it held", res, err)
	}
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", res.Tasks[0].TaskID)
	code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/plans/%d/approve", res.PlanID), "alice", "", []byte(`{"and_stop_asking":true}`))
	if code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, data)
	}
	line := "class spike is not a task class: the hold is released, approval_classes is unchanged"
	if !strings.Contains(string(data), `"unchanged":["`+line+`"]`) {
		t.Errorf("answer %s lacks unchanged %q", data, line)
	}
	got := decode[planDecisionResponse](t, data).result()
	if len(got.Unchanged) != 1 || got.Unchanged[0] != line {
		t.Errorf("client result unchanged = %q, want [%q]", got.Unchanged, line)
	}

	plain := e.awaitingPlan()
	code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/plans/%d/approve", plain), "alice", "", nil)
	if code != http.StatusOK || strings.Contains(string(data), "unchanged") {
		t.Errorf("plain approve = %d %s, want no unchanged field", code, data)
	}
}
