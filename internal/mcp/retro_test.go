package mcp

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// TestServeCallPlanCreateRetro: plan_create carries a task's retro mark
// to the engine (§14.1): refused with no open offer, taken and bound to
// the offer once one is open.
func TestServeCallPlanCreateRetro(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	s := start(t, e)
	retro := map[string]any{"title": "retro", "tasks": []any{map[string]any{"spec": "look at the misses", "retro": true}}}

	a := s.call(1, "tools/call", map[string]any{"name": "plan_create", "arguments": retro})
	if text, isError := toolText(t, a); !isError || !strings.Contains(text, "no retro offer is open") {
		t.Fatalf("retro with no offer = %q (error %v), want the refusal", text, isError)
	}

	// An offer over a settled task of the project.
	a = s.call(2, "tools/call", map[string]any{"name": "plan_create", "arguments": map[string]any{
		"title": "work", "tasks": []any{map[string]any{"name": "done-work", "spec": "some work"}}}})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("plan_create: %s", text)
	}
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		var id, project int64
		if err := tx.QueryRow(`SELECT t.id, p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.name = 'done-work'`).Scan(&id, &project); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET state = 'retired', settled_at = '2026-01-01T00:00:00.000000000Z' WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (?, ?, '2026-01-01T00:00:00.000000000Z')`,
			project, fmt.Sprintf(`[{"task_id":%d,"flags":["needs_help"]}]`, id))
		return err
	}); err != nil {
		t.Fatalf("seed the offer: %v", err)
	}

	a = s.call(3, "tools/call", map[string]any{"name": "plan_create", "arguments": retro})
	if text, isError := toolText(t, a); isError {
		t.Fatalf("retro with an open offer errored: %s", text)
	}
	var bound int64
	if err := e.st.View(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT COUNT(*) FROM retro_offers o JOIN tasks t ON t.id = o.retro_task_id WHERE t.retro = 1`).Scan(&bound)
	}); err != nil || bound != 1 {
		t.Errorf("offers bound to a retro task = %d (%v), want 1", bound, err)
	}
}

