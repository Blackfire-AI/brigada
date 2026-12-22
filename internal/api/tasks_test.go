package api

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// str reads one text column of the api test env's store; NULL reads as
// the empty string.
func (e *env) str(query string, args ...any) string {
	e.t.Helper()
	var v sql.NullString
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(query, args...).Scan(&v)
	}); err != nil {
		e.t.Fatalf("query %q %v: %v", query, args, err)
	}
	return v.String
}

// seedParked inserts a task under the plan, parked at needs_foreman
// under the named parking event with the payload verbatim — the state
// the engine's own completion paths write — and returns its id. The
// event's project is the plan's.
func seedParked(t *testing.T, e *env, plan int64, kind, payload string) int64 {
	t.Helper()
	var task int64
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES (?, 'a task', 'the spec', 'go test ./...', 'implement', 'needs_foreman', 'main', '{}', ?, ?)`,
			plan, seedTS, seedTS)
		if err != nil {
			return err
		}
		if task, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at)
			VALUES (?, (SELECT project_id FROM plans WHERE id = ?), ?, ?, ?)`, kind, plan, task, payload, seedTS)
		return err
	})
	if err != nil {
		t.Fatalf("seed the parked task: %v", err)
	}
	return task
}

// countJobs counts the task's jobs.
func countJobs(t *testing.T, e *env, task int64) int64 {
	t.Helper()
	var n int64
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE task_id = ?", task).Scan(&n)
	}); err != nil {
		t.Fatalf("count the task's jobs: %v", err)
	}
	return n
}

// TestTaskGetEndpoint covers GET /v1/tasks/{id}: a client reads the
// task's repo, base ref and result branch; a missing task is a 404; a
// runner token may not read.
func TestTaskGetEndpoint(t *testing.T) {
	e := newEnv(t)
	task := seedParked(t, e, e.plan, "task_needs_help", `{"question":"q"}`)
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET branch = 'brigada/task-1-r2' WHERE id = ?", task)
		return err
	}); err != nil {
		t.Fatalf("set the branch: %v", err)
	}
	path := fmt.Sprintf("/v1/tasks/%d", task)
	code, _, data := e.do(http.MethodGet, path, "foreman1", "", nil)
	if code != http.StatusOK {
		t.Fatalf("read a task: %d %s, want 200", code, data)
	}
	for _, want := range []string{`"base_ref":"main"`, `"branch":"brigada/task-1-r2"`, `"repo_url":`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("task body %s lacks %s", data, want)
		}
	}
	if code, _, _ := e.do(http.MethodGet, "/v1/tasks/99999", "foreman1", "", nil); code != http.StatusNotFound {
		t.Errorf("read a missing task: %d, want 404", code)
	}
	if code, _, _ := e.do(http.MethodGet, path, "r1", "", nil); code != http.StatusForbidden {
		t.Errorf("runner reads a task: %d, want 403", code)
	}
}

