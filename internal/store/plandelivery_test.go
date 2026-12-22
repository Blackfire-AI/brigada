package store

import (
	"testing"
)

// TestPlanDeliveryRequestMigration pins 0110 on a store built before it:
// its plans survive with no delivery request, a new plan names a
// delivery request's message, and the reference refuses a message the
// store does not hold.
func TestPlanDeliveryRequestMigration(t *testing.T) {
	path, db := buildBefore(t, "plan_delivery_request", 109)
	project := insertProject(t, db)
	old := insertPlan(t, db, project)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM plans WHERE id = ? AND delivery_request IS NULL", old); got != 1 {
		t.Errorf("the old plan after the upgrade: %d rows with no delivery request, want 1", got)
	}
	a, err := insertRole(s.db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	role, _ := a.LastInsertId()
	event := insertID(t, s.db, "INSERT INTO events (kind, project_id, created_at) VALUES ('role_delivery_request', ?, ?)", project, ts)
	exec(t, s.db, `INSERT INTO role_messages (id, conversation, from_role_id, from_address, to_role_id, to_address,
		kind, body, ask, deadline, source, state, origin, event_id, created_at)
		VALUES (1, 1, ?, 'p/a', NULL, 'p/foreman', 'request', 'words', 'a spec', '2027-01-01T00:00:00Z', 'the user', 'open', 'engine', ?, ?)`,
		role, event, ts)
	plan := insertID(t, s.db, `INSERT INTO plans (project_id, title, state, delivery_request, created_at, updated_at)
		VALUES (?, 'answers', 'pending_approval', 1, ?, ?)`, project, ts, ts)
	if got := queryInt(t, s.db, "SELECT delivery_request FROM plans WHERE id = ?", plan); got != 1 {
		t.Errorf("delivery_request = %d, want 1", got)
	}
	if _, err := s.db.Exec(`INSERT INTO plans (project_id, title, state, delivery_request, created_at, updated_at)
		VALUES (?, 'answers none', 'active', 999, ?, ?)`, project, ts, ts); err == nil {
		t.Error("a plan naming no message was accepted; want the foreign key to refuse it")
	}
}