// seedRetroRecord gives project 1 a retired, flagged task, an open
// offer over it and the four retro events of the timeline (§14.5). The
// CLI's test (cmd/brigada) seeds the same record and expects the same
// lines, so the two surfaces read one feature.
func seedRetroRecord(t *testing.T, e *env) (plan, task int64) {
	t.Helper()
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at) VALUES (1, 'flaky work', 'done', ?, ?)`, seedTS, seedTS)
		if err != nil {
			return err
		}
		plan, _ = res.LastInsertId()
		res, err = tx.Exec(`INSERT INTO tasks (plan_id, title, spec, class, state, base_ref, caps, skills, settled_at, created_at, updated_at)
			VALUES (?, 'fix the parser', 'the spec', 'implement', 'retired', 'main', '{}', '[{"name":"go"}]', ?, ?, ?)`, plan, seedTS, seedTS, seedTS)
		if err != nil {
			return err
		}
		task, _ = res.LastInsertId()
		if _, err := tx.Exec(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (1, ?, '2026-11-01T10:00:00.000000000Z')`,
			fmt.Sprintf(`[{"task_id":%d,"flags":["needs_help","discoveries"]}]`, task)); err != nil {
			return err
		}
		for _, ev := range []struct {
			kind    string
			task    any
			payload string
		}{
			{"retro_lapsed", nil, fmt.Sprintf(`{"plan":%d,"tasks":[%d]}`, plan, task)},
			{"retro_offered", nil, fmt.Sprintf(`{"plan":%d,"tasks":[%d],"count":1,"reason":"task %d \"fix the parser\"; skills: go; flags: needs_help, discoveries"}`, plan, task, task)},
			{"retro_applied", task, `{"commit":"c0ffee1234567890","reason":"applied instructions.worker","retro_texts":[{"key":"instructions.worker","old":"aaaaaaaaaaaaaaaa","new":"bbbbbbbbbbbbbbbb"}]}`},
			{"retro_apply_failed", task, `{"commit":"c0ffee1234567890","reason":"the retro's texts were not applied: the landing carried no texts for the retro"}`},
		} {
			if _, err := tx.Exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES (?, 1, ?, ?, ?)`,
				ev.kind, ev.task, ev.payload, seedTS); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the retro record: %v", err)
	}
	return plan, task
}

// TestServeCallStatusAndHistoryShowTheRetro: the status tool shows the
// open offer with its tasks and flags, and the history tool the retro
// events — an offer with its tasks and flags, an application with its
// commit and digests (§14.5) — in the lines `brigada status` and
// `brigada history --raw` print.
func TestServeCallStatusAndHistoryShowTheRetro(t *testing.T) {
	e := newEnv(t)
	plan, task := seedRetroRecord(t, e)
	s := start(t, e)

	a := s.call(1, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{}})
	text, isError := toolText(t, a)
	if isError {
		t.Fatalf("status errored: %s", text)
	}
	for _, want := range []string{
		"retro offer (project #1): 1 flagged task, offered 2026-11-01T10:00:00.000000000Z; plan_create with one retro task takes it\n",
		fmt.Sprintf("  task #%d fix the parser skills:go flags:needs_help,discoveries\n", task),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}

	a = s.call(2, "tools/call", map[string]any{"name": "history", "arguments": map[string]any{}})
	if text, isError = toolText(t, a); isError {
		t.Fatalf("history errored: %s", text)
	}
	for _, want := range []string{
		fmt.Sprintf(`retro_offered project 1: plan=%d tasks=%d count=1 reason=task %d "fix the parser"; skills: go; flags: needs_help, discoveries`, plan, task, task),
		fmt.Sprintf("retro_lapsed project 1: plan=%d tasks=%d", plan, task),
		fmt.Sprintf("retro_applied task %d: commit=c0ffee1234567890 texts=instructions.worker:aaaaaaaaaaaa->bbbbbbbbbbbb reason=applied instructions.worker", task),
		fmt.Sprintf("retro_apply_failed task %d: commit=c0ffee1234567890 reason=the retro's texts were not applied", task),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("history lacks %q:\n%s", want, text)
		}
	}
}

// TestServeCallRetroDecline: retro_decline ends the open offer with the
// foreman's reason (§12.2, §14.1): status stops showing it, history
// records it, a repeat with no open offer is refused ('no retro offer is
// open'), and a newer offer seeded since is declined by the same reason —
// no idempotency key is sent, so nothing replays an earlier decline over
// it — and a further repeat is refused again.
func TestServeCallRetroDecline(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	_, task := seedRetroRecord(t, e)
	s := start(t, e)
	id := 0
	call := func(name string, args map[string]any) (string, bool) {
		id++
		return toolText(t, s.call(id, "tools/call", map[string]any{"name": name, "arguments": args}))
	}

	if text, isError := call("retro_decline", map[string]any{"reason": "  "}); !isError || !strings.Contains(text, "reason is required") {
		t.Fatalf("decline with a blank reason = %q (error %v), want the refusal", text, isError)
	}
	args := map[string]any{"reason": "the runner was at fault"}
	text, isError := call("retro_decline", args)
	if want := fmt.Sprintf("retro offer declined: its tasks #%d are never offered again", task); isError || text != want {
		t.Fatalf("retro_decline = %q (error %v), want %q", text, isError, want)
	}
	if text, isError = call("status", map[string]any{}); isError || strings.Contains(text, "retro offer (project") {
		t.Errorf("status after the decline = %q (error %v), want no offer", text, isError)
	}
	want := fmt.Sprintf("retro_declined project 1: tasks=%d reason=the runner was at fault", task)
	if text, isError = call("history", map[string]any{}); isError || !strings.Contains(text, want) {
		t.Errorf("history lacks %q (error %v):\n%s", want, isError, text)
	}
	if text, isError = call("retro_decline", args); !isError || !strings.Contains(text, "no retro offer is open") {
		t.Errorf("repeat decline with no offer = %q (error %v), want the refusal", text, isError)
	}
	other := map[string]any{"reason": "still not worth one"}
	if text, isError = call("retro_decline", other); !isError || !strings.Contains(text, "no retro offer is open") {
		t.Errorf("decline with no offer = %q (error %v), want the refusal", text, isError)
	}

	// A newer offer: the same reason declines it — no key is sent, so
	// nothing replays an earlier decline over it.
	if err := e.st.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (1, ?, ?)`,
			fmt.Sprintf(`[{"task_id":%d,"flags":["needs_help"]}]`, task), seedTS)
		return err
	}); err != nil {
		t.Fatalf("seed the newer offer: %v", err)
	}
	if text, isError = call("retro_decline", args); isError || text != fmt.Sprintf("retro offer declined: its tasks #%d are never offered again", task) {
		t.Errorf("same reason over a newer offer = %q (error %v), want the decline of the newer offer", text, isError)
	}
	if text, isError = call("status", map[string]any{}); isError || strings.Contains(text, "retro offer (project") {
		t.Errorf("status after the decline = %q (error %v), want no offer", text, isError)
	}
	if text, isError = call("history", map[string]any{}); isError || !strings.Contains(text, want) {
		t.Errorf("history lacks %q (error %v):\n%s", want, isError, text)
	}
	if text, isError = call("retro_decline", args); !isError || !strings.Contains(text, "no retro offer is open") {
		t.Errorf("further repeat with no offer = %q (error %v), want the refusal", text, isError)
	}
}

// TestServeCallRetroMark: retro_mark records the mark on the task (§12.2,
// §14.1): status shows it on the task, history carries the reason, a
// repeated call records one mark, and the refusals reach the caller.
func TestServeCallRetroMark(t *testing.T) {
	e := newEnvToken(t, foremanTokenFile, "foreman-secret-9")
	_, task := seedRetroRecord(t, e)
	s := start(t, e)
	id := 0
	call := func(name string, args map[string]any) (string, bool) {
		id++
		return toolText(t, s.call(id, "tools/call", map[string]any{"name": name, "arguments": args}))
	}

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"reason": "r"}, "task is required"},
		{map[string]any{"task": task, "reason": "  "}, "reason is required"},
		{map[string]any{"task": task, "reason": strings.Repeat("a", 513)}, "512-byte bound"},
		{map[string]any{"task": task + 99, "reason": "r"}, "not found"},
	} {
		if text, isError := call("retro_mark", tc.args); !isError || !strings.Contains(text, tc.want) {
			t.Errorf("retro_mark %v = %q (error %v), want %q", tc.args, text, isError, tc.want)
		}
	}
	args := map[string]any{"task": task, "reason": "the texts misled"}
	want := fmt.Sprintf("task #%d marked for a retro: it counts as flagged once it settles", task)
	for range 2 {
		if text, isError := call("retro_mark", args); isError || text != want {
			t.Fatalf("retro_mark = %q (error %v), want %q", text, isError, want)
		}
	}
	text, isError := call("status", map[string]any{})
	if isError || !strings.Contains(text, fmt.Sprintf("task #%d retired fix the parser skills:go  marked\n", task)) {
		t.Errorf("status lacks the mark (error %v):\n%s", isError, text)
	}
	line := fmt.Sprintf("retro_marked task %d: reason=the texts misled", task)
	if text, isError = call("history", map[string]any{}); isError || strings.Count(text, line) != 1 {
		t.Errorf("history holds %q %d times (error %v), want once:\n%s", line, strings.Count(text, line), isError, text)
	}
}
