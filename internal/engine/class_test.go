package engine

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
)

// assertClassRefusal checks err is the class table's one refusal: it
// matches ErrInvalidClass and names the bad class and every valid class
// with its one-line meaning.
func assertClassRefusal(t *testing.T, err error, bad string) {
	t.Helper()
	if !errors.Is(err, ErrInvalidClass) {
		t.Fatalf("err = %v, want ErrInvalidClass", err)
	}
	wants := []string{`"` + bad + `"`,
		"implement (changes the repository)",
		"review (reads a branch and reports)",
		"answer (investigates or answers a question, no change to keep)"}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q lacks %q", err, want)
		}
	}
}

// TestValidateClass: "" and the three table names pass; anything else —
// a label the foreman might want, a case variant — is refused with the
// one refusal text.
func TestValidateClass(t *testing.T) {
	for _, ok := range []string{"", "implement", "review", "answer"} {
		if err := ValidateClass(ok); err != nil {
			t.Errorf("ValidateClass(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"nosuch", "spike", "deploy", "Implement", "none"} {
		assertClassRefusal(t, ValidateClass(bad), bad)
	}
}

// TestPlanCreateRefusesUnknownClass: one task of a class outside the
// table refuses the whole plan_create, and no plan, task or event is
// written; an empty class creates an implement task (§6.1 "Checked
// writes").
func TestPlanCreateRefusesUnknownClass(t *testing.T) {
	e := newEnv(t)
	plans := e.int("SELECT COUNT(*) FROM plans")
	tasks := e.int("SELECT COUNT(*) FROM tasks")
	events := e.int("SELECT COUNT(*) FROM events")
	_, err := e.eng.CreatePlan(e.ctx, e.project, "mixed", []PlanTask{
		{Name: "a", Spec: "do a"},
		{Name: "b", Spec: "do b", Class: "nosuch"},
	})
	assertClassRefusal(t, err, "nosuch")
	if got := e.int("SELECT COUNT(*) FROM plans"); got != plans {
		t.Errorf("plans = %d after the refusal, want %d", got, plans)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks"); got != tasks {
		t.Errorf("tasks = %d after the refusal, want %d", got, tasks)
	}
	if got := e.int("SELECT COUNT(*) FROM events"); got != events {
		t.Errorf("events = %d after the refusal, want %d", got, events)
	}

	res := e.createPlan([]PlanTask{{Spec: "no class named"}})
	if got := e.str("SELECT class FROM tasks WHERE id = ?", res.Tasks[0].TaskID); got != classImplement {
		t.Errorf("an empty class stored %q, want implement", got)
	}
}

// TestPlanAmendRefusesUnknownClass: an added task of a class outside the
// table refuses the amendment; the plan, its tasks and its version stay
// as they were.
func TestPlanAmendRefusesUnknownClass(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	version := e.int("SELECT version FROM plans WHERE id = ?", res.PlanID)
	state := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID)
	tasks := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ?", res.PlanID)
	events := e.int("SELECT COUNT(*) FROM events")
	_, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "b", Spec: "do b"}, {Name: "c", Spec: "do c", Class: "nosuch"}},
	})
	assertClassRefusal(t, err, "nosuch")
	if got := e.int("SELECT version FROM plans WHERE id = ?", res.PlanID); got != version {
		t.Errorf("plan version = %d after the refusal, want %d", got, version)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != state {
		t.Errorf("plan state = %q after the refusal, want %q", got, state)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ?", res.PlanID); got != tasks {
		t.Errorf("tasks = %d after the refusal, want %d", got, tasks)
	}
	if got := e.int("SELECT COUNT(*) FROM events"); got != events {
		t.Errorf("events = %d after the refusal, want %d", got, events)
	}
}

// TestSubmitTaskRefusesUnknownClass: the debug submit is a checked write
// too, refused before anything is written.
func TestSubmitTaskRefusesUnknownClass(t *testing.T) {
	e := newEnv(t)
	tasks := e.int("SELECT COUNT(*) FROM tasks")
	_, err := e.eng.SubmitTask(e.ctx, TaskParams{RepoURL: "https://example.invalid/classes.git", BaseRef: "main", Spec: "s", Class: "nosuch"})
	assertClassRefusal(t, err, "nosuch")
	if got := e.int("SELECT COUNT(*) FROM tasks"); got != tasks {
		t.Errorf("tasks = %d after the refusal, want %d", got, tasks)
	}
}

// TestRegisterAcceptsUnknownClass: the engine never refuses a runner's
// advertised class, so an older runner offering a class outside the
// table keeps registering (§6.3 "Stored classes"); only the CLI refuses
// at start.
func TestRegisterAcceptsUnknownClass(t *testing.T) {
	e := newEnv(t)
	id, err := e.eng.Register(e.ctx, "old-runner", 0, []AgentAdvert{{
		Adapter: "fake", Harness: "old", Model: "m-1", Family: "f", Account: "f",
		Classes: []string{"implement", "spike"},
	}})
	if err != nil {
		t.Fatalf("register with class spike: %v", err)
	}
	if got := e.str("SELECT classes FROM agents WHERE runner_id = ?", id); got != `["implement","spike"]` {
		t.Errorf("stored classes = %s, want the advertisement as sent", got)
	}
}

