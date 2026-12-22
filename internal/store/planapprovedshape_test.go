package store

import "testing"

// TestPlanApprovedShapeMigration pins 0141 on a store built at 0140 that
// holds a plan: after the upgrade the old plan's approved_shape_json is
// NULL, the column is a nullable TEXT with no default, and it takes a
// value and NULL again.
func TestPlanApprovedShapeMigration(t *testing.T) {
	path, db := buildBefore(t, "plan_approved_shape", 140)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if n := queryInt(t, s.db, `SELECT COUNT(*) FROM pragma_table_info('plans')
		WHERE name = 'approved_shape_json' AND type = 'TEXT' AND "notnull" = 0 AND dflt_value IS NULL`); n != 1 {
		t.Errorf("nullable TEXT approved_shape_json columns on plans = %d, want 1", n)
	}
	isNull := func(when string) {
		t.Helper()
		if n := queryInt(t, s.db, "SELECT approved_shape_json IS NULL FROM plans WHERE id = ?", plan); n != 1 {
			t.Errorf("approved_shape_json %s is not NULL", when)
		}
	}
	isNull("after the upgrade")
	const shape = `{"tasks":2,"verification_runs":1}`
	exec(t, s.db, "UPDATE plans SET approved_shape_json = ? WHERE id = ?", shape, plan)
	if got := queryString(t, s.db, "SELECT approved_shape_json FROM plans WHERE id = ?", plan); got != shape {
		t.Errorf("approved_shape_json = %q, want %q", got, shape)
	}
	exec(t, s.db, "UPDATE plans SET approved_shape_json = NULL WHERE id = ?", plan)
	isNull("after setting NULL")
}
