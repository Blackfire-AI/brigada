package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestForemanMutationNeedsNoHoldGuard: a foreman
// mutation is authorised by the foreman token alone — no hold, no fence
// header — and the interactive hold's routes are gone.
func TestForemanMutationNeedsNoHoldGuard(t *testing.T) {
	e := newEnv(t)
	var holds int
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM attach_holds WHERE state = 'live'").Scan(&holds)
	}); err != nil || holds != 0 {
		t.Fatalf("live holds = %d (%v), want none", holds, err)
	}
	body := `{"title":"no hold","tasks":[{"spec":"the spec"}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "no-hold-plan", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("foreman creates a plan without a hold: %d %s", code, data)
	}
	if res := decode[planCreateBody](t, data); res.Answer != "created" || res.PlanID == 0 {
		t.Fatalf("plan create = %+v, want created", res)
	}
	for _, path := range []string{"/v1/foreman/hold/acquire", "/v1/foreman/hold/yield", "/v1/foreman/decision-note"} {
		if code, _, _ := e.do(http.MethodPost, path, "foreman1", "", []byte(`{}`)); code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404: the route is retired", path, code)
		}
	}
}

// TestPlanCreateEndpoint covers /v1/plans (§6.2, §12.1): the foreman
// creates a plan in its own project without naming it, a repo URL that
// names another project is a 403, a client or admin must name the
// project's repo URL, and an idempotent repeat returns the first
// result.
func TestPlanCreateEndpoint(t *testing.T) {
	e := newEnv(t)

	// The role check: a runner token may not create plans.
	if code, _, _ := e.do(http.MethodPost, "/v1/plans", "r1", "", []byte(`{}`)); code != http.StatusForbidden {
		t.Fatalf("runner creates a plan: %d, want 403", code)
	}

	// The foreman creates in its own project, naming no repo (§12.1:
	// a foreman token's project is the only one it may plan in).
	// The task's check is the project's default, so the plan gate passes it.
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE projects SET settings = '{"default_check": "go test ./..."}' WHERE id = ?`, e.project1)
		return err
	}); err != nil {
		t.Fatalf("set the default check: %v", err)
	}
	body := `{"title":"the plan","tasks":[{"title":"t","spec":"the spec","check":"go test ./...","tier":"heavy","effort":"max"}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "plan-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("foreman creates a plan: %d %s", code, data)
	}
	res := decode[planCreateBody](t, data)
	if res.Answer != "created" || res.PlanID == 0 || res.TaskID == 0 || res.JobID == 0 {
		t.Fatalf("plan create = %+v, want created with plan, task and job", res)
	}
	planInProject(t, e, res.PlanID, e.project1)
	code, _, data = e.do(http.MethodGet, "/v1/tasks/"+strconv.FormatInt(res.TaskID, 10), "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("read task: %d %s", code, data)
	}
	taskInfo := decode[engine.TaskInfo](t, data)
	if taskInfo.Tier != "heavy" || taskInfo.EffectiveTier != "heavy" || taskInfo.Effort != "max" {
		t.Errorf("round trip = %+v", taskInfo)
	}

	// A repo URL that names another project is a mismatch: 403, the
	// foreman's scope named.
	other := `{"repo_url":"https://example.invalid/two.git","title":"x","tasks":[{"spec":"s"}]}`
	if code, _, data = e.do(http.MethodPost, "/v1/plans", "foreman1", "", []byte(other)); code != http.StatusForbidden {
		t.Fatalf("foreman plans another project: %d %s, want 403", code, data)
	}
	if err := decode[errBody](t, data); err.Code != codeForbidden {
		t.Errorf("scope error code = %q, want %q", err.Code, codeForbidden)
	}
	// A repo no project carries is a mismatch the same way.
	unknown := `{"repo_url":"https://example.invalid/nope.git","title":"x","tasks":[{"spec":"s"}]}`
	if code, _, _ = e.do(http.MethodPost, "/v1/plans", "foreman1", "", []byte(unknown)); code != http.StatusForbidden {
		t.Errorf("foreman plans an unknown repo: %d, want 403", code)
	}

	// A client must name the project's repo URL (§12.1).
	if code, _, data = e.do(http.MethodPost, "/v1/plans", "alice", "", []byte(body)); code != http.StatusBadRequest {
		t.Fatalf("client creates without a repo: %d %s, want 400", code, data)
	}
	if code, _, data = e.do(http.MethodPost, "/v1/plans", "alice", "", []byte(unknown)); code != http.StatusNotFound {
		t.Fatalf("client names an unknown repo: %d %s, want 404", code, data)
	}
	named := `{"repo_url":"https://example.invalid/one.git","title":"by client","tasks":[{"spec":"s"}]}`
	if code, _, data = e.do(http.MethodPost, "/v1/plans", "alice", "", []byte(named)); code != http.StatusOK {
		t.Fatalf("client creates a plan: %d %s", code, data)
	}
	clientRes := decode[planCreateBody](t, data)
	planInProject(t, e, clientRes.PlanID, e.project1)

	// An idempotent repeat returns the first result, plan and all.
	code, _, repeat := e.do(http.MethodPost, "/v1/plans", "foreman1", "plan-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("idempotent repeat: %d %s, want 200", code, repeat)
	}
	if rep := decode[planCreateBody](t, repeat); rep != res {
		t.Errorf("repeat = %+v, want the first answer %+v", rep, res)
	}
	// One seeded plan, the foreman's and the client's — no more.
	if got := planCount(t, e); got != 3 {
		t.Errorf("plans after the repeat = %d, want 3: the repeat created nothing", got)
	}
	// The same key with another body is a 409 (§12.1).
	if code, _, _ = e.do(http.MethodPost, "/v1/plans", "foreman1", "plan-1", []byte(named)); code != http.StatusConflict {
		t.Errorf("same key, another body: %d, want 409", code)
	}

	// The engine's refusals ride as 400s naming the rule (§12.1).
	for name, bad := range map[string]string{
		"no title":   `{"tasks":[{"spec":"s"}]}`,
		"no tasks":   `{"title":"x","tasks":[]}`,
		"a cycle":    `{"title":"x","tasks":[{"name":"a","spec":"one","deps":["b"]},{"name":"b","spec":"two","deps":["a"]}]}`,
		"outside":    `{"title":"x","tasks":[{"name":"a","spec":"one","deps":["zzz"]}]}`,
		"no spec":    `{"title":"x","tasks":[{"title":"t"}]}`,
		"bad tier":   `{"title":"x","tasks":[{"spec":"s","tier":"big"}]}`,
		"bad effort": `{"title":"x","tasks":[{"spec":"s","effort":"ultra"}]}`,
		"bad encode": `{"title":42}`,
	} {
		if code, _, data = e.do(http.MethodPost, "/v1/plans", "foreman1", "", []byte(bad)); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s, want 400", name, code, data)
		}
	}
	if got := planCount(t, e); got != 3 {
		t.Errorf("plans after the refusals = %d, want 3", got)
	}
}

// planInProject reads one plan's project and state from the store.
func planInProject(t *testing.T, e *env, plan, project int64) {
	t.Helper()
	var state string
	var got int64
	if err := e.st.View(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT state, project_id FROM plans WHERE id = ?", plan).Scan(&state, &got)
	}); err != nil {
		t.Fatalf("read plan %d: %v", plan, err)
	}
	if state != "active" || got != project {
		t.Errorf("plan %d = %s in project %d, want active in project %d", plan, state, got, project)
	}
}

func planCount(t *testing.T, e *env) int64 {
	t.Helper()
	var n int64
	if err := e.st.View(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM plans").Scan(&n)
	}); err != nil {
		t.Fatalf("count plans: %v", err)
	}
	return n
}

// planCreateBody is the endpoint's answer as the tests decode it.
type planCreateBody struct {
	Answer string `json:"answer"`
	PlanID int64  `json:"plan_id"`
	TaskID int64  `json:"task_id"`
	JobID  int64  `json:"job_id"`
}

// A respec round-trips through the codecs: the spec of a pending task is
// appended to and replaced, and a task that has started is refused.
func TestPlanAmendRespecRoundTrip(t *testing.T) {
	ctx := t.Context()
	st := openFreshStore(t, filepath.Join(t.TempDir(), "store.db"))
	t.Cleanup(func() { st.Close() })
	eng := engine.New(st, engine.Config{PlanReview: &planReviewOff})
	if _, err := eng.SetProjectForeman(ctx, "https://example.invalid/respec.git", "claude", "sonnet"); err != nil {
		t.Fatal(err)
	}
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte(tokenFileBody), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, st, eng, nil, tokens)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, "foreman-secret-1")
	plan, err := c.CreatePlan(ctx, PlanCreate{Title: "respec", Tasks: []PlanTask{
		{Name: "build", Spec: "build it"},
		{Name: "ship", Spec: "ship it", Deps: []string{"build"}},
	}}, "respec-plan")
	if err != nil {
		t.Fatal(err)
	}
	spec := func(name string) string {
		var s string
		if err := st.View(ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT spec FROM tasks WHERE name = ?", name).Scan(&s)
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	am := PlanAmend{Respec: []PlanRespec{{Task: "ship", Spec: "and tag it", Mode: "append"}}}
	res, err := c.AmendPlan(ctx, plan.PlanID, am, "respec-call")
	if err != nil || len(res.Respecced) != 1 {
		t.Fatalf("amend = %+v (%v)", res, err)
	}
	again, err := c.AmendPlan(ctx, plan.PlanID, am, "respec-call")
	if err != nil || !reflect.DeepEqual(again, res) {
		t.Fatalf("idempotent respec = %+v (%v)", again, err)
	}
	if got := spec("ship"); got != "ship it\n\nand tag it" {
		t.Errorf("appended spec = %q", got)
	}
	if _, err := c.AmendPlan(ctx, plan.PlanID, PlanAmend{Respec: []PlanRespec{{Task: "ship", Spec: "new"}}}, "respec-replace"); err != nil {
		t.Fatal(err)
	}
	if got := spec("ship"); got != "new" {
		t.Errorf("replaced spec = %q", got)
	}
	_, err = c.AmendPlan(ctx, plan.PlanID, PlanAmend{Respec: []PlanRespec{{Task: "build", Spec: "x"}}}, "respec-started")
	if err == nil || !strings.Contains(err.Error(), "follow-up task") {
		t.Errorf("started task err = %v, want the follow-up advice", err)
	}
}

// Exercise the real request and response codecs with authenticated routes.
func TestPlanAmendRetierRoundTrip(t *testing.T) {
	ctx := t.Context()
	st := openFreshStore(t, filepath.Join(t.TempDir(), "store.db"))
	t.Cleanup(func() { st.Close() })
	eng := engine.New(st, engine.Config{PlanReview: &planReviewOff})
	repo := "https://example.invalid/retier.git"
	if _, err := eng.SetProjectForeman(ctx, repo, "claude", "sonnet"); err != nil {
		t.Fatal(err)
	}
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte(tokenFileBody), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, st, eng, nil, tokens)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, "foreman-secret-1")
	plan, err := c.CreatePlan(ctx, PlanCreate{Title: "retier", Tasks: []PlanTask{{Name: "build", Spec: "build it", Tier: "standard", Effort: "high"}}}, "retier-plan")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET state = 'needs_foreman', effective_tier = 'heavy' WHERE id = ?", plan.TaskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	am := PlanAmend{Retier: []PlanRetier{{Task: "build", Tier: "light", Effort: "low"}}}
	res, err := c.AmendPlan(ctx, plan.PlanID, am, "retier-call")
	if err != nil || !reflect.DeepEqual(res.Retiered, []int64{plan.TaskID}) {
		t.Fatalf("amend = %+v (%v)", res, err)
	}
	again, err := c.AmendPlan(ctx, plan.PlanID, am, "retier-call")
	if err != nil || !reflect.DeepEqual(again, res) {
		t.Fatalf("idempotent retier = %+v (%v)", again, err)
	}
	var settings string
	if err := st.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT tier || '|' || effective_tier || '|' || effort || '|' || state FROM tasks WHERE id = ?", plan.TaskID).Scan(&settings)
	}); err != nil {
		t.Fatal(err)
	}
	if settings != "light|light|low|needs_foreman" {
		t.Errorf("retier = %s", settings)
	}
	_, err = c.AmendPlan(ctx, plan.PlanID, PlanAmend{Retier: []PlanRetier{{Task: strconv.FormatInt(plan.TaskID, 10), Effort: "ultra"}}}, "bad-retier")
	if err == nil || !strings.Contains(err.Error(), "effort") {
		t.Errorf("invalid effort accepted: %v", err)
	}
}

// TestPlanSkillsRoundTrip: the skills field of a task rides plan_create,
// plan_amend's respec and retier, and the task submit through the API to
// the engine's resolver — the ordered names recorded on the task, an
// absent field keeping the recorded skills, [] clearing them — and an
// unknown name refuses the call naming the task and the known skills.
func TestPlanSkillsRoundTrip(t *testing.T) {
	e := newEnv(t)
	const repo = "https://example.invalid/one.git"
	if _, err := e.eng.ImportSkills(e.ctx, repo, []engine.Skill{
		{Name: "cli-flag", Text: "register the flag"},
		{Name: "docs-change", Text: "update the docs"},
	}); err != nil {
		t.Fatalf("import skills: %v", err)
	}
	skillNamesOf := func(task int64) []string {
		t.Helper()
		var raw string
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT skills FROM tasks WHERE id = ?", task).Scan(&raw)
		}); err != nil {
			t.Fatalf("read the skills of task %d: %v", task, err)
		}
		var s []struct {
			Name string `json:"name"`
		}
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &s); err != nil {
				t.Fatalf("parse the skills %q: %v", raw, err)
			}
		}
		out := make([]string, len(s))
		for i, x := range s {
			out[i] = x.Name
		}
		return out
	}

	body := `{"title":"skilled","tasks":[{"name":"build","spec":"build it","skills":["docs-change","cli-flag"]},{"name":"ship","spec":"ship it","deps":["build"],"skills":["cli-flag"]}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "skills-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("plan_create: %d %s", code, data)
	}
	res := decode[planCreateBody](t, data)
	if got := skillNamesOf(res.TaskID); len(got) != 2 || got[0] != "docs-change" || got[1] != "cli-flag" {
		t.Errorf("first task skills = %v, want the order given", got)
	}
	var ship int64
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT id FROM tasks WHERE plan_id = ? AND name = 'ship'", res.PlanID).Scan(&ship)
	}); err != nil {
		t.Fatalf("read ship: %v", err)
	}

	amend := func(idem, body string) (int, []byte) {
		t.Helper()
		path := "/v1/plans/" + strconv.FormatInt(res.PlanID, 10) + "/amend"
		code, _, data := e.do(http.MethodPost, path, "foreman1", idem, []byte(body))
		return code, data
	}
	if code, data := amend("skills-2", `{"respec":[{"task":"ship","spec":"ship more","skills":["docs-change"]}]}`); code != http.StatusOK {
		t.Fatalf("respec with skills: %d %s", code, data)
	}
	if got := skillNamesOf(ship); len(got) != 1 || got[0] != "docs-change" {
		t.Errorf("after a respec with skills = %v, want docs-change", got)
	}
	if code, data := amend("skills-3", `{"respec":[{"task":"ship","spec":"ship more"}]}`); code != http.StatusOK {
		t.Fatalf("respec without skills: %d %s", code, data)
	}
	if got := skillNamesOf(ship); len(got) != 1 || got[0] != "docs-change" {
		t.Errorf("after a respec without skills = %v, want the recorded skill kept", got)
	}
	if code, data := amend("skills-4", `{"retier":[{"task":"ship","tier":"light","skills":[]}]}`); code != http.StatusOK {
		t.Fatalf("retier with skills: %d %s", code, data)
	}
	if got := skillNamesOf(ship); len(got) != 0 {
		t.Errorf("after a retier with [] = %v, want none", got)
	}
	if code, data := amend("skills-5", `{"respec":[{"task":"ship","spec":"ship more","skills":["nope"]}]}`); code != http.StatusBadRequest ||
		!strings.Contains(string(data), "nope") || !strings.Contains(string(data), "cli-flag, docs-change") {
		t.Errorf("an unknown skill: %d %s, want a 400 naming it and the known skills", code, data)
	}

	sub := `{"repo_url":"` + repo + `","base_ref":"main","spec":"direct","skills":["cli-flag"]}`
	code, _, data = e.do(http.MethodPost, "/v1/tasks", "root", "skills-6", []byte(sub))
	if code != http.StatusOK {
		t.Fatalf("task submit: %d %s", code, data)
	}
	direct := decode[struct {
		TaskID int64 `json:"task_id"`
	}](t, data)
	if got := skillNamesOf(direct.TaskID); len(got) != 1 || got[0] != "cli-flag" {
		t.Errorf("a direct submission's skills = %v, want cli-flag", got)
	}
	if got, meta := e.str("SELECT instructions FROM tasks WHERE id = ?", direct.TaskID), e.str("SELECT instructions_meta FROM tasks WHERE id = ?", direct.TaskID); got != "" || !strings.Contains(meta, `"source":"default"`) {
		t.Errorf("a direct submission recorded worker text %q with meta %q, want none with the not-configured source", got, meta)
	}
}

