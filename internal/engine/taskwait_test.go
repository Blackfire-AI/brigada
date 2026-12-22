package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// otherProjectTask seeds a task in a second project and returns its id.
func (e *env) otherProjectTask() int64 {
	e.t.Helper()
	var task int64
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/other.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, seedTS, seedTS)
		if err != nil {
			return err
		}
		project, _ := res.LastInsertId()
		res, err = tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'another plan', 'active', ?, ?)`, project, seedTS, seedTS)
		if err != nil {
			return err
		}
		plan, _ := res.LastInsertId()
		res, err = tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES (?, 'a foreign task', 'the spec', 'go test ./...', 'implement', 'ready', 'main', '{}', ?, ?)`, plan, seedTS, seedTS)
		if err != nil {
			return err
		}
		task, err = res.LastInsertId()
		return err
	}); err != nil {
		e.t.Fatalf("seed another project's task: %v", err)
	}
	return task
}

// parkWaiting runs the env's task to a needs_help result carrying
// waitsOn verbatim as its waits_on, and returns the parking event.
func (e *env) parkWaiting(waitsOn string) eventPayload {
	e.t.Helper()
	e.submit(e.work())
	g := e.leaseAny(e.runner1)
	if g == nil {
		e.t.Fatal("the work job was not leased")
	}
	block := `{"status":"needs_help","question":"which API?"`
	if waitsOn != "" {
		block += `,"waits_on":` + waitsOn
	}
	e.complete(g, Completion{Result: block + "}"})
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		e.t.Fatalf("task state = %q, want needs_foreman", state)
	}
	p, ok := e.eventPayloadOf(evTaskNeedsHelp)
	if !ok {
		e.t.Fatal("no task_needs_help event")
	}
	return p
}

// link reads the env's task's stored link, 0 for none.
func (e *env) link() int64 {
	e.t.Helper()
	return e.int("SELECT COALESCE(waits_on, 0) FROM tasks WHERE id = ?", e.task)
}

