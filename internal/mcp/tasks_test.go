package mcp

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// seedParked parks a task of the token's project under the named
// parking event with the payload verbatim — the state the engine's own
// completion paths write — and returns its id.
func seedParked(t *testing.T, e *env, kind, payload string) int64 {
	t.Helper()
	var task int64
	err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'a plan', 'active', ?, ?)`, seedTS, seedTS)
		if err != nil {
			return err
		}
		plan, err := res.LastInsertId()
		if err != nil {
			return err
		}
		res, err = tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES (?, 'a task', 'the spec', 'go test ./...', 'implement', 'needs_foreman', 'main', '{}', ?, ?)`,
			plan, seedTS, seedTS)
		if err != nil {
			return err
		}
		if task, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at)
			VALUES (?, 1, ?, ?, ?)`, kind, task, payload, seedTS)
		return err
	})
	if err != nil {
		t.Fatalf("seed the parked task: %v", err)
	}
	return task
}

// strOf reads one text column; NULL reads as the empty string.
func strOf(t *testing.T, e *env, query string, args ...any) string {
	t.Helper()
	var v sql.NullString
	if err := e.st.View(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow(query, args...).Scan(&v)
	}); err != nil {
		t.Fatalf("query %q %v: %v", query, args, err)
	}
	return v.String
}

// countOf reads one integer column, with the query's arguments.
func countOf(t *testing.T, e *env, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.st.View(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow(query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("query %q %v: %v", query, args, err)
	}
	return n
}

// TestServeCallAnswer covers the answer tool end to end against a test
// engine (§3, §12.2): the bridge — under a foreman token, as a real one
// runs — answers the parked task in the token's project, the questions
// row is filled, the fix job that resumes the author's session is
// queued with the engine's composed prompt, and the tool's text names
// the question, the job and the answer word. A repeated identical call
// replays the first answer through the bridge's minted idempotency key
// (§12.1): no second job, no second questions row.
func TestServeCallAnswer(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_needs_help", `{"question":"which API should the client call?"}`)
	s := start(t, e)

	a := s.call(1, "tools/call", map[string]any{
		"name":      "answer",
		"arguments": map[string]any{"task": task, "text": "Use the REST API over the Unix socket."},
	})
	text, isError := toolText(t, a)
	if isError {
		t.Fatalf("answer errored: %s", text)
	}
	for _, want := range []string{
		"task " + strconv.FormatInt(task, 10) + " answered",
		"question 1",
		"created",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("answer text = %q, want it to name %s", text, want)
		}
	}

	// The store holds what the call did: the exchange in questions (§11),
	// a session-mode fix job carrying the engine's composed prompt — the
	// answer verbatim in its own delimiters — and the task ready again.
	if question := strOf(t, e, "SELECT question FROM questions WHERE id = 1"); question != "which API should the client call?" {
		t.Errorf("questions.question = %q, want the worker's", question)
	}
	if answer := strOf(t, e, "SELECT answer FROM questions WHERE id = 1"); answer != "Use the REST API over the Unix socket." {
		t.Errorf("questions.answer = %q, want the foreman's, verbatim", answer)
	}
	if got, want := strOf(t, e, "SELECT prompt FROM jobs WHERE kind = 'fix'"),
		prompt.ComposeAnswerPrompt("the spec", "go test ./...", "Use the REST API over the Unix socket.",
			prompt.WithQuestion("which API should the client call?")); got != want {
		t.Errorf("answer job prompt = %q\nwant the composed\n%q", got, want)
	}
	if mode := strOf(t, e, "SELECT mode FROM jobs WHERE kind = 'fix'"); mode != "session" {
		t.Errorf("answer job mode = %q, want session", mode)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "ready" {
		t.Errorf("task state after the answer = %q, want ready", state)
	}

	// The repeat: identical arguments, the same minted key, the first
	// answer replayed — one job, one questions row.
	a = s.call(2, "tools/call", map[string]any{
		"name":      "answer",
		"arguments": map[string]any{"task": task, "text": "Use the REST API over the Unix socket."},
	})
	if again, _ := toolText(t, a); again != text {
		t.Errorf("repeated answer text = %q, want the first answer %q", again, text)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 1 {
		t.Errorf("the task's jobs after the repeat = %d, want 1: the minted key deduped the call", n)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM questions"); n != 1 {
		t.Errorf("questions rows after the repeat = %d, want 1", n)
	}
}

// TestServeCallAnswerRefused covers the tool's error path (§12.2): a
// task parked by something other than its worker's question comes back
// as the tool's own error naming the engine's reason, and nothing is
// created.
func TestServeCallAnswerRefused(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_check_failed", `{"reason":"the check failed"}`)
	s := start(t, e)
	a := s.call(1, "tools/call", map[string]any{
		"name":      "answer",
		"arguments": map[string]any{"task": task, "text": "go"},
	})
	text, isError := toolText(t, a)
	if !isError {
		t.Fatalf("answer a check-failed park = %q, want the tool's error", text)
	}
	if !strings.Contains(text, "restart it instead") {
		t.Errorf("error text = %q, want the engine's reason in it", text)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 0 {
		t.Errorf("the task's jobs after the refusal = %d, want none", n)
	}
}

// TestServeCallTaskRestartStopRunning covers task_restart's
// stop_running (§5.6): a task whose job a runner holds keeps running,
// the text naming the stopping job, and the restart is kept pending.
func TestServeCallTaskRestartStopRunning(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_needs_help", `{"question":"x"}`)
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET state = 'running' WHERE id = ?`, task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, lease_id, created_at, updated_at)
			VALUES (1, ?, 'work', ?, 'fresh', 'prompt', 'running', 'lease-1', ?, ?)`, task, "task:"+strconv.FormatInt(task, 10), seedTS, seedTS)
		return err
	}); err != nil {
		t.Fatalf("seed the running job: %v", err)
	}
	job := countOf(t, e, "SELECT id FROM jobs WHERE task_id = ?", task)
	s := start(t, e)

	a := s.call(1, "tools/call", map[string]any{
		"name":      "task_restart",
		"arguments": map[string]any{"task": task, "note": "carry on", "stop_running": true},
	})
	text, isError := toolText(t, a)
	if isError {
		t.Fatalf("task_restart errored: %s", text)
	}
	if want := "job " + strconv.FormatInt(job, 10) + " stops"; !strings.Contains(text, want) {
		t.Errorf("task_restart text = %q, want it to name %q", text, want)
	}
	if got := strOf(t, e, "SELECT stop_pending FROM tasks WHERE id = ?", task); got != "carry on" {
		t.Errorf("tasks.stop_pending = %q, want the note", got)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "running" {
		t.Errorf("task state = %q, want running", state)
	}
}

// TestServeCallTaskRestart covers the task_restart tool end to end
// (§3, §5.6, §12.2): a fresh work job for the parked task — restart
// flag, fresh mode, the note verbatim in the composed prompt — the task
// ready again, and the repeated call replaying the first answer through
// the minted key.
func TestServeCallTaskRestart(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_out_of_rounds", `{"reason":"the task's fix_rounds are spent"}`)
	s := start(t, e)

	note := "the last attempt failed because the frobnicator was off; avoid touching it"
	a := s.call(1, "tools/call", map[string]any{
		"name":      "task_restart",
		"arguments": map[string]any{"task": task, "note": note},
	})
	text, isError := toolText(t, a)
	if isError {
		t.Fatalf("task_restart errored: %s", text)
	}
	for _, want := range []string{
		"task " + strconv.FormatInt(task, 10) + " restarted",
		"created",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("task_restart text = %q, want it to name %s", text, want)
		}
	}
	if kind := strOf(t, e, "SELECT kind FROM jobs WHERE task_id = ?", task); kind != "work" {
		t.Errorf("restart job kind = %q, want work", kind)
	}
	if mode := strOf(t, e, "SELECT mode FROM jobs WHERE task_id = ?", task); mode != "fresh" {
		t.Errorf("restart job mode = %q, want fresh", mode)
	}
	if restart := strOf(t, e, "SELECT restart FROM jobs WHERE task_id = ?", task); restart != "1" {
		t.Errorf("restart job restart flag = %q, want 1", restart)
	}
	if got, want := strOf(t, e, "SELECT prompt FROM jobs WHERE task_id = ?", task),
		prompt.ComposeWorkerPrompt("the spec", "go test ./...", note); got != want {
		t.Errorf("restart job prompt = %q\nwant the composed\n%q", got, want)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "ready" {
		t.Errorf("task state after the restart = %q, want ready", state)
	}

	// The repeat replays the first answer: no second attempt.
	a = s.call(2, "tools/call", map[string]any{
		"name":      "task_restart",
		"arguments": map[string]any{"task": task, "note": note},
	})
	if again, _ := toolText(t, a); again != text {
		t.Errorf("repeated task_restart text = %q, want the first answer %q", again, text)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 1 {
		t.Errorf("the task's jobs after the repeat = %d, want 1: the minted key deduped the call", n)
	}
}

// TestServeCallTaskRetire covers the task_retire tool end to end against
// a test engine (§6.2, §12.2): the bridge — under a foreman token, as a
// real one runs — retires a done task of the token's project named by
// its plan name, the reason verbatim in the tool's text and the event,
// the caller recorded as the foreman, and the repeated call replaying
// the first answer through the minted key. A name no plan holds is the
// tool's own error.
func TestServeCallTaskRetire(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedTask(t, e, "done", "orphan")
	s := start(t, e)

	a := s.call(1, "tools/call", map[string]any{
		"name":      "task_retire",
		"arguments": map[string]any{"tasks": []any{"orphan"}, "reason": "superseded by task 274"},
	})
	text, isError := toolText(t, a)
	if isError {
		t.Fatalf("task_retire errored: %s", text)
	}
	for _, want := range []string{
		"retired task " + strconv.FormatInt(task, 10),
		"superseded by task 274",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("task_retire text = %q, want it to name %s", text, want)
		}
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "retired" {
		t.Errorf("task state after the retire = %q, want retired", state)
	}
	if payload := strOf(t, e, "SELECT payload FROM events WHERE kind = 'task_retired' AND task_id = ?", task); payload == "" ||
		!strings.Contains(payload, `"caller":"foreman"`) || !strings.Contains(payload, "superseded by task 274") {
		t.Errorf("task_retired payload = %q, want the foreman caller and the reason verbatim", payload)
	}
	if !slices.Contains(ToolNames(), "task_retire") {
		t.Errorf("the foreman offer lacks task_retire: %v", ToolNames())
	}

	// The repeat replays the first answer: no second event.
	a = s.call(2, "tools/call", map[string]any{
		"name":      "task_retire",
		"arguments": map[string]any{"tasks": []any{"orphan"}, "reason": "superseded by task 274"},
	})
	if again, _ := toolText(t, a); again != text {
		t.Errorf("repeated task_retire text = %q, want the first answer %q", again, text)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM events WHERE kind = 'task_retired' AND task_id = ?", task); n != 1 {
		t.Errorf("task_retired events after the repeat = %d, want 1: the minted key deduped the call", n)
	}

	// A name no plan holds is the tool's own error, and an id works too.
	a = s.call(3, "tools/call", map[string]any{
		"name":      "task_retire",
		"arguments": map[string]any{"tasks": []any{"no-such-task"}, "reason": "go"},
	})
	if text, isError := toolText(t, a); !isError || !strings.Contains(text, "no-such-task") {
		t.Errorf("task_retire of an unknown name = %q (error %v), want the tool's error", text, isError)
	}
	other := seedTask(t, e, "needs_foreman", "second")
	a = s.call(4, "tools/call", map[string]any{
		"name":      "task_retire",
		"arguments": map[string]any{"tasks": []any{other}, "reason": "landed by hand"},
	})
	if text, isError := toolText(t, a); isError {
		t.Errorf("task_retire by id errored: %s", text)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", other); state != "retired" {
		t.Errorf("second task state = %q, want retired by id", state)
	}
}

// TestServeCallTaskCancel covers task_cancel's optional reason (§6.2,
// §12.2): a reason reaches the task's task_cancelled_by_amend event
// verbatim with the foreman caller, a call without one is recorded as
// "no reason given", and the reason is part of the minted key while a
// call without one keeps the key it always had.
func TestServeCallTaskCancel(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	given := seedTask(t, e, "needs_foreman", "given")
	bare := seedTask(t, e, "needs_foreman", "bare")
	s := start(t, e)

	why := "superseded by task 274\n\"<b>\""
	a := s.call(1, "tools/call", map[string]any{"name": "task_cancel", "arguments": map[string]any{"task": given, "reason": why}})
	if text, isError := toolText(t, a); isError || !strings.Contains(text, "cancelled") {
		t.Fatalf("task_cancel with a reason = %q (error %v)", text, isError)
	}
	if reason, caller := cancelEvent(t, e, given); reason != why || caller != "foreman" {
		t.Errorf("event = %q by %q, want the reason verbatim by the foreman", reason, caller)
	}
	a = s.call(2, "tools/call", map[string]any{"name": "task_cancel", "arguments": map[string]any{"task": bare}})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("task_cancel without a reason errored: %s", text)
	}
	if reason, _ := cancelEvent(t, e, bare); reason != "no reason given" {
		t.Errorf("event reason = %q, want no reason given", reason)
	}

	if idemKey("task_cancel", taskCancelArgs{Task: 7}) == idemKey("task_cancel", taskCancelArgs{Task: 7, Reason: "r"}) {
		t.Error("the same task with a reason minted the key of the call without")
	}
	if idemKey("task_cancel", taskCancelArgs{Task: 7, Reason: "r"}) == idemKey("task_cancel", taskCancelArgs{Task: 7, Reason: "s"}) {
		t.Error("two reasons minted one key")
	}
	if idemKey("task_cancel", taskCancelArgs{Task: 7}) != idemKey("task_cancel", struct {
		Task int64 `json:"task"`
	}{7}) {
		t.Error("a call without a reason minted another key than before")
	}
}

// TestServeCallTaskRetireRefused covers the tool's error path: a task
// with a landing record is refused, the engine's reason carried as the
// tool's error, and nothing changes.
func TestServeCallTaskRetireRefused(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedTask(t, e, "done", "landed")
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
			VALUES (?, 1, 'main', 'abc123', 'pushed', ?)`, task, seedTS)
		return err
	}); err != nil {
		t.Fatalf("seed the landing: %v", err)
	}
	s := start(t, e)
	a := s.call(1, "tools/call", map[string]any{
		"name":      "task_retire",
		"arguments": map[string]any{"tasks": []any{task}, "reason": "too late"},
	})
	text, isError := toolText(t, a)
	if !isError || !strings.Contains(text, "is landed") {
		t.Errorf("task_retire of a landed task = %q (error %v), want the engine's refusal", text, isError)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "done" {
		t.Errorf("task state after the refusal = %q, want done: nothing was written", state)
	}
}

