package engine

import (
	"database/sql"
	"testing"
)

// TestProtectedPathHoldReadsOneItem (§6.3): the paths one task trips read
// as one item, as a plan's do, on a task held alone and on a landing.
func TestProtectedPathHoldReadsOneItem(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: "answer"}})
	e.setSettings(`{"approval_protected_paths": ["go.mod", "go.sum"]}`)
	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "edit go.mod and go.sum", Class: "answer"}}})
	const want = "protected paths: go.mod, go.sum"
	if len(am.Held) != 1 || am.Held[0].Reason != want {
		t.Fatalf("held = %+v, want the reason %q", am.Held, want)
	}
	var reason string
	if err := e.eng.store.Update(e.ctx, func(tx *sql.Tx) (err error) {
		reason, err = landHoldReasonTx(tx, e.project, am.Held[0].TaskID)
		return err
	}); err != nil {
		t.Fatalf("land hold reason: %v", err)
	}
	if got := "held by rule approval_protected_paths: " + want; reason != got {
		t.Errorf("land hold reason = %q, want %q", reason, got)
	}
}
