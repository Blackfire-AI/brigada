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