// seedTask adds a task of the token's project in the named state, with
// a plan name other tools may name it by, and returns its id.
func seedTask(t *testing.T, e *env, state, name string) int64 {
	t.Helper()
	var task int64
	err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'a plan', 'active', ?, ?)`, seedTS, seedTS)
		if err != nil {
			return err
		}
		plan, err := res.LastInsertId()
		if err != nil {
			return err
		}
		res, err = tx.Exec(`INSERT INTO tasks (plan_id, name, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES (?, ?, 'a task', 'the spec', 'go test ./...', 'implement', ?, 'main', '{}', ?, ?)`,
			plan, name, state, seedTS, seedTS)
		if err != nil {
			return err
		}
		return tx.QueryRow("SELECT last_insert_rowid()").Scan(&task)
	})
	if err != nil {
		t.Fatalf("seed the %s task: %v", state, err)
	}
	return task
}

// TestRenderLandRetry renders each of the land retry's four outcomes as
// its own text (#133): the queued land job, the hold's reason verbatim
// with the user's release, the stale base with task_restart, and a
// refusal's reason as the tool's error.
func TestRenderLandRetry(t *testing.T) {
	const hold = "held by rule gate_land: gate_land is ask"
	const stale = "the landing is refused: the base brigada/task-3 is a superseded result of task 3, now on brigada/task-3-r1; restart the task to rebuild on the new base (task_restart)"
	for _, tc := range []struct {
		name    string
		res     api.LandRetryResult
		want    []string
		isError bool
	}{
		{"queued", api.LandRetryResult{Outcome: engine.LandRetryQueued, JobID: 42}, []string{"queued land job 42 for task 7"}, false},
		{"held", api.LandRetryResult{Outcome: engine.LandRetryHeld, Reason: hold},
			[]string{"task 7 is held at the land gate: " + hold, "brigada land approve 7"}, false},
		{"stale_base", api.LandRetryResult{Outcome: engine.LandRetryStaleBase, Reason: stale},
			[]string{"stale base", stale, "task_restart is the way forward"}, false},
		{"refused", api.LandRetryResult{Outcome: engine.LandRetryRefused, Reason: "task 7 already has a landing record (pushed)"},
			[]string{"task 7 already has a landing record (pushed)"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := renderLandRetry(7, tc.res)
			if tc.isError {
				if err == nil {
					t.Fatalf("render = %q, want the refusal as the tool's error", text)
				}
				text = err.Error()
			} else if err != nil {
				t.Fatalf("render: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("render = %q, want it to carry %q", text, want)
				}
			}
		})
	}
}

// TestServeCallLandRetryRefused covers the land_retry tool end to end
// (#133): a task parked by something other than a failed landing is
// refused, the engine's reason carried as the tool's error, and the
// task stays parked with no job.
func TestServeCallLandRetryRefused(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_out_of_rounds", `{"reason":"the task's fix_rounds are spent"}`)
	s := start(t, e)

	a := s.call(1, "tools/call", map[string]any{
		"name":      "land_retry",
		"arguments": map[string]any{"task": task},
	})
	text, isError := toolText(t, a)
	if !isError || !strings.Contains(text, "not by a failed landing") {
		t.Errorf("land_retry = %q (error %v), want the engine's refusal as the tool's error", text, isError)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "needs_foreman" {
		t.Errorf("task state after the refusal = %q, want still parked", state)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 0 {
		t.Errorf("jobs after the refusal = %d, want none", n)
	}
	if !slices.Contains(ToolNames(), "land_retry") {
		t.Errorf("the foreman offer lacks land_retry: %v", ToolNames())
	}
}

// landRetrySeedApprove is a stored approve verdict, the review a landable
// task carries; its findings are long enough to count as substantive.
func landRetrySeedApprove(t *testing.T) string {
	t.Helper()
	verdict, err := json.Marshal(map[string]string{
		"verdict":  "approve",
		"findings": strings.Repeat("the change does what the spec asks and the check covers it. ", 3),
	})
	if err != nil {
		t.Fatalf("encode the verdict: %v", err)
	}
	stored, err := json.Marshal(map[string]string{"result": string(verdict)})
	if err != nil {
		t.Fatalf("encode the stored verdict: %v", err)
	}
	return string(stored)
}

// seedJob inserts a job of the task, returning its id.
func seedJob(t *testing.T, e *env, task int64, kind, status, result string) int64 {
	t.Helper()
	var id int64
	err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
			VALUES (1, ?, ?, ?, 'fresh', '', ?, ?, ?, ?)`,
			task, kind, fmt.Sprintf("task:%d", task), status, result, seedTS, seedTS)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed the %s job: %v", kind, err)
	}
	return id
}

