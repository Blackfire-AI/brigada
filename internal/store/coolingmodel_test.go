package store

import (
	"context"
	"testing"
)

// TestCoolingModelMigrationPreservesOldCooling opens a store built by the
// migrations before cooling_model: existing quota state and deadlines carry
// over, and their new model marks are empty, meaning the whole scope.
func TestCoolingModelMigrationPreservesOldCooling(t *testing.T) {
	path, db := openBeforeMigration(t, "agent_cooling_model")
	runner := insertRunner(t, db)
	until := "2026-11-01T00:00:00Z"
	agent := insertID(t, db, `INSERT INTO agents (runner_id, adapter, harness, model, family, account, classes, health, cooling_until, created_at, updated_at)
		VALUES (?, 'claude', 'claude', 'opus', 'anthropic', 'work', '["implement"]', 'ready', ?, ?, ?)`, runner, until, ts, ts)
	if err := db.Close(); err != nil {
		t.Fatalf("close raw store: %v", err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT COALESCE(cooling_until, '') FROM agents WHERE id = ?", agent); got != until {
		t.Errorf("cooling_until = %q, want %q", got, until)
	}
	if got := queryString(t, s.db, "SELECT cooling_model FROM agents WHERE id = ?", agent); got != "" {
		t.Errorf("cooling_model = %q, want empty for old whole-scope cooling", got)
	}
	if v, err := s.userVersion(context.Background()); err != nil || v != schemaVersion(t) {
		t.Errorf("user_version = %d, %v; want %d", v, err, schemaVersion(t))
	}
}
