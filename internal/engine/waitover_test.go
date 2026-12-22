package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// waitOverRows reads the wait_over events as task:waits_on:ended
// strings, in event order.
func (e *env) waitOverRows() []string {
	e.t.Helper()
	var out []string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT task_id || ':' || json_extract(payload, '$.waits_on') || ':' || json_extract(payload, '$.ended')
			FROM events WHERE kind = ? ORDER BY id`, evWaitOver)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatalf("read the wait_over events: %v", err)
	}
	return out
}

// parkOn parks a fresh task of the plan at needs_foreman, the way a plan
// rule parks one, and links it to awaited with task_wait.
func (e *env) parkOn(awaited int64) int64 {
	e.t.Helper()
	task := e.addTask("{}")
	e.exec("UPDATE tasks SET state = ? WHERE id = ?", taskNeedsForeman, task)
	e.addTaskEvent(task, e.project, evTaskPlanHeld, `{"status":"needs_foreman","reason":"held"}`)
	if err := e.eng.SetTaskWait(e.ctx, e.project, task, awaited); err != nil {
		e.t.Fatalf("SetTaskWait(%d, %d) = %v", task, awaited, err)
	}
	return task
}

// TestWaitOverPlan153 is the case the link was built for (§6.1, §4.2,
// §10): task A parks with waits_on B; while B has not landed A is a
// foreman hold and raises no task_unattended, even once a done turn left
// it parked; B lands, and one wait_over wakes the foreman once; a done
// turn that leaves A parked returns it to the user with exactly one fresh
// task_unattended.
func TestWaitOverPlan153(t *testing.T) {
	e := newEnv(t)
	b := e.addTask("{}")
	e.parkWaiting(fmt.Sprint(b))
	if n := e.foremanJobs(); n != 1 {
		t.Fatalf("foreman turns after the park = %d, want 1", n)
	}
	it, ok := e.taskItem()
	if !ok || !it.ForemanHolds || it.Reason != WaitingText(b) {
		t.Fatalf("A's entry = %+v (%t), want a foreman hold reading %q", it, ok, WaitingText(b))
	}
	e.complete(e.leaseForeman(), Completion{Result: `{"status":"done"}`})
	e.rewake()
	if it, ok := e.taskItem(); !ok || !it.ForemanHolds {
		t.Errorf("A after a done turn = %+v (%t), want still a foreman hold while B has not landed", it, ok)
	}
	if n := e.countEvents(evTaskUnattended); n != 0 {
		t.Errorf("task_unattended while A waits = %d, want none", n)
	}

	e.trailerOK(b)
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(b, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(e.waitOverRows(), ","), fmt.Sprintf("%d:%d:landed", e.task, b); got != want {
		t.Fatalf("wait_over events = %s, want %s", got, want)
	}
	if n := e.int(`SELECT COUNT(*) FROM foreman_inbox i JOIN events ev ON ev.id = i.event_id WHERE ev.kind = ?`, evWaitOver); n != 1 {
		t.Errorf("wait_over inbox rows = %d, want 1", n)
	}
	if n := e.foremanJobs(); n != 2 {
		t.Fatalf("foreman turns after the landing = %d, want one more", n)
	}
	if it, ok := e.taskItem(); !ok || !it.ForemanHolds {
		t.Errorf("A while the wait_over turn is live = %+v (%t), want a foreman hold", it, ok)
	}
	// A repeat report and a sweep owe nothing more.
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(b, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.Sweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.countEvents(evWaitOver); n != 1 {
		t.Errorf("wait_over events after a repeat = %d, want 1", n)
	}

	e.complete(e.leaseForeman(), Completion{Result: `{"status":"done"}`})
	e.rewake()
	if it, ok := e.taskItem(); !ok || it.ForemanHolds {
		t.Errorf("A after the turn left it parked = %+v (%t), want the user's", it, ok)
	}
	if n := e.countEvents(evTaskUnattended); n != 1 {
		t.Errorf("task_unattended after the wait_over turn = %d, want exactly 1", n)
	}
	if p, ok := e.eventPayloadOf(evTaskUnattended); !ok || p.ParkKind != evWaitOver ||
		p.Reason != fmt.Sprintf("task %d, which it waited for, landed", b) {
		t.Errorf("task_unattended = %+v, want the wait_over's kind and words", p)
	}
	if text := wakeEventText(evWaitOver, fmt.Sprintf(`{"waits_on":%d,"ended":"landed"}`, b)); text != fmt.Sprintf("task %d, which it waited for, landed", b) {
		t.Errorf("wake text = %q", text)
	}
}

// TestWaitOverEndings: a wait_over names how the awaited task ended —
// cancelled by an amendment, retired, failed by any path (the sweep
// catches a state no hook wrote) — and each wakes the foreman.
func TestWaitOverEndings(t *testing.T) {
	cases := []struct {
		ended string
		end   func(e *env, b int64)
	}{
		{"cancelled", func(e *env, b int64) {
			if _, err := e.eng.AmendPlan(e.ctx, e.project, e.plan, PlanAmendment{
				Cancel: []PlanCancel{{Task: fmt.Sprint(b), Reason: "superseded"}}, Caller: "foreman"}); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"retired", func(e *env, b int64) {
			if _, err := e.eng.Retire(e.ctx, e.project, []int64{b}, "done elsewhere", "foreman"); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"failed", func(e *env, b int64) {
			e.exec("UPDATE tasks SET state = 'failed' WHERE id = ?", b)
			if _, err := e.eng.Sweep(e.ctx); err != nil {
				e.t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.ended, func(t *testing.T) {
			e := newEnv(t)
			b := e.addTask("{}")
			e.parkWaiting(fmt.Sprint(b))
			e.complete(e.leaseForeman(), Completion{Result: `{"status":"done"}`})
			tc.end(e, b)
			if got, want := strings.Join(e.waitOverRows(), ","), fmt.Sprintf("%d:%d:%s", e.task, b, tc.ended); got != want {
				t.Fatalf("wait_over events = %s, want %s", got, want)
			}
			if n := e.liveForeman(); n != 1 {
				t.Errorf("live foreman turns = %d, want the wait_over's wake", n)
			}
			st, err := e.eng.Status(e.ctx, e.project)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range st.Plans {
				for _, task := range p.Tasks {
					if task.ID == e.task && (task.WaitOver == nil || task.WaitOver.Ended != tc.ended) {
						t.Errorf("status WaitOver = %+v, want ended %s", task.WaitOver, tc.ended)
					}
				}
			}
		})
	}
}

// TestWaitOverSeveralWaiters: two tasks waiting on one get one wait_over
// each, each with its own inbox row naming both tasks; the wake batches
// them into one turn.
func TestWaitOverSeveralWaiters(t *testing.T) {
	e := newEnv(t)
	b := e.addTask("{}")
	first, second := e.parkOn(b), e.parkOn(b)
	if _, err := e.eng.Retire(e.ctx, e.project, []int64{b}, "not needed", "foreman"); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d:%d:retired,%d:%d:retired", first, b, second, b)
	if got := strings.Join(e.waitOverRows(), ","); got != want {
		t.Fatalf("wait_over events = %s, want %s", got, want)
	}
	if n := e.int(`SELECT COUNT(*) FROM foreman_inbox i JOIN events ev ON ev.id = i.event_id WHERE ev.kind = ?`, evWaitOver); n != 2 {
		t.Errorf("wait_over inbox rows = %d, want 2", n)
	}
	if n := e.foremanJobs(); n != 1 {
		t.Errorf("foreman turns = %d, want the two causes in one turn", n)
	}
}

// TestWaitOverForALinkOnAnEndedTask: a link that names a task already
// ended — set past the tool's check — gets its wait_over at once, from
// the sweep.
func TestWaitOverForALinkOnAnEndedTask(t *testing.T) {
	e := newEnv(t)
	b := e.addTask("{}")
	e.parkWaiting("")
	e.exec("UPDATE tasks SET state = 'cancelled' WHERE id = ?", b)
	e.exec("UPDATE tasks SET waits_on = ? WHERE id = ?", b, e.task)
	if _, err := e.eng.Sweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(e.waitOverRows(), ","), fmt.Sprintf("%d:%d:cancelled", e.task, b); got != want {
		t.Errorf("wait_over events = %s, want %s", got, want)
	}
}

// TestWaitCyclesRefused: a link is refused when the awaited task's own
// standing links lead back to the parked task, or when the awaited task
// depends on the parked one (§6.1) — through the tool, and from a
// worker's waits_on, which then parks a plain needs_help saying why.
func TestWaitCyclesRefused(t *testing.T) {
	refused := func(e *env, task, waitsOn int64, want string) {
		e.t.Helper()
		err := e.eng.SetTaskWait(e.ctx, e.project, task, waitsOn)
		var r TaskWaitRefusal
		if !errors.As(err, &r) || !strings.Contains(r.Reason, want) {
			e.t.Errorf("SetTaskWait(%d, %d) = %v, want a refusal naming %q", task, waitsOn, err, want)
		}
	}
	t.Run("link chain", func(t *testing.T) {
		e := newEnv(t)
		middle := e.parkOn(e.task)
		last := e.parkOn(middle)
		p := e.parkWaiting(fmt.Sprint(last))
		if p.WaitsOn != 0 || !strings.Contains(p.WaitsOnRefused, "would make a cycle") {
			t.Errorf("parking event = %+v, want the cycle refused", p)
		}
		refused(e, e.task, last, "would make a cycle")
		refused(e, e.task, middle, "would make a cycle")
	})
	t.Run("dependency", func(t *testing.T) {
		e := newEnv(t)
		direct := e.addTask("{}")
		e.exec("INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)", e.plan, direct, e.task)
		through := e.addTask("{}")
		e.exec("INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)", e.plan, through, direct)
		p := e.parkWaiting(fmt.Sprint(through))
		if p.WaitsOn != 0 || !strings.Contains(p.WaitsOnRefused, "could never land") {
			t.Errorf("parking event = %+v, want the dependency refused", p)
		}
		refused(e, e.task, direct, "could never land")
		refused(e, e.task, through, "could never land")
		if got := e.link(); got != 0 {
			t.Errorf("link = %d, want none", got)
		}
	})
}