// seedLandRejected parks a task by a rejected push behind a done work job
// and a substantive approve: a task the land rule would land.
func seedLandRejected(t *testing.T, e *env) int64 {
	t.Helper()
	task := seedParked(t, e, "task_land_failed", `{"reason":"push rejected: non-fast-forward"}`)
	seedJob(t, e, task, "work", "done", `{"result":"{\"status\":\"done\",\"commit_message\":\"feat: add the thing\"}"}`)
	seedJob(t, e, task, "review", "done", landRetrySeedApprove(t))
	return task
}

// parkOnLandCheck writes what a land job's failed check writes: the job
// over, the task parked, and the task_land_failed event naming the job.
func parkOnLandCheck(t *testing.T, e *env, task, job int64) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"reason": fmt.Sprintf("the check failed on the landed result (land job %d): --- FAIL: TestFlake", job),
	})
	if err != nil {
		t.Fatalf("encode the event: %v", err)
	}
	err = e.st.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE jobs SET status = 'done' WHERE id = ?", job); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE tasks SET state = 'needs_foreman' WHERE id = ?", task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES ('task_land_failed', 1, ?, ?, ?, ?)`, task, job, string(payload), seedTS)
		return err
	})
	if err != nil {
		t.Fatalf("park the task on its land check: %v", err)
	}
}

// TestServeCallLandRetryEachPark covers the land_retry tool's key: every
// failed land check is a new park and a new call, so each rerun is a new
// land job rather than the first answer replayed, up to the engine's own
// refusal at the cap.
func TestServeCallLandRetryEachPark(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedLandRejected(t, e)
	parkOnLandCheck(t, e, task, seedJob(t, e, task, "land", "running", "{}"))
	s := start(t, e)
	retry := func(id int) (string, bool) {
		t.Helper()
		return toolText(t, s.call(id, "tools/call", map[string]any{
			"name":      "land_retry",
			"arguments": map[string]any{"task": task},
		}))
	}

	seen := map[int64]bool{}
	for i := range 2 {
		text, isError := retry(i + 1)
		job := countOf(t, e, "SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'land' AND status = 'queued'", task)
		if want := fmt.Sprintf("queued land job %d for task %d", job, task); isError || job == 0 || text != want {
			t.Fatalf("land_retry %d = %q (error %v), want %q", i+1, text, isError, want)
		}
		if seen[job] {
			t.Fatalf("land_retry %d queued job %d again", i+1, job)
		}
		seen[job] = true
		parkOnLandCheck(t, e, task, job)
	}
	text, isError := retry(3)
	if !isError || !strings.Contains(text, "3 times") || !strings.Contains(text, "task_restart") {
		t.Errorf("land_retry at the cap = %q (error %v), want the engine's refusal naming 3 times and task_restart", text, isError)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", task); n != 3 {
		t.Errorf("land jobs = %d, want the first and its two reruns", n)
	}
	if state := strOf(t, e, "SELECT state FROM tasks WHERE id = ?", task); state != "needs_foreman" {
		t.Errorf("task state after the refusal = %q, want still parked", state)
	}
}

// TestServeCallLandRetryRefusalNotReplayed: a refusal answers 200, so a
// key shared by two calls would replay it after the task became eligible;
// the second call acts instead.
func TestServeCallLandRetryRefusalNotReplayed(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedLandRejected(t, e)
	live := seedJob(t, e, task, "land", "queued", "{}")
	s := start(t, e)
	args := map[string]any{"name": "land_retry", "arguments": map[string]any{"task": task}}

	text, isError := toolText(t, s.call(1, "tools/call", args))
	if !isError || !strings.Contains(text, "live") {
		t.Fatalf("first land_retry = %q (error %v), want refused on the live job", text, isError)
	}
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE jobs SET status = 'done' WHERE id = ?", live)
		return err
	}); err != nil {
		t.Fatalf("end the live job: %v", err)
	}
	text, isError = toolText(t, s.call(2, "tools/call", args))
	if isError || !strings.HasPrefix(text, "queued land job") {
		t.Errorf("second land_retry = %q (error %v), want queued", text, isError)
	}
}

// TestServeCallTaskRestartContinueStopped covers task_restart's
// continue_stopped (§5.6): the schema names the parameter, and a task
// not parked by a time-capped or stalled run is refused with the
// engine's reason, queuing nothing.
func TestServeCallTaskRestartContinueStopped(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_needs_help", `{"question":"x"}`)
	s := start(t, e)

	var found bool
	for _, tool := range tools {
		if tool.Name != "task_restart" {
			continue
		}
		props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
		p, ok := props["continue_stopped"].(map[string]any)
		found = ok && p["type"] == "boolean" && strings.Contains(p["description"].(string), "refused when the task was not parked by such a run")
	}
	if !found {
		t.Error("task_restart schema lacks a documented boolean continue_stopped")
	}

	a := s.call(1, "tools/call", map[string]any{
		"name":      "task_restart",
		"arguments": map[string]any{"task": task, "continue_stopped": true},
	})
	text, isError := toolText(t, a)
	if !isError || !strings.Contains(text, "not by a time-capped or stalled run") {
		t.Errorf("task_restart continue_stopped = %q (error %t), want the refusal", text, isError)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 0 {
		t.Errorf("jobs after the refusal = %d, want none", n)
	}
}

// TestServeCallTaskCommitMessage covers the task_commit_message tool end
// to end (§7.1): registered, queuing the landing of a task parked for a
// missing message, and refused once the task is no longer parked.
func TestServeCallTaskCommitMessage(t *testing.T) {
	if !slices.Contains(ToolNames(), "task_commit_message") {
		t.Fatalf("the foreman offer lacks task_commit_message: %v", ToolNames())
	}
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_no_commit_message", `{}`)
	seedJob(t, e, task, "work", "done", `{"result":"{}"}`)
	seedJob(t, e, task, "review", "done", landRetrySeedApprove(t))
	s := start(t, e)
	call := func(id int, message string) (string, bool) {
		return toolText(t, s.call(id, "tools/call", map[string]any{
			"name":      "task_commit_message",
			"arguments": map[string]any{"task": task, "message": message},
		}))
	}
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET commit_lines = '["Refs org/r#6"]' WHERE id = ?`, task)
		return err
	}); err != nil {
		t.Fatalf("require a line: %v", err)
	}
	if text, isError := call(3, "feat: by hand"); !isError || !strings.Contains(text, `missing "Refs org/r#6"`) {
		t.Errorf("task_commit_message without the line = %q (error %v), want a refusal naming it", text, isError)
	}
	if text, isError := call(1, "feat: by hand\n\nRefs org/r#6"); isError || !strings.Contains(text, "queued") {
		t.Errorf("task_commit_message = %q (error %v), want the land job queued", text, isError)
	}
	if text, isError := call(2, "feat: again"); !isError || !strings.Contains(text, "is done") {
		t.Errorf("second task_commit_message = %q (error %v), want a refusal naming the state", text, isError)
	}
}

