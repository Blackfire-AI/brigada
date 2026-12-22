package engine

import (
	"database/sql"
	"errors"
	"testing"
)

// noSuchID is an id no plan and no task of the fixture has.
const noSuchID = 1 << 40

// TestPlanProjectIDTx: the seeded plan answers its project, and an id
// no plan has answers sql.ErrNoRows, which errors.Is tells from a
// database error.
func TestPlanProjectIDTx(t *testing.T) {
	e := newEnv(t)
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		got, err := PlanProjectIDTx(tx, e.plan)
		if err != nil {
			return err
		}
		if got != e.project {
			t.Errorf("PlanProjectIDTx(plan %d) = %d, want the project %d", e.plan, got, e.project)
		}
		if _, err := PlanProjectIDTx(tx, noSuchID); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("PlanProjectIDTx(plan %d) = %v, want sql.ErrNoRows", noSuchID, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestTaskProjectIDTx: the seeded task answers its plan's project, and
// an id no task has answers sql.ErrNoRows.
func TestTaskProjectIDTx(t *testing.T) {
	e := newEnv(t)
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		got, err := TaskProjectIDTx(tx, e.task)
		if err != nil {
			return err
		}
		if got != e.project {
			t.Errorf("TaskProjectIDTx(task %d) = %d, want the project %d", e.task, got, e.project)
		}
		if _, err := TaskProjectIDTx(tx, noSuchID); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("TaskProjectIDTx(task %d) = %v, want sql.ErrNoRows", noSuchID, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
