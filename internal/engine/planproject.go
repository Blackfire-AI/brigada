package engine

import "database/sql"

// PlanProjectIDTx returns the id of the project a plan belongs to, in
// the caller's transaction. sql.ErrNoRows when there is none.
func PlanProjectIDTx(tx *sql.Tx, planID int64) (int64, error) {
	var id int64
	err := tx.QueryRow("SELECT project_id FROM plans WHERE id = ?", planID).Scan(&id)
	return id, err
}

// TaskProjectIDTx returns the id of the project a task belongs to, in
// the caller's transaction. sql.ErrNoRows when there is none.
func TaskProjectIDTx(tx *sql.Tx, taskID int64) (int64, error) {
	var id int64
	err := tx.QueryRow(`SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id
			WHERE t.id = ?`, taskID).Scan(&id)
	return id, err
}