// TestServeCallTaskWait covers the task_wait tool end to end (§6.1,
// §12.2): registered, setting and clearing the link of a parked task, and
// refused for a link §6.1 refuses.
func TestServeCallTaskWait(t *testing.T) {
	if !slices.Contains(ToolNames(), "task_wait") {
		t.Fatalf("the foreman offer lacks task_wait: %v", ToolNames())
	}
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	task := seedParked(t, e, "task_needs_help", `{"question":"q"}`)
	awaited := seedParked(t, e, "task_needs_help", `{"question":"q2"}`)
	s := start(t, e)
	call := func(id int, waitsOn int64) (string, bool) {
		return toolText(t, s.call(id, "tools/call", map[string]any{
			"name":      "task_wait",
			"arguments": map[string]any{"task": task, "waits_on": waitsOn},
		}))
	}
	if text, isError := call(1, awaited); isError || text != fmt.Sprintf("task %d is waiting for task %d to land", task, awaited) {
		t.Errorf("task_wait = %q (error %v), want the link named", text, isError)
	}
	if text, isError := call(2, task); !isError || !strings.Contains(text, "cannot wait for itself") {
		t.Errorf("task_wait on itself = %q (error %v), want a refusal naming why", text, isError)
	}
	if text, isError := call(3, 0); isError || !strings.Contains(text, "waits for no task") {
		t.Errorf("task_wait 0 = %q (error %v), want the link cleared", text, isError)
	}
}