// TestTaskAnswerEndpoint covers /v1/tasks/{id}/answer (§3, §12.1): the
// foreman answers its own project's parked task, a foreman token
// outside its project is a 403, a runner may not, the engine's
// refusals ride as 400s, and an idempotent repeat returns the first
// result.
func TestTaskAnswerEndpoint(t *testing.T) {
	e := newEnv(t)
	park := seedParked(t, e, e.plan, "task_needs_help", `{"question":"which API should the client call?"}`)

	// The role check: a runner token may not answer.
	if code, _, _ := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", park), "r1", "", []byte(`{"text":"go"}`)); code != http.StatusForbidden {
		t.Fatalf("runner answers: %d, want 403", code)
	}
	// A task that is not there is a 404, uniform JSON.
	if code, _, data := e.do(http.MethodPost, "/v1/tasks/99999/answer", "foreman1", "", []byte(`{"text":"go"}`)); code != http.StatusNotFound {
		t.Fatalf("answer a missing task: %d %s, want 404", code, data)
	}

	// The foreman answers its own project's task (§12.1: the task's id
	// names the project; the token's scope is the wall).
	body := `{"text":"Use the REST API over the Unix socket."}`
	code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", park), "foreman1", "ans-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("foreman answers: %d %s, want 200", code, data)
	}
	res := decode[struct {
		Answer     string `json:"answer"`
		QuestionID int64  `json:"question_id"`
		JobID      int64  `json:"job_id"`
		Run        int    `json:"run"`
	}](t, data)
	if res.Answer != "created" || res.QuestionID == 0 || res.JobID == 0 {
		t.Fatalf("answer = %+v, want created with a question row and a job", res)
	}
	if question := e.str("SELECT question FROM questions WHERE id = ?", res.QuestionID); question != "which API should the client call?" {
		t.Errorf("questions.question = %q, want the worker's", question)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", park); state != "ready" {
		t.Errorf("task state after the answer = %q, want ready", state)
	}
	if kind, mode := e.str("SELECT kind FROM jobs WHERE id = ?", res.JobID),
		e.str("SELECT mode FROM jobs WHERE id = ?", res.JobID); kind != "fix" || mode != "session" {
		t.Errorf("answer job = %s/%s, want a session-mode fix job", kind, mode)
	}

	// An idempotent repeat returns the first result and creates nothing.
	code, _, repeat := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", park), "foreman1", "ans-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("idempotent repeat: %d %s, want 200", code, repeat)
	}
	if string(repeat) != string(data) {
		t.Errorf("repeat = %s, want the first answer %s", repeat, data)
	}
	if n := countJobs(t, e, park); n != 1 {
		t.Errorf("jobs after the repeat = %d, want 1: the repeat created nothing", n)
	}
	// The same key with another body is a 409 (§12.1).
	if code, _, _ := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", park), "foreman1", "ans-1", []byte(`{"text":"another"}`)); code != http.StatusConflict {
		t.Errorf("same key, another body: %d, want 409", code)
	}

	// A client may answer too — the debug path (§12.1).
	other := seedParked(t, e, e.plan, "task_needs_help", `{"question":"sources?"}`)
	if code, _, _ = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", other), "alice", "", []byte(`{"text":"go"}`)); code != http.StatusOK {
		t.Fatalf("client answers: %d, want 200", code)
	}

	// The engine's refusals ride as 400s naming the reason (§12.1): an
	// empty text, and a task parked by something other than a question.
	empty := seedParked(t, e, e.plan, "task_needs_help", `{"question":"words?"}`)
	if code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", empty), "foreman1", "", []byte(`{"text":""}`)); code != http.StatusBadRequest {
		t.Fatalf("answer with no text: %d %s, want 400", code, data)
	}
	checkFailed := seedParked(t, e, e.plan, "task_check_failed", `{"reason":"the check failed"}`)
	if code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", checkFailed), "foreman1", "", []byte(`{"text":"go"}`)); code != http.StatusBadRequest {
		t.Fatalf("answer a check-failed park: %d %s, want 400", code, data)
	}
	if !strings.Contains(decode[errBody](t, data).Error, "restart it instead") {
		t.Errorf("refusal = %s, want it to name the restart", data)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", checkFailed); state != "needs_foreman" {
		t.Errorf("check-failed task after the refusal = %q, want still parked", state)
	}

	// A foreman token is walled into its own project (§12.1).
	var foreignPlan int64
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'another plan', 'active', ?, ?)`, e.project2, seedTS, seedTS)
		if err != nil {
			return err
		}
		foreignPlan, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed the other project's plan: %v", err)
	}
	foreign := seedParked(t, e, foreignPlan, "task_needs_help", `{"question":"mine?"}`)
	if code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/answer", foreign), "foreman1", "", []byte(`{"text":"no"}`)); code != http.StatusForbidden {
		t.Fatalf("foreman answers another project's task: %d %s, want 403", code, data)
	}
	if err := decode[errBody](t, data); err.Code != codeForbidden {
		t.Errorf("scope error code = %q, want %q", err.Code, codeForbidden)
	}
}

// TestTaskRestartEndpoint covers /v1/tasks/{id}/restart (§3, §5.6,
// §12.1): a fresh work attempt for a parked task of any parker, the
// note verbatim, the caller by role (§9), the spent restart budget refused with the task left
// parked, and the idempotent repeat.
func TestTaskRestartEndpoint(t *testing.T) {
	e := newEnv(t)
	parked := seedParked(t, e, e.plan, "task_out_of_rounds", `{"reason":"the task's fix_rounds are spent"}`)

	if code, _, _ := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", parked), "r1", "", []byte(`{}`)); code != http.StatusForbidden {
		t.Fatalf("runner restarts: %d, want 403", code)
	}

	note := "the last attempt failed because the frobnicator was off; avoid touching it"
	body := fmt.Sprintf(`{"note":%q}`, note)
	code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", parked), "foreman1", "rst-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("foreman restarts: %d %s, want 200", code, data)
	}
	res := decode[struct {
		Answer string `json:"answer"`
		JobID  int64  `json:"job_id"`
		Run    int    `json:"run"`
	}](t, data)
	if res.Answer != "created" || res.JobID == 0 {
		t.Fatalf("restart = %+v, want created with a job", res)
	}
	for _, check := range []struct {
		query string
		want  string
		what  string
	}{
		{`SELECT kind FROM jobs WHERE id = ?`, "work", "kind"},
		{`SELECT mode FROM jobs WHERE id = ?`, "fresh", "mode"},
		{`SELECT restart FROM jobs WHERE id = ?`, "1", "restart flag"},
	} {
		if got := e.str(check.query, res.JobID); got != check.want {
			t.Errorf("restart job %s = %q, want %q", check.what, got, check.want)
		}
	}
	if prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", res.JobID); !strings.Contains(prompt, note) {
		t.Errorf("restart prompt = %q, want the note verbatim in it", prompt)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", parked); state != "ready" {
		t.Errorf("task state after the restart = %q, want ready", state)
	}
	// task_restarted names its caller (§9): the foreman's here, the
	// user's when a client restarts.
	if payload := e.str("SELECT payload FROM events WHERE kind = 'task_restarted' AND task_id = ?", parked); !strings.Contains(payload, `"caller":"foreman"`) {
		t.Errorf("task_restarted payload = %s, want the foreman caller", payload)
	}
	mine := seedParked(t, e, e.plan, "task_needs_help", `{"question":"mine?"}`)
	if code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", mine), "alice", "", []byte(`{}`)); code != http.StatusOK {
		t.Fatalf("client restarts: %d %s, want 200", code, data)
	}
	if payload := e.str("SELECT payload FROM events WHERE kind = 'task_restarted' AND task_id = ?", mine); !strings.Contains(payload, `"caller":"user"`) {
		t.Errorf("task_restarted payload = %s, want the user caller", payload)
	}

	code, _, repeat := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", parked), "foreman1", "rst-1", []byte(body))
	if code != http.StatusOK || string(repeat) != string(data) {
		t.Errorf("idempotent repeat = %d %s, want the first answer %s", code, repeat, data)
	}
	if n := countJobs(t, e, parked); n != 1 {
		t.Errorf("jobs after the repeat = %d, want 1", n)
	}

	// The spent restart budget refuses plainly and creates nothing: the
	// task's caps name a budget of zero.
	spent := seedParked(t, e, e.plan, "task_needs_help", `{"question":"again?"}`)
	e.exec(`UPDATE tasks SET caps = '{"restart":0}' WHERE id = ?`, spent)
	if code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", spent), "foreman1", "", []byte(`{}`)); code != http.StatusBadRequest {
		t.Fatalf("restart past the budget: %d %s, want 400", code, data)
	}
	if !strings.Contains(decode[errBody](t, data).Error, "restart budget") {
		t.Errorf("refusal = %s, want the budget named", data)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", spent); state != "needs_foreman" {
		t.Errorf("task state after the spent budget = %q, want still parked", state)
	}
	if n := countJobs(t, e, spent); n != 0 {
		t.Errorf("jobs after the spent budget = %d, want none", n)
	}

	// A task that is not parked refuses; a missing task is a 404.
	ready := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
	e.exec(`UPDATE tasks SET state = 'ready' WHERE id = ?`, ready)
	if code, _, _ = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", ready), "foreman1", "", []byte(`{}`)); code != http.StatusBadRequest {
		t.Errorf("restart a ready task: %d, want 400", code)
	}
	if code, _, _ = e.do(http.MethodPost, "/v1/tasks/99999/restart", "foreman1", "", []byte(`{}`)); code != http.StatusNotFound {
		t.Errorf("restart a missing task: %d, want 404", code)
	}
}

// TestTaskRestartEndpointStopRunning covers stop_running on
// /v1/tasks/{id}/restart (§5.6): a task whose job a runner holds answers
// pending, naming the stopping job, with the restart kept on the task; a
// second restart is refused while it is pending; a task whose live job
// no runner holds is restarted at once, the job replaced.
func TestTaskRestartEndpointStopRunning(t *testing.T) {
	e := newEnv(t)
	running := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
	e.exec(`UPDATE tasks SET state = 'running' WHERE id = ?`, running)
	e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, lease_id, created_at, updated_at)
		VALUES ((SELECT project_id FROM plans WHERE id = ?), ?, 'work', ?, 'fresh', 'prompt', 'running', 'lease-1', ?, ?)`,
		e.plan, running, fmt.Sprintf("task:%d", running), seedTS, seedTS)
	live := e.str("SELECT id FROM jobs WHERE task_id = ?", running)

	code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", running), "foreman1", "stop-1",
		[]byte(`{"note":"carry on","stop_running":true}`))
	if code != http.StatusOK {
		t.Fatalf("stop-running restart: %d %s, want 200", code, data)
	}
	res := decode[struct {
		Answer string `json:"answer"`
		JobID  int64  `json:"job_id"`
	}](t, data)
	if res.Answer != "pending" || fmt.Sprint(res.JobID) != live {
		t.Errorf("stop-running restart = %+v, want pending on job %s", res, live)
	}
	if got := e.str("SELECT stop_pending FROM tasks WHERE id = ?", running); got != "carry on" {
		t.Errorf("tasks.stop_pending = %q, want the note", got)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", live); got != "running" {
		t.Errorf("the running job's status = %q, want it left running", got)
	}
	if code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", running), "foreman1", "stop-2",
		[]byte(`{"stop_running":true}`)); code != http.StatusBadRequest || !strings.Contains(decode[errBody](t, data).Error, "pending") {
		t.Errorf("second restart while pending: %d %s, want 400 naming the pending restart", code, data)
	}

	queued := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
	e.exec(`UPDATE tasks SET state = 'ready' WHERE id = ?`, queued)
	e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES ((SELECT project_id FROM plans WHERE id = ?), ?, 'work', ?, 'fresh', 'prompt', 'queued', ?, ?)`,
		e.plan, queued, fmt.Sprintf("task:%d", queued), seedTS, seedTS)
	old := e.str("SELECT id FROM jobs WHERE task_id = ?", queued)
	code, _, data = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", queued), "foreman1", "",
		[]byte(`{"stop_running":true}`))
	if code != http.StatusOK || decode[struct {
		Answer string `json:"answer"`
	}](t, data).Answer != "created" {
		t.Fatalf("stop-running restart of a queued job: %d %s, want 200 created", code, data)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", old); got != "cancelled" {
		t.Errorf("the queued job's status = %q, want cancelled", got)
	}

	// Without stop_running the running task is refused, as before.
	if code, _, _ = e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/restart", queued), "foreman1", "", []byte(`{}`)); code != http.StatusBadRequest {
		t.Errorf("plain restart of a ready task: %d, want 400", code)
	}
}

// TestTaskRetireEndpoint covers POST /v1/tasks/retire (§6.2, §12.1):
// the foreman's task_retire and the user's `brigada task retire` both
// land here — the caller recorded with each retirement is the role that
// asked — scoped and idempotent like the answer, the engine's refusals
// riding as 400s.
func TestTaskRetireEndpoint(t *testing.T) {
	e := newEnv(t)
	parked := seedParked(t, e, e.plan, "task_out_of_rounds", `{"reason":"the task's fix_rounds are spent"}`)

	if code, _, _ := e.do(http.MethodPost, "/v1/tasks/retire", "r1", "", []byte(`{"tasks":[1],"reason":"go"}`)); code != http.StatusForbidden {
		t.Fatalf("runner retires: %d, want 403", code)
	}
	if code, _, _ := e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "", []byte(`{"tasks":[99999],"reason":"go"}`)); code != http.StatusNotFound {
		t.Fatalf("retire a missing task: %d, want 404", code)
	}
	if code, _, data := e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "", []byte(`{"tasks":[],"reason":"go"}`)); code != http.StatusBadRequest {
		t.Fatalf("retire with no tasks: %d %s, want 400", code, data)
	}

	body := fmt.Sprintf(`{"tasks":[%d],"reason":"superseded by task 274"}`, parked)
	code, _, data := e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "ret-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("foreman retires: %d %s, want 200", code, data)
	}
	res := decode[struct {
		Retired []int64 `json:"retired"`
		Plans   []struct {
			PlanID int64  `json:"plan_id"`
			State  string `json:"state"`
		} `json:"plans"`
	}](t, data)
	if len(res.Retired) != 1 || res.Retired[0] != parked {
		t.Fatalf("retire = %s, want the parked task", data)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", parked); state != "retired" {
		t.Errorf("task state after the retire = %q, want retired", state)
	}
	if payload := e.str("SELECT payload FROM events WHERE kind = 'task_retired'"); !strings.Contains(payload, `"caller":"foreman"`) || !strings.Contains(payload, "superseded by task 274") {
		t.Errorf("task_retired payload = %s, want the foreman caller and the reason verbatim", payload)
	}

	// An idempotent repeat returns the first result.
	code, _, repeat := e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "ret-1", []byte(body))
	if code != http.StatusOK || string(repeat) != string(data) {
		t.Errorf("idempotent repeat = %d %s, want the first answer %s", code, repeat, data)
	}

	// A client retires too, recorded as the user's word.
	other := seedParked(t, e, e.plan, "task_needs_help", `{"question":"mine?"}`)
	if code, _, _ := e.do(http.MethodPost, "/v1/tasks/retire", "alice", "", []byte(fmt.Sprintf(`{"tasks":[%d],"reason":"done by hand"}`, other))); code != http.StatusOK {
		t.Fatalf("client retires: %d, want 200", code)
	}
	if payload := e.str(`SELECT payload FROM events WHERE kind = 'task_retired' AND task_id = ?`, other); !strings.Contains(payload, `"caller":"user"`) {
		t.Errorf("task_retired payload = %s, want the user caller", payload)
	}

	// The engine's refusals ride as 400s: a landed task, a missing reason.
	landed := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
	e.exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
		VALUES (?, ?, 'main', 'abc123', 'pushed', ?)`, landed, e.project1, seedTS)
	if code, _, data = e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "", []byte(fmt.Sprintf(`{"tasks":[%d],"reason":"late"}`, landed))); code != http.StatusBadRequest {
		t.Fatalf("retire a landed task: %d %s, want 400", code, data)
	}
	if !strings.Contains(decode[errBody](t, data).Error, "is landed") {
		t.Errorf("refusal = %s, want the landing named", data)
	}
	if code, _, data = e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "", []byte(fmt.Sprintf(`{"tasks":[%d]}`, landed))); code != http.StatusBadRequest {
		t.Fatalf("retire with no reason: %d %s, want 400", code, data)
	}
	if !strings.Contains(decode[errBody](t, data).Error, "reason is required") {
		t.Errorf("refusal = %s, want the reason named", data)
	}

	// A foreman token is walled into its own project (§12.1).
	var foreignPlan int64
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'another plan', 'active', ?, ?)`, e.project2, seedTS, seedTS)
		if err != nil {
			return err
		}
		foreignPlan, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed the other project's plan: %v", err)
	}
	foreign := seedParked(t, e, foreignPlan, "task_needs_help", `{"question":"mine?"}`)
	if code, _, data = e.do(http.MethodPost, "/v1/tasks/retire", "foreman1", "", []byte(fmt.Sprintf(`{"tasks":[%d],"reason":"go"}`, foreign))); code != http.StatusForbidden {
		t.Fatalf("foreman retires another project's task: %d %s, want 403", code, data)
	}
}

// TestTaskRestartEndpointContinueStopped covers continue_stopped on
// /v1/tasks/{id}/restart (§5.6): a task not parked by a time-capped or
// stalled run is refused with the engine's reason and no job is queued,
// and the option cannot be combined with stop_running.
func TestTaskRestartEndpointContinueStopped(t *testing.T) {
	e := newEnv(t)
	task := seedParked(t, e, e.plan, "task_needs_help", `{"question":"x"}`)
	path := fmt.Sprintf("/v1/tasks/%d/restart", task)

	code, _, data := e.do(http.MethodPost, path, "foreman1", "", []byte(`{"continue_stopped":true}`))
	if code != http.StatusBadRequest || !strings.Contains(decode[errBody](t, data).Error, "not by a time-capped or stalled run") {
		t.Errorf("continue_stopped on a task a question parked: %d %s, want 400 naming the refusal", code, data)
	}
	code, _, data = e.do(http.MethodPost, path, "foreman1", "", []byte(`{"continue_stopped":true,"stop_running":true}`))
	if code != http.StatusBadRequest || !strings.Contains(decode[errBody](t, data).Error, "cannot be combined") {
		t.Errorf("continue_stopped with stop_running: %d %s, want 400 naming the conflict", code, data)
	}
	if n := e.str("SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != "0" {
		t.Errorf("jobs after the refusals = %s, want none", n)
	}
}

// roundTripFunc is an http.RoundTripper made of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestClientRestartTaskContinueStopped: Client.RestartTask sends the
// option as continue_stopped on the restart route, and omits it when off.
func TestClientRestartTaskContinueStopped(t *testing.T) {
	var path, body string
	c := NewClientWithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(b)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"answer":"created","job_id":5,"run":2}`))}, nil
	})}, "tok")
	res, err := c.RestartTask(t.Context(), 7, "keep it", false, true, "key-1")
	if err != nil || res.JobID != 5 {
		t.Fatalf("RestartTask = %+v, %v", res, err)
	}
	if path != "/v1/tasks/7/restart" || !strings.Contains(body, `"continue_stopped":true`) || strings.Contains(body, "stop_running") {
		t.Errorf("request %s %s, want continue_stopped true on the restart route", path, body)
	}
	if _, err := c.RestartTask(t.Context(), 7, "", false, false, "key-2"); err != nil || strings.Contains(body, "continue_stopped") {
		t.Errorf("plain restart body %s (err %v), want no continue_stopped", body, err)
	}
}