// TestPlanCancelBodyShapes: a cancel entry decodes from {task, reason}
// and from the legacy bare name or numeric id, which carry no reason;
// the client's object survives the trip.
func TestPlanCancelBodyShapes(t *testing.T) {
	var req planAmendRequest
	if err := json.Unmarshal([]byte(`{"cancel":["a",3,{"task":"b","reason":"why\n\"<x>\""},{"task":"c"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	want := []planCancelBody{{Task: "a"}, {Task: "3"}, {Task: "b", Reason: "why\n\"<x>\""}, {Task: "c"}}
	if !reflect.DeepEqual(req.Cancel, want) {
		t.Errorf("cancel = %+v, want %+v", req.Cancel, want)
	}
	data, err := json.Marshal(planAmendRequest{Cancel: want[2:]})
	if err != nil {
		t.Fatal(err)
	}
	var back planAmendRequest
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back.Cancel, want[2:]) {
		t.Errorf("round trip of %s = %+v (%v), want %+v", data, back.Cancel, err, want[2:])
	}
	if err := json.Unmarshal([]byte(`{"cancel":[true]}`), &req); err == nil {
		t.Error("a boolean cancel entry decoded")
	}
}

// TestPlanAmendCancelReason: POST /v1/plans/{id}/amend records each
// cancel's reason verbatim with the role that asked; the legacy shapes —
// a bare name, a numeric id — cancel as before, recorded as "no reason
// given".
func TestPlanAmendCancelReason(t *testing.T) {
	e := newEnv(t)
	seed := func(name string) int64 {
		id := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
		e.exec(`UPDATE tasks SET name = ? WHERE id = ?`, name, id)
		return id
	}
	reasoned, legacyName, legacyID, users := seed("r"), seed("a"), seed("n"), seed("u")
	payload := func(task int64) engineEvent {
		t.Helper()
		var p engineEvent
		raw := e.str(`SELECT payload FROM events WHERE kind = 'task_cancelled_by_amend' AND task_id = ?`, task)
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatalf("task %d's payload %q: %v", task, raw, err)
		}
		return p
	}
	path := "/v1/plans/" + strconv.FormatInt(e.plan, 10) + "/amend"

	// The client sends {task, reason}, recorded as the foreman's word.
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		e.api.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, e.secrets["foreman1"])
	why := "superseded by \"task 9\"\n<landed> elsewhere"
	res, err := c.AmendPlan(e.ctx, e.plan, PlanAmend{Cancel: []PlanCancel{{Task: "r", Reason: why}}}, "cancel-reason")
	if err != nil || len(res.Cancelled) != 1 || res.Cancelled[0] != reasoned {
		t.Fatalf("amend = %+v %v, want r cancelled", res, err)
	}
	if p := payload(reasoned); p.Reason != why || p.Caller != "foreman" || p.Plan != e.plan {
		t.Errorf("r's event = %+v, want the reason verbatim and the foreman caller", p)
	}

	// The legacy shapes still cancel, recorded as "no reason given".
	body := []byte(`{"cancel":["a",` + strconv.FormatInt(legacyID, 10) + `]}`)
	if code, _, data := e.do(http.MethodPost, path, "foreman1", "legacy", body); code != http.StatusOK {
		t.Fatalf("legacy cancel: %d %s, want 200", code, data)
	}
	for _, task := range []int64{legacyName, legacyID} {
		if state := e.str("SELECT state FROM tasks WHERE id = ?", task); state != "cancelled" {
			t.Errorf("task %d = %q, want cancelled", task, state)
		}
		if p := payload(task); p.Reason != "no reason given" || p.Caller != "foreman" {
			t.Errorf("task %d's event = %+v, want no reason given and the foreman caller", task, p)
		}
	}

	// A user's token records the user.
	if code, _, data := e.do(http.MethodPost, path, "alice", "user", []byte(`{"cancel":[{"task":"u","reason":"by hand"}]}`)); code != http.StatusOK {
		t.Fatalf("user cancel: %d %s, want 200", code, data)
	}
	if p := payload(users); p.Reason != "by hand" || p.Caller != "user" {
		t.Errorf("u's event = %+v, want the reason and the user caller", p)
	}
}

// engineEvent is the part of an event payload the cancel tests read.
type engineEvent struct {
	Plan   int64  `json:"plan"`
	Reason string `json:"reason"`
	Caller string `json:"caller"`
}

// TestPlanWaitLandedRoundTrip: the wait_landed task field rides
// plan_create over the HTTP body and plan_amend over the client to the
// store, and status shows it (§6.1). A task that omits it reads false.
func TestPlanWaitLandedRoundTrip(t *testing.T) {
	ctx := t.Context()
	e := newEnv(t)

	// plan_create over HTTP: the body's wait_landed reaches the store.
	body := `{"title":"barrier","tasks":[{"name":"build","spec":"build it"},{"name":"ship","spec":"ship it","deps":["build"],"wait_landed":true}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "wl-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("plan_create: %d %s", code, data)
	}
	res := decode[planCreateBody](t, data)
	waitOf := func(task int64) bool {
		t.Helper()
		var n int
		if err := e.st.View(ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT wait_landed FROM tasks WHERE id = ?", task).Scan(&n)
		}); err != nil {
			t.Fatalf("read wait_landed of task %d: %v", task, err)
		}
		return n == 1
	}
	build := res.TaskID
	var ship int64
	if err := e.st.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT id FROM tasks WHERE plan_id = ? AND name = 'ship'", res.PlanID).Scan(&ship)
	}); err != nil {
		t.Fatalf("read ship: %v", err)
	}
	if waitOf(build) {
		t.Error("the build task omitted wait_landed but reads true")
	}
	if !waitOf(ship) {
		t.Error("the ship task's wait_landed was not stored")
	}

	// plan_amend over the client: an added task's wait_landed reaches the
	// store.
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		e.api.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, e.secrets["foreman1"])
	if _, err := c.AmendPlan(ctx, res.PlanID, PlanAmend{Add: []PlanTask{{Name: "verify", Spec: "verify it", Deps: []string{"ship"}, WaitLanded: true}}}, "wl-2"); err != nil {
		t.Fatalf("amend: %v", err)
	}
	var verify int64
	if err := e.st.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT id FROM tasks WHERE plan_id = ? AND name = 'verify'", res.PlanID).Scan(&verify)
	}); err != nil {
		t.Fatalf("read verify: %v", err)
	}
	if !waitOf(verify) {
		t.Error("the verify task's wait_landed was not stored through plan_amend")
	}

	// status shows it.
	info, err := e.eng.Status(ctx, e.project1)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, p := range info.Plans {
		if p.ID != res.PlanID {
			continue
		}
		for _, tk := range p.Tasks {
			got[tk.ID] = tk.WaitLanded
		}
	}
	if !got[ship] || !got[verify] {
		t.Errorf("status wait_landed = %v, want ship and verify true", got)
	}
	if got[build] {
		t.Error("status shows build waiting for landing, want false")
	}
}