// TestServeCallAskUserPlan: ask_user takes the plan the question is
// about; a plan of another project is the tool's error with nothing
// recorded.
func TestServeCallAskUserPlan(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	seedParked(t, e, "task_needs_help", `{"question":"which API?"}`)
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
				VALUES (2, 'https://example.invalid/other.git', 'main', '{}', 'claude', 'sonnet', '` + seedTS + `', '` + seedTS + `')`,
			`INSERT INTO plans (id, project_id, title, state, created_at, updated_at)
				VALUES (50, 2, 'theirs', 'active', '` + seedTS + `', '` + seedTS + `')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the other project: %v", err)
	}
	s := start(t, e)

	text, isError := toolText(t, s.call(1, "tools/call", map[string]any{
		"name": "ask_user", "arguments": map[string]any{"text": "which format?", "plan": 50},
	}))
	if !isError || !strings.Contains(text, "no such plan") {
		t.Errorf("ask_user of another project's plan = %q (error %v), want the refusal", text, isError)
	}
	if n := countOf(t, e, "SELECT COUNT(*) FROM questions WHERE question = 'which format?'"); n != 0 {
		t.Errorf("questions after the refusal = %d, want 0", n)
	}
	text, isError = toolText(t, s.call(2, "tools/call", map[string]any{
		"name": "ask_user", "arguments": map[string]any{"text": "which format?", "plan": 1},
	}))
	if isError || !strings.Contains(text, "recorded") {
		t.Errorf("ask_user of the project's plan = %q (error %v)", text, isError)
	}
}