// TestTaskWait: /v1/tasks/{id}/wait sets and clears the link of a task
// parked at needs_foreman (§6.1, §12.2), and refuses a task not parked
// there and a link §6.1 refuses with a 400 naming why.
func TestTaskWait(t *testing.T) {
	e := newEnv(t)
	post := func(task int64, waitsOn int64) (int, string) {
		code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/tasks/%d/wait", task), "foreman1", "",
			[]byte(fmt.Sprintf(`{"waits_on":%d}`, waitsOn)))
		return code, string(data)
	}
	task := seedParked(t, e, e.plan, "task_needs_help", `{"question":"q"}`)
	awaited := seedParked(t, e, e.plan, "task_needs_help", `{"question":"q2"}`)
	if code, data := post(task, task); code != http.StatusBadRequest || !strings.Contains(data, "cannot wait for itself") {
		t.Errorf("wait for itself: %d %s, want 400 naming why", code, data)
	}
	if code, data := post(task, 9999); code != http.StatusBadRequest || !strings.Contains(data, "no such task 9999") {
		t.Errorf("wait for an unknown task: %d %s, want 400 naming why", code, data)
	}
	if code, data := post(task, awaited); code != http.StatusOK || !strings.Contains(data, fmt.Sprintf(`"waits_on":%d`, awaited)) {
		t.Fatalf("wait: %d %s, want 200 with the link", code, data)
	}
	var link sql.NullInt64
	read := func() {
		t.Helper()
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT waits_on FROM tasks WHERE id = ?", task).Scan(&link)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if read(); !link.Valid || link.Int64 != awaited {
		t.Errorf("stored link = %+v, want %d", link, awaited)
	}
	if code, data := post(task, 0); code != http.StatusOK {
		t.Fatalf("clear: %d %s, want 200", code, data)
	}
	if read(); link.Valid {
		t.Errorf("stored link after the clear = %+v, want none", link)
	}
	e.exec("UPDATE tasks SET state = 'running' WHERE id = ?", task)
	if code, data := post(task, awaited); code != http.StatusBadRequest || !strings.Contains(data, "not parked at needs_foreman") {
		t.Errorf("wait on a running task: %d %s, want 400 naming the state", code, data)
	}
}
