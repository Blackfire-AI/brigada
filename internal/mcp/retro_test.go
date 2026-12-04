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
