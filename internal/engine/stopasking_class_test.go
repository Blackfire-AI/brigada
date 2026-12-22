package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestApprovalClassesWriteChecksEveryName: a user's own approval_classes
// write states the whole list, so every name in it is checked against
// the class table with the table's refusal text — through project set
// and through the project file import alike. project set of another
// key never re-checks the stored list (§6.1 "Checked writes").
func TestApprovalClassesWriteChecksEveryName(t *testing.T) {
	e := newEnv(t)
	_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingApprovalClasses: "implement+nosuch"})
	if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), ClassRefusal("nosuch")) {
		t.Errorf("project set approval_classes=implement+nosuch: err = %v, want the class refusal naming nosuch", err)
	}
	if err := ValidateSettingValue(SettingApprovalClasses, "implement+nosuch"); err == nil || !strings.Contains(err.Error(), `"nosuch"`) {
		t.Errorf("ValidateSettingValue = %v, want the class refusal naming nosuch", err)
	}
	if _, err := e.eng.ImportProjectConfig(e.ctx, envRepo, cfgFile("approval_classes: [implement, nosuch]\n"), true); err == nil ||
		!strings.Contains(err.Error(), `"nosuch" is not a task class`) {
		t.Errorf("import of approval_classes [implement, nosuch]: err = %v, want the class refusal naming nosuch", err)
	}
	e.set(map[string]string{SettingApprovalClasses: "implement+review"}) // valid names pass

	// A stored unknown name survives a set of another key.
	e.setSettings(`{"approval_classes": ["implement", "spike"]}`)
	e.set(map[string]string{SettingGatePlan: GateAsk})
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"approval_classes":["implement","spike"]`) {
		t.Errorf("settings = %s, want approval_classes as stored", got)
	}
}

// TestStopAskingUnknownClassReleasesAndSaysWhy: stop-asking on a hold
// for a stored class outside the table releases the plan, appends
// nothing to approval_classes and says so in Unchanged — even when no
// setting changes at all (§6.3).
func TestStopAskingUnknownClassReleasesAndSaysWhy(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_classes": ["implement"]}`)
	res := e.createPlan([]PlanTask{{Spec: "x", Class: "answer"}})
	e.assertAwaits(res, "class answer")
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", res.Tasks[0].TaskID)

	dec, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != "active" || len(dec.Settings) != 0 {
		t.Errorf("decision = %+v, want active with no setting changed", dec)
	}
	want := []string{"class spike is not a task class: the hold is released, approval_classes is unchanged"}
	if !slices.Equal(dec.Unchanged, want) {
		t.Errorf("unchanged = %q, want %q", dec.Unchanged, want)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); got != `{"approval_classes": ["implement"]}` {
		t.Errorf("settings = %s, want them as stored", got)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evProjectSettingSet); n != 0 {
		t.Errorf("project_setting_set events = %d, want none", n)
	}
}

// TestStopAskingCarriesStoredClasses: stop-asking on a held review plan
// appends review to the stored list and carries the stored names
// verbatim, an unknown one included (§6.3).
func TestStopAskingCarriesStoredClasses(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_classes": ["implement", "spike"]}`)
	res := e.createPlan([]PlanTask{{Spec: "look at the branch", Class: "review"}})
	e.assertAwaits(res, "class review")

	dec, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if want := []string{"approval_classes=implement+spike+review"}; !slices.Equal(dec.Settings, want) {
		t.Errorf("settings changed = %v, want %v", dec.Settings, want)
	}
	if len(dec.Unchanged) != 0 {
		t.Errorf("unchanged = %v, want none", dec.Unchanged)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"approval_classes":["implement","spike","review"]`) {
		t.Errorf("settings = %s, want implement, spike, review", got)
	}
}

// TestStopAskingCheckCommandSaysWhy: a plan held only for a task check
// other than default_check is released by stop-asking, default_check is
// never written, and Unchanged says why — on the whole-plan approval and
// on the release of an active plan's held task alike.
func TestStopAskingCheckCommandSaysWhy(t *testing.T) {
	want := []string{"default_check is unchanged: one task's check never becomes every task's"}

	e := newEnv(t)
	e.setSettings(`{"default_check": "make test"}`)
	res := e.createPlan([]PlanTask{{Spec: "x", Check: "make other"}})
	e.assertAwaits(res, "make other")
	dec, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != "active" || len(dec.Settings) != 0 || !slices.Equal(dec.Unchanged, want) {
		t.Errorf("decision = %+v, want active, no setting changed, unchanged %q", dec, want)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); got != `{"default_check": "make test"}` {
		t.Errorf("settings = %s, want default_check as stored", got)
	}

	// An active plan's task held alone for its check.
	e = newEnv(t)
	e.setSettings(`{"default_check": "make test"}`)
	res = e.createPlan([]PlanTask{{Name: "a", Spec: "do a", Check: "make test"}})
	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "do b", Check: "make other"}}})
	if len(am.Held) != 1 {
		t.Fatalf("amendment = %+v, want task b held for its check", am)
	}
	dec, err = e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve the held task: %v", err)
	}
	if len(dec.Settings) != 0 || !slices.Equal(dec.Unchanged, want) {
		t.Errorf("decision = %+v, want no setting changed, unchanged %q", dec, want)
	}
}