// TestPlanAmendNoteRoundTrip: the amend endpoint carries a note item to
// the engine and back, an empty note clears, and a settled task is refused
// naming its state (§6.2).
func TestPlanAmendNoteRoundTrip(t *testing.T) {
	ctx := t.Context()
	st := openFreshStore(t, filepath.Join(t.TempDir(), "store.db"))
	t.Cleanup(func() { st.Close() })
	eng := engine.New(st, engine.Config{PlanReview: &planReviewOff})
	if _, err := eng.SetProjectForeman(ctx, "https://example.invalid/note.git", "claude", "sonnet"); err != nil {
		t.Fatal(err)
	}
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte(tokenFileBody), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, st, eng, nil, tokens)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, "foreman-secret-1")
	plan, err := c.CreatePlan(ctx, PlanCreate{Title: "note", Tasks: []PlanTask{
		{Name: "build", Spec: "build it"},
		{Name: "ship", Spec: "ship it", Deps: []string{"build"}},
	}}, "note-plan")
	if err != nil {
		t.Fatal(err)
	}
	note := func() (n sql.NullString) {
		if err := st.View(ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT note FROM tasks WHERE name = 'ship'").Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	res, err := c.AmendPlan(ctx, plan.PlanID, PlanAmend{Note: []PlanNote{{Task: "ship", Note: "use the v2 client"}}}, "note-call")
	if err != nil || len(res.Noted) != 1 {
		t.Fatalf("amend = %+v (%v)", res, err)
	}
	if got := note(); got.String != "use the v2 client" {
		t.Errorf("note = %+v", got)
	}
	if _, err := c.AmendPlan(ctx, plan.PlanID, PlanAmend{Note: []PlanNote{{Task: "ship", Note: ""}}}, "note-clear"); err != nil {
		t.Fatal(err)
	}
	if got := note(); got.Valid {
		t.Errorf("note after the clear = %+v, want NULL", got)
	}
	if _, err := c.AmendPlan(ctx, plan.PlanID, PlanAmend{Cancel: []PlanCancel{{Task: "ship"}}}, "note-cancel"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AmendPlan(ctx, plan.PlanID, PlanAmend{Note: []PlanNote{{Task: "ship", Note: "late"}}}, "note-late"); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("note on a cancelled task: err = %v, want the state named", err)
	}
}

// TestPlanRetroRoundTrip: a task's retro mark crosses the client and the
// endpoints to the engine (§14.1): plan_create with no open offer and
// plan_amend adding a retro are both refused with the engine's words.
func TestPlanRetroRoundTrip(t *testing.T) {
	ctx := t.Context()
	st := openFreshStore(t, filepath.Join(t.TempDir(), "store.db"))
	t.Cleanup(func() { st.Close() })
	eng := engine.New(st, engine.Config{PlanReview: &planReviewOff})
	if _, err := eng.SetProjectForeman(ctx, "https://example.invalid/retro.git", "claude", "sonnet"); err != nil {
		t.Fatal(err)
	}
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte(tokenFileBody), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, st, eng, nil, tokens)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w.Result(), nil
	})}, "foreman-secret-1")
	_, err = c.CreatePlan(ctx, PlanCreate{Title: "retro", Tasks: []PlanTask{{Spec: "look", Retro: true}}}, "retro-plan")
	if err == nil || !strings.Contains(err.Error(), "no retro offer is open") {
		t.Errorf("retro plan_create = %v, want the no-offer refusal", err)
	}
	plan, err := c.CreatePlan(ctx, PlanCreate{Title: "work", Tasks: []PlanTask{{Spec: "build it"}}}, "work-plan")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.AmendPlan(ctx, plan.PlanID, PlanAmend{Add: []PlanTask{{Spec: "look", Retro: true}}}, "retro-amend")
	if err == nil || !strings.Contains(err.Error(), "never adds a retro") {
		t.Errorf("retro plan_amend = %v, want it refused", err)
	}
}

// TestRetroDeclineRoute: the decline is the foreman's alone (§12.2) — a
// client token is a 403 — and the engine's refusal is a 400 with its
// words.
func TestRetroDeclineRoute(t *testing.T) {
	e := newEnv(t)
	body := []byte(`{"reason":"not worth a retro"}`)
	if code, _, data := e.do(http.MethodPost, "/v1/foreman/retro-decline", "alice", "k1", body); code != http.StatusForbidden {
		t.Errorf("client decline = %d %s, want 403", code, data)
	}
	code, _, data := e.do(http.MethodPost, "/v1/foreman/retro-decline", "foreman1", "k2", body)
	if code != http.StatusBadRequest || !strings.Contains(string(data), "no retro offer is open") {
		t.Errorf("decline with no offer = %d %s, want 400 naming it", code, data)
	}
}