// TestWorkerWaitsOn: a needs_help result's waits_on (§5.4) is stored as
// the park's link when §6.1 allows it, and a refused one parks the task
// as a plain needs_help whose event says why.
func TestWorkerWaitsOn(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		e := newEnv(t)
		other := e.addTask("{}")
		p := e.parkWaiting(fmt.Sprint(other))
		if p.WaitsOn != other || p.WaitsOnRefused != "" || p.Question != "which API?" {
			t.Errorf("parking event = %+v, want the link to %d and the question", p, other)
		}
		if got := e.link(); got != other {
			t.Errorf("stored link = %d, want %d", got, other)
		}
		if text := wakeEventText(evTaskNeedsHelp, mustJSONPayload(t, p)); !strings.Contains(text, WaitingText(other)) {
			t.Errorf("wake text = %q, want the link named", text)
		}
	})
	t.Run("none", func(t *testing.T) {
		for _, waitsOn := range []string{"", "null", "0"} {
			e := newEnv(t)
			if p := e.parkWaiting(waitsOn); p.WaitsOn != 0 || p.WaitsOnRefused != "" {
				t.Errorf("waits_on %q: parking event = %+v, want no link and no refusal", waitsOn, p)
			}
			if got := e.link(); got != 0 {
				t.Errorf("waits_on %q: stored link = %d, want none", waitsOn, got)
			}
		}
	})
	refusals := []struct {
		name  string
		setup func(e *env) string
		want  string
	}{
		{"other project", func(e *env) string { return fmt.Sprint(e.otherProjectTask()) }, "belongs to project"},
		{"self", func(e *env) string { return fmt.Sprint(e.task) }, "cannot wait for itself"},
		{"unknown id", func(e *env) string { return "9999" }, "no such task 9999"},
		{"not an id", func(e *env) string { return `"twelve"` }, "is not a task id"},
		{"cancelled", func(e *env) string {
			other := e.addTask("{}")
			e.exec("UPDATE tasks SET state = 'cancelled' WHERE id = ?", other)
			return fmt.Sprint(other)
		}, "it is cancelled"},
		{"failed", func(e *env) string {
			other := e.addTask("{}")
			e.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", other)
			return fmt.Sprint(other)
		}, "it is failed"},
		{"retired", func(e *env) string {
			other := e.addTask("{}")
			e.exec("UPDATE tasks SET state = 'retired' WHERE id = ?", other)
			return fmt.Sprint(other)
		}, "it is retired"},
		{"landed", func(e *env) string {
			other := e.addTask("{}")
			e.exec("UPDATE tasks SET state = 'done' WHERE id = ?", other)
			e.exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
				VALUES (?, ?, 'main', 'abc123', 'pushed', ?)`, other, e.project, seedTS)
			return fmt.Sprint(other)
		}, "it landed"},
	}
	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			p := e.parkWaiting(tt.setup(e))
			if p.WaitsOn != 0 || !strings.Contains(p.WaitsOnRefused, tt.want) || p.Question != "which API?" {
				t.Errorf("parking event = %+v, want a plain needs_help refusing the link with %q", p, tt.want)
			}
			if got := e.link(); got != 0 {
				t.Errorf("stored link = %d, want none", got)
			}
		})
	}
}

// mustJSONPayload is p as the stored payload JSON.
func mustJSONPayload(t *testing.T, p eventPayload) string {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestWaitsOnEndsLeavingNeedsForeman: the link ends when the task leaves
// needs_foreman (§6.1), on every path out: an answer, a restart, a
// cancel and a retirement.
func TestWaitsOnEndsLeavingNeedsForeman(t *testing.T) {
	paths := []struct {
		name string
		out  func(e *env) error
	}{
		{"answer", func(e *env) error { _, err := e.eng.Answer(e.ctx, e.project, e.task, "use v2"); return err }},
		{"restart", func(e *env) error { _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "again"); return err }},
		{"cancel", func(e *env) error {
			_, err := e.eng.AmendPlan(e.ctx, e.project, e.plan, PlanAmendment{
				Cancel: []PlanCancel{{Task: fmt.Sprint(e.task), Reason: "superseded"}}, Caller: "foreman"})
			return err
		}},
		{"retire", func(e *env) error {
			_, err := e.eng.Retire(e.ctx, e.project, []int64{e.task}, "landed elsewhere", "foreman")
			return err
		}},
	}
	for _, tt := range paths {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			other := e.addTask("{}")
			e.parkWaiting(fmt.Sprint(other))
			if got := e.link(); got != other {
				t.Fatalf("stored link = %d, want %d", got, other)
			}
			if err := tt.out(e); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state == taskNeedsForeman {
				t.Fatalf("%s left the task at needs_foreman", tt.name)
			}
			if got := e.link(); got != 0 {
				t.Errorf("link after %s = %d, want none", tt.name, got)
			}
		})
	}
}

// TestSetTaskWait: task_wait (§12.2) sets and clears the link of a task
// parked at needs_foreman, records task_wait, and refuses as §6.1 says
// and for a task that is not parked there.
func TestSetTaskWait(t *testing.T) {
	e := newEnv(t)
	other := e.addTask("{}")
	refused := func(project, task, waitsOn int64, want string) {
		t.Helper()
		err := e.eng.SetTaskWait(e.ctx, project, task, waitsOn)
		var r TaskWaitRefusal
		if !errors.As(err, &r) || !strings.Contains(r.Reason, want) {
			t.Errorf("SetTaskWait(%d, %d) = %v, want a refusal naming %q", task, waitsOn, err, want)
		}
	}
	refused(e.project, e.task, other, "not parked at needs_foreman")
	e.parkWaiting("")

	refused(e.project+1, e.task, other, "belongs to project")
	refused(e.project, 9999, other, "no such task 9999")
	refused(e.project, e.task, e.task, "cannot wait for itself")
	refused(e.project, e.task, 9999, "no such task 9999")
	refused(e.project, e.task, -3, "no such task -3")
	refused(e.project, e.task, e.otherProjectTask(), "belongs to project")
	ended := e.addTask("{}")
	e.exec("UPDATE tasks SET state = 'cancelled' WHERE id = ?", ended)
	refused(e.project, e.task, ended, "it is cancelled")
	if got := e.link(); got != 0 {
		t.Fatalf("link after the refusals = %d, want none", got)
	}

	if err := e.eng.SetTaskWait(e.ctx, e.project, e.task, other); err != nil {
		t.Fatalf("SetTaskWait = %v", err)
	}
	if got := e.link(); got != other {
		t.Errorf("link = %d, want %d", got, other)
	}
	if p, ok := e.eventPayloadOf(evTaskWait); !ok || p.WaitsOn != other {
		t.Errorf("task_wait = %+v (%t), want the link to %d", p, ok, other)
	}
	if err := e.eng.SetTaskWait(e.ctx, e.project, e.task, 0); err != nil {
		t.Fatalf("SetTaskWait(0) = %v", err)
	}
	if got := e.link(); got != 0 {
		t.Errorf("link after the clear = %d, want none", got)
	}
	if p, ok := e.eventPayloadOf(evTaskWait); !ok || p.WaitsOn != 0 {
		t.Errorf("clearing task_wait = %+v (%t), want no link", p, ok)
	}
}

// TestStatusShowsWaitsOn: status carries a park's link on the parked
// task (§6.1) and none once the link is cleared.
func TestStatusShowsWaitsOn(t *testing.T) {
	e := newEnv(t)
	other := e.addTask("{}")
	e.parkWaiting(fmt.Sprint(other))
	waitsOn := func() int64 {
		t.Helper()
		st, err := e.eng.Status(e.ctx, e.project)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range st.Plans {
			for _, task := range p.Tasks {
				if task.ID == e.task {
					return task.WaitsOn
				}
			}
		}
		t.Fatal("the parked task is not in the status")
		return 0
	}
	if got := waitsOn(); got != other {
		t.Errorf("status WaitsOn = %d, want %d", got, other)
	}
	if err := e.eng.SetTaskWait(e.ctx, e.project, e.task, 0); err != nil {
		t.Fatal(err)
	}
	if got := waitsOn(); got != 0 {
		t.Errorf("status WaitsOn after the clear = %d, want 0", got)
	}
}

// TestWakeTextWaitsOn: the foreman's wake reads a parking needs_help's
// link or why the worker's waits_on was refused after the question, and
// the question alone when the park carries neither (§4.2).
func TestWakeTextWaitsOn(t *testing.T) {
	for _, tt := range []struct{ payload, want string }{
		{`{"question":"which API? ","waits_on":9}`, "which API?  (waiting for task 9 to land)"},
		{`{"question":"which API?","waits_on_refused":"no such task 9"}`, "which API? (waits_on refused: no such task 9)"},
		{`{"waits_on":9}`, "(waiting for task 9 to land)"},
		{`{"question":"which API? "}`, "which API? "},
	} {
		if got := wakeEventText(evTaskNeedsHelp, tt.payload); got != tt.want {
			t.Errorf("wake text of %s = %q, want %q", tt.payload, got, tt.want)
		}
	}
}

// TestWaitsOnEndsOnEveryExit: a task_wait link can sit on any park
// (§12.2), and it ends on the exits that return a parked task to done
// too (§6.1): the hand-landing settlement (§7.1) and task_commit_message.
func TestWaitsOnEndsOnEveryExit(t *testing.T) {
	t.Run("hand landing", func(t *testing.T) {
		e := newEnv(t)
		e.parkSettleFixture(evReviewNoVerdict, `{"reason":"no verdict"}`)
		// Not the fixture's dependent: a link to it is a cycle (§6.1).
		other := e.addTask("{}")
		if err := e.eng.SetTaskWait(e.ctx, e.project, e.task, other); err != nil {
			t.Fatalf("SetTaskWait = %v", err)
		}
		if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
			t.Fatal(err)
		}
		if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
			t.Fatalf("task state = %q, want done", state)
		}
		if got := e.link(); got != 0 {
			t.Errorf("link after the hand landing = %d, want none", got)
		}
	})
	t.Run("commit message", func(t *testing.T) {
		e := newEnv(t)
		other := e.addTask("{}")
		e.exec("UPDATE tasks SET state = 'needs_foreman' WHERE id = ?", e.task)
		e.addTaskEvent(e.task, e.project, evTaskNoCommitMessage, `{}`)
		if err := e.eng.SetTaskWait(e.ctx, e.project, e.task, other); err != nil {
			t.Fatalf("SetTaskWait = %v", err)
		}
		if _, err := e.eng.SetCommitMessage(e.ctx, e.project, e.task, "feat: by hand"); err != nil {
			t.Fatalf("SetCommitMessage = %v", err)
		}
		if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
			t.Fatalf("task state = %q, want done", state)
		}
		if got := e.link(); got != 0 {
			t.Errorf("link after task_commit_message = %d, want none", got)
		}
	})
}