// TestClassTableRules walks every row of the class table under default
// settings through the rules that read it: the plan gate, the plan
// review of a one-task plan, a done run (code review or done), a failed
// check (fix round or needs_foreman) and landing (a dependency without
// a landing holds its dependent only when its class lands). The rows
// here are written out, not read from the table, and a class added to
// the table without a row here fails the test.
func TestClassTableRules(t *testing.T) {
	rows := []struct {
		class                     string
		lands, reviewed, fixRound bool
		heldAtGate, soloSkips     bool
	}{
		{class: "implement", lands: true, reviewed: true, fixRound: true},
		{class: "review", soloSkips: true},
		{class: "answer"},
	}
	var table, tested []string
	for _, c := range TaskClasses() {
		table = append(table, c.Name)
	}
	for _, r := range rows {
		tested = append(tested, r.class)
	}
	slices.Sort(table)
	slices.Sort(tested)
	if !slices.Equal(table, tested) {
		t.Fatalf("class table %v, test rows %v: every class needs a row here", table, tested)
	}

	for _, r := range rows {
		t.Run(r.class, func(t *testing.T) {
			// The plan gate, default approval_classes.
			e := newEnv(t)
			res := e.createPlan([]PlanTask{{Spec: "x", Class: r.class}})
			if held := res.State != "active"; held != r.heldAtGate {
				t.Errorf("plan state = %q, want held %t", res.State, r.heldAtGate)
			}

			// A one-task plan's plan review.
			e = newPlanReviewEnv(t)
			e.offerForeman(e.runner1)
			e.offerReviewer()
			res = e.createPlan([]PlanTask{{Spec: "x", Class: r.class}})
			if skipped := res.State != planReviewing; skipped != r.soloSkips {
				t.Errorf("one-task plan state = %q, want plan review skipped %t", res.State, r.soloSkips)
			}

			// A done run under a passing check.
			e = newEnv(t)
			e.exec("UPDATE tasks SET class = ? WHERE id = ?", r.class, e.task)
			e.submit(e.work())
			if ans := e.complete(e.leaseAny(e.runner1), doneOn("task/1-1", passCheck)); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			reviews := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'review'", e.task)
			state := e.str("SELECT state FROM tasks WHERE id = ?", e.task)
			if r.reviewed && (reviews != 1 || state != taskReviewing) {
				t.Errorf("done run: %d review jobs, task %s; want one review, reviewing", reviews, state)
			}
			if !r.reviewed && (reviews != 0 || state != taskDone) {
				t.Errorf("done run: %d review jobs, task %s; want none, done", reviews, state)
			}

			// Landing: a dependency of the class with no landing record.
			var settled, landable bool
			if err := e.eng.store.View(e.ctx, func(tx *sql.Tx) error {
				var err error
				if settled, err = depLandedForTx(tx, 0, e.task); err != nil {
					return err
				}
				landable, err = landableDoneTx(tx, e.task)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if settled == r.lands {
				t.Errorf("an unlanded dependency settled = %t, want %t (lands %t)", settled, !r.lands, r.lands)
			}
			if !r.lands && landable {
				t.Error("a done task of a class that never lands is landable")
			}

			// A failed check.
			e = newEnv(t)
			e.exec("UPDATE tasks SET class = ? WHERE id = ?", r.class, e.task)
			e.submit(e.work())
			if ans := e.complete(e.leaseAny(e.runner1), doneOn("task/1-1", failCheck)); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			fixes := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", e.task)
			state = e.str("SELECT state FROM tasks WHERE id = ?", e.task)
			if r.fixRound && fixes != 1 {
				t.Errorf("failed check: %d fix jobs, task %s; want a fix round", fixes, state)
			}
			if !r.fixRound && (fixes != 0 || state != taskNeedsForeman) {
				t.Errorf("failed check: %d fix jobs, task %s; want none, needs_foreman", fixes, state)
			}
		})
	}
}

// TestStoredUnknownClassReadsAnswer: a stored class outside the table
// executes as answer's row — no review, no fix rounds, never lands —
// while the plan gate still judges its name as stored.
func TestStoredUnknownClassReadsAnswer(t *testing.T) {
	if got := classOf("spike"); got.Name != classAnswer {
		t.Errorf("classOf(spike) = %+v, want answer's row", got)
	}
	if got := classOf(""); got.Name != classImplement {
		t.Errorf("classOf(\"\") = %+v, want implement's row", got)
	}
	s := approvalSettings{Classes: defaultApprovalClasses}
	if reasons := s.taskHoldReasons(PlanTask{Spec: "x", Class: "spike"}); len(reasons) == 0 || !strings.Contains(reasons[0], "class spike") {
		t.Errorf("hold reasons = %v, want the stored name held", reasons)
	}
	s.Classes = append(slices.Clone(defaultApprovalClasses), "spike")
	if reasons := s.taskHoldReasons(PlanTask{Spec: "x", Class: "spike"}); len(reasons) != 0 {
		t.Errorf("hold reasons = %v, want none with spike in approval_classes", reasons)
	}

	e := newEnv(t)
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", e.task)
	e.submit(e.work())
	if ans := e.complete(e.leaseAny(e.runner1), doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("a done run of a stored spike task left it %s, want done with no review", state)
	}
}
