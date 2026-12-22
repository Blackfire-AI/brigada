package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The plan's shape (§6.2 "Plan shape"): the twelve-field object's JSON,
// and the one function's two scopes over one plan.

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }

// shapeJSON marshals a shape as the API's JSON does.
func shapeJSON(t *testing.T, s PlanShape) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal the shape: %v", err)
	}
	return string(b)
}

// estimateKeys are the six est_* JSON names.
var estimateKeys = []string{
	"est_tokens_low", "est_tokens_high", "est_usd_low", "est_usd_high",
	"est_wall_seconds_low", "est_wall_seconds_high",
}

// TestPlanShapeJSONKeysInDesignOrder (§6.2): a shape with every estimate
// set by hand marshals to exactly the design's twelve keys, in its order,
// and no other.
func TestPlanShapeJSONKeysInDesignOrder(t *testing.T) {
	s := PlanShape{
		Tasks:              6,
		CriticalPath:       3,
		ExpectedWork:       18,
		ExpectedFix:        42,
		ExpectedReview:     36,
		VerificationRuns:   2,
		EstTokensLow:       int64Ptr(1000),
		EstTokensHigh:      int64Ptr(2000),
		EstUSDLow:          float64Ptr(1.5),
		EstUSDHigh:         float64Ptr(2.25),
		EstWallSecondsLow:  float64Ptr(600.5),
		EstWallSecondsHigh: float64Ptr(1200),
	}
	want := `{"tasks":6,"critical_path":3,"expected_work":18,"expected_fix":42,"expected_review":36,"verification_runs":2,` +
		`"est_tokens_low":1000,"est_tokens_high":2000,"est_usd_low":1.5,"est_usd_high":2.25,"est_wall_seconds_low":600.5,"est_wall_seconds_high":1200}`
	if got := shapeJSON(t, s); got != want {
		t.Errorf("JSON =\n%s\nwant the twelve keys in the design's order:\n%s", got, want)
	}
}

// TestPlanShapeJSONOmitsUnknownEstimates (§6.2): an unset est_* is absent
// from the JSON, never zero — the six structural keys alone when nothing
// is estimated, and only the estimates that are set beside them.
func TestPlanShapeJSONOmitsUnknownEstimates(t *testing.T) {
	got := shapeJSON(t, PlanShape{Tasks: 2, VerificationRuns: 1})
	if want := `{"tasks":2,"critical_path":0,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":1}`; got != want {
		t.Errorf("JSON with nothing estimated = %s, want %s", got, want)
	}
	for _, key := range estimateKeys {
		if strings.Contains(got, `"`+key+`":`) {
			t.Errorf("JSON carries an unset estimate %s: %s", key, got)
		}
	}
	partial := shapeJSON(t, PlanShape{Tasks: 1, EstTokensHigh: int64Ptr(2000), EstUSDLow: float64Ptr(0.5)})
	want := `{"tasks":1,"critical_path":0,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":0,"est_tokens_high":2000,"est_usd_low":0.5}`
	if partial != want {
		t.Errorf("JSON with two estimates set = %s, want only those two beside the six:\n%s", partial, want)
	}
}

// shapedPlan is the scope tests' plan: six tasks, one per state — a
// done, a cancelled, a retired, a failed, a running and a pending —
// chained failed → done, running → failed and pending → running, with
// what the shape reads spread over them: the done and the pending task
// review-class, the cancelled, the retired and the pending task behind
// the wait_landed barrier, the running task overriding fix and restart,
// and each its own effective tier.
type shapedPlan struct {
	plan                                               int64
	done, cancelled, retired, failed, running, pending int64
}

// seedShapedPlan seeds the plan on the fixture's project and returns it.
func seedShapedPlan(e *env) shapedPlan {
	e.t.Helper()
	p := shapedPlan{}
	p.plan = e.int(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
		VALUES (?, 'a shaped plan', 'active', ?, ?) RETURNING id`, e.project, seedTS, seedTS)
	task := func(state, class, tier string, barrier bool, caps string) int64 {
		e.t.Helper()
		wl := 0
		if barrier {
			wl = 1
		}
		return e.int(`INSERT INTO tasks (plan_id, title, spec, class, state, base_ref, caps, effective_tier, wait_landed, created_at, updated_at)
			VALUES (?, 'a task', 'the spec', ?, ?, 'main', ?, ?, ?, ?, ?) RETURNING id`,
			p.plan, class, state, caps, tier, wl, seedTS, seedTS)
	}
	p.done = task(taskDone, classReview, "heavy", false, "{}")
	p.cancelled = task(taskCancelled, classReview, "standard", true, "{}")
	p.retired = task(taskRetired, classImplement, "standard", true, "{}")
	p.failed = task(taskFailed, classImplement, "heavy", false, "{}")
	p.running = task(taskRunning, classImplement, "standard", false, fmt.Sprintf(`{"%s":5,"%s":1}`, roundFix, roundRestart))
	p.pending = task(taskPending, classReview, "standard", true, "{}")
	for _, edge := range [][2]int64{{p.failed, p.done}, {p.running, p.failed}, {p.pending, p.running}} {
		e.exec("INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)", p.plan, edge[0], edge[1])
	}
	return p
}

// rowChanges reads the connection's count of rows changed so far.
func rowChanges(t *testing.T, tx *sql.Tx) int64 {
	t.Helper()
	var n int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&n); err != nil {
		t.Fatalf("read total_changes: %v", err)
	}
	return n
}

// TestPlanShapeScopes (§6.2): kept is exactly the row set
// planTaskCountTx counts — the done, the retired, the failed, the
// running and the pending task, the cancelled one out — and equals its
// count; remaining is the tasks whose state is none of done, cancelled
// and retired — the failed, the running and the pending one. Each shape
// is planShapeOf over its own rows, so the failed task's dependency on
// the done one, outside the remaining rows, does not lengthen that
// scope's critical path, and no estimate is set. A scope outside the two
// is an error, and the function writes no row.
func TestPlanShapeScopes(t *testing.T) {
	e := newEnv(t)
	p := seedShapedPlan(e)
	// The default caps (fix 2, review 2, restart 3) give a task without
	// overrides 4 worker, 8 fix and 8 review invocations, and the running
	// task's (fix 5, restart 1) give it 2, 10 and 4.
	kept := PlanShape{Tasks: 5, CriticalPath: 4, ExpectedWork: 18, ExpectedFix: 42, ExpectedReview: 36, VerificationRuns: 3}
	remaining := PlanShape{Tasks: 3, CriticalPath: 3, ExpectedWork: 10, ExpectedFix: 26, ExpectedReview: 20, VerificationRuns: 1}
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		got, err := e.eng.planShapeTx(tx, p.plan, planShapeKept)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, kept) {
			t.Errorf("kept shape = %+v, want %+v", got, kept)
		}
		remainingShape, err := e.eng.planShapeTx(tx, p.plan, planShapeRemaining)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(remainingShape, remaining) {
			t.Errorf("remaining shape = %+v, want %+v", remainingShape, remaining)
		}
		count, err := planTaskCountTx(tx, p.plan)
		if err != nil {
			return err
		}
		if count != kept.Tasks {
			t.Errorf("planTaskCountTx = %d, want the kept shape's %d tasks", count, kept.Tasks)
		}
		keptRows, err := planShapeTasksTx(tx, p.plan, planShapeKept)
		if err != nil {
			return err
		}
		if got, want := shapeRowIDs(keptRows), []int64{p.done, p.retired, p.failed, p.running, p.pending}; !slices.Equal(got, want) {
			t.Errorf("kept rows = %v, want %v", got, want)
		}
		remainingRows, err := planShapeTasksTx(tx, p.plan, planShapeRemaining)
		if err != nil {
			return err
		}
		if got, want := shapeRowIDs(remainingRows), []int64{p.failed, p.running, p.pending}; !slices.Equal(got, want) {
			t.Errorf("remaining rows = %v, want %v", got, want)
		}
		if _, err := e.eng.planShapeTx(tx, p.plan, planShapeScope("whole")); err == nil || !strings.Contains(err.Error(), `unknown plan shape scope "whole"`) {
			t.Errorf("an unknown scope's error = %v, want one naming it", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Inside a write transaction, where a write would go through, the
	// reads change no row.
	err = e.st.Update(e.ctx, func(tx *sql.Tx) error {
		before := rowChanges(t, tx)
		for _, scope := range []planShapeScope{planShapeKept, planShapeRemaining} {
			if _, err := e.eng.planShapeTx(tx, p.plan, scope); err != nil {
				return err
			}
			if _, err := planShapeTasksTx(tx, p.plan, scope); err != nil {
				return err
			}
		}
		if after := rowChanges(t, tx); after != before {
			t.Errorf("rows changed by the shape reads = %d, want 0", after-before)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// shapeRowIDs lists the rows' task ids.
func shapeRowIDs(rows []planShapeTask) []int64 {
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids
}

// TestPlanShapeLine pins the compact `shape:` line (§6.2 "Plan shape"):
// the twelve fields in the design's order, each `name value` and
// separated by `; `, none left out — every range set, with tokens as
// integers, dollars to the cent and wall seconds whole; every range
// unknown; tokens and wall known with USD unknown, the settled format's
// own example; and a range set at one end alone, which reads as unknown
// too.
func TestPlanShapeLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape PlanShape
		want  string
	}{
		{"every range set", PlanShape{Tasks: 3, CriticalPath: 2, ExpectedWork: 18, ExpectedFix: 36, ExpectedReview: 36, VerificationRuns: 1,
			EstTokensLow: int64Ptr(1200), EstTokensHigh: int64Ptr(5400), EstUSDLow: float64Ptr(1.5), EstUSDHigh: float64Ptr(2.25),
			EstWallSecondsLow: float64Ptr(299.6), EstWallSecondsHigh: float64Ptr(900)},
			"shape: tasks 3; critical_path 2; expected_work 18; expected_fix 36; expected_review 36; verification_runs 1; est_tokens 1200..5400; est_usd 1.5..2.25; est_wall_seconds 300..900"},
		{"every range unknown", PlanShape{Tasks: 2, CriticalPath: 1, ExpectedWork: 8, ExpectedFix: 16, ExpectedReview: 16},
			"shape: tasks 2; critical_path 1; expected_work 8; expected_fix 16; expected_review 16; verification_runs 0; est_tokens insufficient_history; est_usd insufficient_history; est_wall_seconds insufficient_history"},
		{"tokens and wall known, USD unknown", PlanShape{Tasks: 3, CriticalPath: 2, ExpectedWork: 18, ExpectedFix: 36, ExpectedReview: 36, VerificationRuns: 1,
			EstTokensLow: int64Ptr(1200), EstTokensHigh: int64Ptr(5400), EstWallSecondsLow: float64Ptr(300), EstWallSecondsHigh: float64Ptr(900)},
			"shape: tasks 3; critical_path 2; expected_work 18; expected_fix 36; expected_review 36; verification_runs 1; est_tokens 1200..5400; est_usd insufficient_history; est_wall_seconds 300..900"},
		{"a range set at one end", PlanShape{EstTokensHigh: int64Ptr(2000), EstUSDLow: float64Ptr(0.5)},
			"shape: tasks 0; critical_path 0; expected_work 0; expected_fix 0; expected_review 0; verification_runs 0; est_tokens insufficient_history; est_usd insufficient_history; est_wall_seconds insufficient_history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlanShapeLine(tc.shape); got != tc.want {
				t.Errorf("line =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestStatusPlanScopeShape (§6.2 "Plan shape"): the scoped status's
// PlanScope.Shape is the remaining shape — on the shaped plan, which
// holds a done, a cancelled, a retired, a failed, a running and a pending
// task, the shape of the failed, running and pending ones alone, as
// planShapeTx gives it in that scope — never the kept one, with no
// estimate made.
func TestStatusPlanScopeShape(t *testing.T) {
	e := newEnv(t)
	p := seedShapedPlan(e)
	st, err := e.eng.StatusForPlan(e.ctx, e.project, p.plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.PlanScope == nil || st.PlanScope.PlanID != p.plan {
		t.Fatalf("plan scope = %+v, want plan %d", st.PlanScope, p.plan)
	}
	want := PlanShape{Tasks: 3, CriticalPath: 3, ExpectedWork: 10, ExpectedFix: 26, ExpectedReview: 20, VerificationRuns: 1}
	if !reflect.DeepEqual(st.PlanScope.Shape, want) {
		t.Errorf("plan scope shape = %+v, want the remaining shape %+v", st.PlanScope.Shape, want)
	}
	err = e.st.View(e.ctx, func(tx *sql.Tx) error {
		got, err := e.eng.planShapeTx(tx, p.plan, planShapeRemaining)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(st.PlanScope.Shape, got) {
			t.Errorf("plan scope shape = %+v, want the one computation's remaining shape %+v", st.PlanScope.Shape, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestPlanShapeTasksCarryClassTierBarrierState (§6.2): beside what
// planShapeOf reads — the id, the class, the dependencies as stored and
// the caps override — a fetched row carries the effective tier, the
// wait_landed barrier and the state, which the estimate and growth
// computations read over the same rows.
func TestPlanShapeTasksCarryClassTierBarrierState(t *testing.T) {
	e := newEnv(t)
	p := seedShapedPlan(e)
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := planShapeTasksTx(tx, p.plan, planShapeKept)
		if err != nil {
			return err
		}
		want := []planShapeTask{
			{ID: p.done, EffectiveTier: "heavy", State: taskDone, Class: classReview},
			{ID: p.retired, EffectiveTier: "standard", State: taskRetired, Class: classImplement, WaitLanded: true},
			{ID: p.failed, EffectiveTier: "heavy", State: taskFailed, Class: classImplement, DepIDs: []int64{p.done}},
			{ID: p.running, EffectiveTier: "standard", State: taskRunning, Class: classImplement, DepIDs: []int64{p.failed}, Caps: map[string]int{roundFix: 5, roundRestart: 1}},
			{ID: p.pending, EffectiveTier: "standard", State: taskPending, Class: classReview, DepIDs: []int64{p.running}, WaitLanded: true},
		}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("kept rows = %+v, want %+v", rows, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// baselineOf reads a plan's stored approved-shape baseline verbatim, ""
// when the plan has none.
func (e *env) baselineOf(plan int64) string {
	e.t.Helper()
	return e.str("SELECT COALESCE(approved_shape_json, '') FROM plans WHERE id = ?", plan)
}

// wantBaseline fails the test unless the plan's stored baseline is want.
func (e *env) wantBaseline(plan int64, when, want string) {
	e.t.Helper()
	if got := e.baselineOf(plan); got != want {
		e.t.Errorf("baseline %s = %q, want %q", when, got, want)
	}
}

// TestApprovedShapeJSON (§6.3): the baseline is exactly its five fields
// under the Plan shape names, an unknown estimate is absent and never
// zero, and the reader tells a missing baseline from a stored one.
func TestApprovedShapeJSON(t *testing.T) {
	full := approvedShapeOf(PlanShape{
		Tasks: 6, CriticalPath: 3, ExpectedWork: 18, ExpectedFix: 42, ExpectedReview: 36, VerificationRuns: 2,
		EstTokensLow: int64Ptr(1000), EstTokensHigh: int64Ptr(2000),
		EstUSDLow: float64Ptr(1.5), EstUSDHigh: float64Ptr(2.25),
		EstWallSecondsLow: float64Ptr(600.5), EstWallSecondsHigh: float64Ptr(1200),
	})
	e := newEnv(t)
	read := func() *approvedShape {
		t.Helper()
		var s *approvedShape
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			s, err = readApprovedShapeTx(tx, e.plan)
			return err
		}); err != nil {
			t.Fatalf("read the baseline: %v", err)
		}
		return s
	}
	if got := read(); got != nil {
		t.Errorf("a plan without a baseline reads %+v, want nil", got)
	}
	for _, c := range []struct {
		shape approvedShape
		want  string
	}{
		{full, `{"tasks":6,"verification_runs":2,"est_tokens_high":2000,"est_usd_high":2.25,"est_wall_seconds_high":1200}`},
		{approvedShapeOf(PlanShape{}), `{"tasks":0,"verification_runs":0}`},
	} {
		b, err := json.Marshal(c.shape)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != c.want {
			t.Errorf("JSON = %s, want %s", b, c.want)
		}
		e.exec("UPDATE plans SET approved_shape_json = ? WHERE id = ?", string(b), e.plan)
		if got := read(); got == nil || !reflect.DeepEqual(*got, c.shape) {
			t.Errorf("read back %+v, want %+v", got, c.shape)
		}
	}
}

// TestCreatePlanWritesApprovedShape (§6.3): a creation that ends active
// stores its kept shape, every estimate absent; a completion, a note-only
// amendment and an amendment that releases nothing leave it alone.
func TestCreatePlanWritesApprovedShape(t *testing.T) {
	e := newEnv(t)
	res := e.createPlan([]PlanTask{
		{Name: "a", Spec: "a"},
		{Name: "b", Spec: "b", Class: classReview, Deps: []string{"a"}},
		{Name: "c", Spec: "c", Deps: []string{"a"}, WaitLanded: true},
	})
	const want = `{"tasks":3,"verification_runs":2}`
	e.wantBaseline(res.PlanID, "after the creation", want)

	e.amend(res.PlanID, PlanAmendment{Note: []PlanNote{{Task: "b", Note: "look twice"}}})
	e.wantBaseline(res.PlanID, "after a note-only amendment", want)
	e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "d"}}})
	e.wantBaseline(res.PlanID, "after an added task", want)
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	if ans := e.complete(g, done()); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	e.wantBaseline(res.PlanID, "after a completion", want)
}

// TestApprovePlanWritesApprovedShape (§6.3): a plan awaiting approval has
// no baseline, amended or not; the approval that activates it stores the
// kept shape as amended, a cancelled task out. An approval that finishes
// an emptied plan at once stores none: the plan never stays active.
func TestApprovePlanWritesApprovedShape(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}, {Name: "b", Spec: "b"}})
	e.wantBaseline(res.PlanID, "of the awaiting plan", "")
	e.amend(res.PlanID, PlanAmendment{
		Cancel: cancels("b"),
		Add:    []PlanTask{{Name: "c", Spec: "c"}, {Name: "d", Spec: "d", Class: classReview}},
	})
	e.wantBaseline(res.PlanID, "of the amended awaiting plan", "")
	if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	e.wantBaseline(res.PlanID, "after the approval", `{"tasks":3,"verification_runs":1}`)

	empty := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}})
	e.amend(empty.PlanID, PlanAmendment{Cancel: cancels("a"), SkipApproved: true})
	dec, err := e.eng.ApprovePlan(e.ctx, 0, empty.PlanID)
	if err != nil {
		t.Fatalf("approve the emptied plan: %v", err)
	}
	if dec.State != planDone {
		t.Fatalf("emptied plan = %s, want done", dec.State)
	}
	e.wantBaseline(empty.PlanID, "of the plan its approval finished", "")
}

// TestPlanReviewWritesApprovedShape (§6.3): the verdict that activates a
// plan stores its kept shape, the tasks an amendment batch added after a
// changes round included; a verdict that leaves it awaiting approval
// stores none; and a later amendment's verdict never rewrites one.
func TestPlanReviewWritesApprovedShape(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		return e
	}
	planState := func(e *env, plan int64, want string) {
		e.t.Helper()
		if got := e.str("SELECT state FROM plans WHERE id = ?", plan); got != want {
			e.t.Fatalf("plan state = %q, want %s", got, want)
		}
	}

	t.Run("activated after a changes round", func(t *testing.T) {
		e := setup(t)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
		e.wantBaseline(res.PlanID, "under review", "")
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)
		planState(e, res.PlanID, planNeedsForeman)
		e.wantBaseline(res.PlanID, "of the parked plan", "")
		e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "c", Spec: "do c", WaitLanded: true, Deps: []string{"a"}}}})
		e.wantBaseline(res.PlanID, "in round 2", "")
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		planState(e, res.PlanID, "active")
		const want = `{"tasks":3,"verification_runs":1}`
		e.wantBaseline(res.PlanID, "after the activating verdict", want)

		e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "do d"}}})
		planState(e, res.PlanID, planReviewing)
		var g *LeaseGrant
		for g = e.lease(e.runner2, nil, nil); g != nil && g.Kind != KindPlanReview; g = e.lease(e.runner2, nil, nil) {
		}
		if g == nil {
			t.Fatal("no plan review to lease for the amendment")
		}
		e.reviewVerdict(g, verdictApprove, theFindings)
		planState(e, res.PlanID, "active")
		e.wantBaseline(res.PlanID, "after a later amendment's verdict", want)
	})

	t.Run("awaiting approval after the verdict", func(t *testing.T) {
		e := setup(t)
		e.setSettings(`{"approval_classes": ["implement", "review"]}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Class: "answer"}})
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		planState(e, res.PlanID, planAwaitingApproval)
		e.wantBaseline(res.PlanID, "of the plan the verdict holds", "")
		if _, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID); err != nil {
			t.Fatalf("approve: %v", err)
		}
		e.wantBaseline(res.PlanID, "after the approval", `{"tasks":2,"verification_runs":0}`)
	})
}

// The plan's estimates (§6.2 "Historical estimate ranges" and
// "Combining with the plan"): planShapeTx's six est_* fields over the
// cohorts cohortFixture seeds (planestimate_test.go).

// seedEstimatePlan seeds an active plan on the fixture's project with
// one task per class, tier and state given, in that order and with no
// edges, and returns the plan and the task ids.
func seedEstimatePlan(e *env, tasks ...[3]string) (int64, []int64) {
	e.t.Helper()
	plan := e.int(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
		VALUES (?, 'an estimated plan', 'active', ?, ?) RETURNING id`, e.project, seedTS, seedTS)
	ids := make([]int64, len(tasks))
	for i, tt := range tasks {
		ids[i] = e.int(`INSERT INTO tasks (plan_id, title, spec, class, state, base_ref, caps, effective_tier, created_at, updated_at)
			VALUES (?, 'a task', 'the spec', ?, ?, 'main', '{}', ?, ?, ?) RETURNING id`, plan, tt[0], tt[2], tt[1], seedTS, seedTS)
	}
	return plan, ids
}

// shapeOf reads a plan's shape in a scope.
func (e *env) shapeOf(plan int64, scope planShapeScope) PlanShape {
	e.t.Helper()
	var s PlanShape
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		s, err = e.eng.planShapeTx(tx, plan, scope)
		return err
	}); err != nil {
		e.t.Fatalf("the %s shape of plan %d: %v", scope, plan, err)
	}
	return s
}

// plainShape is the shape of a plan of n tasks with no edges and no caps
// overrides — under the default caps 4 worker, 8 fix and 8 review
// invocations each, and a critical path of 1 — r of them review class,
// with est for its six estimates.
func plainShape(n, r int, est planEstimate) PlanShape {
	s := PlanShape{
		ExpectedWork: 4 * n, ExpectedFix: 8 * n, ExpectedReview: 8 * n, VerificationRuns: r,
		EstTokensLow: est.tokensLow, EstTokensHigh: est.tokensHigh,
		EstUSDLow: est.usdLow, EstUSDHigh: est.usdHigh,
		EstWallSecondsLow: est.wallLow, EstWallSecondsHigh: est.wallHigh,
	}
	if n > 0 {
		s.Tasks, s.CriticalPath = n, 1
	}
	return s
}

// estimateSum adds ranges every operand knows, field by field: what a
// plan's sum is when each of its tasks takes one of them.
func estimateSum(es ...planEstimate) planEstimate {
	var tokensLow, tokensHigh int64
	var usdLow, usdHigh, wallLow, wallHigh float64
	for _, e := range es {
		tokensLow, tokensHigh = tokensLow+*e.tokensLow, tokensHigh+*e.tokensHigh
		usdLow, usdHigh = usdLow+*e.usdLow, usdHigh+*e.usdHigh
		wallLow, wallHigh = wallLow+*e.wallLow, wallHigh+*e.wallHigh
	}
	return planEstimate{
		tokensLow: int64Ptr(tokensLow), tokensHigh: int64Ptr(tokensHigh),
		usdLow: float64Ptr(usdLow), usdHigh: float64Ptr(usdHigh),
		wallLow: float64Ptr(wallLow), wallHigh: float64Ptr(wallHigh),
	}
}

// TestPlanShapeEstimateCohortChoice (§6.2 "Cohort narrowing"): a task's
// range is its narrowed cohort's when that cut holds five, else its
// class's all-tiers cohort when that holds five, else none — the four
// token and wall fields left out of the shape, and the dollars with
// them, for a class without a cohort has no range at all.
func TestPlanShapeEstimateCohortChoice(t *testing.T) {
	small := ladderRanges(5, theLadder)
	t.Run("the narrowed cohort at five", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		// A wider all-tiers cut beside it, which the narrowed five keep
		// out of use.
		f.cohort(classImplement, "heavy", 5, ladderUsage(1000, 600, 2.5))
		plan, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskPending})
		want := plainShape(1, 0, small)
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want the standard cohort's range: %+v", got, want)
		}
	})
	t.Run("the all-tiers cohort under five", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classImplement, "heavy", 2, ladderUsage(1000, 600, 2.5))
		plan, _ := seedEstimatePlan(e, [3]string{classImplement, "heavy", taskPending})
		// The heavy cut holds two, so the task takes the class's seven
		// over all tiers: tokens 100 to 500 beside 1000 and 2000, so 400
		// and 1000 by nearest rank.
		all := planEstimate{
			tokensLow: int64Ptr(400), tokensHigh: int64Ptr(1000),
			wallLow: float64Ptr(240), wallHigh: float64Ptr(600),
			usdLow: float64Ptr(1), usdHigh: float64Ptr(2.5),
		}
		want := plainShape(1, 0, all)
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want the all-tiers cohort's range: %+v", got, want)
		}
	})
	t.Run("no cohort either way", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classAnswer, "standard", 4, theLadder)
		plan, _ := seedEstimatePlan(e, [3]string{classAnswer, "standard", taskPending})
		got := e.shapeOf(plan, planShapeKept)
		if want := plainShape(1, 0, planEstimate{}); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want no estimate: %+v", got, want)
		}
		if want := `{"tasks":1,"critical_path":1,"expected_work":4,"expected_fix":8,"expected_review":8,"verification_runs":0}`; shapeJSON(t, got) != want {
			t.Errorf("JSON = %s, want the six structural keys alone, an unknown never a zero: %s", shapeJSON(t, got), want)
		}
	})
}

// TestPlanShapeEstimateSumClasses (§6.2 "Combining with the plan"): a
// plan that mixes classes is the sum of per-class ranges — each task its
// own class's cohort p50 and p85, taken directly and never multiplied by
// the invocation counts.
func TestPlanShapeEstimateSumClasses(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	other := ladderUsage(200, 90, 0.5)
	f.cohort(classImplement, "standard", 5, theLadder)
	f.cohort(classReview, "standard", 5, other)
	plan, _ := seedEstimatePlan(e,
		[3]string{classImplement, "standard", taskPending},
		[3]string{classImplement, "standard", taskPending},
		[3]string{classReview, "standard", taskPending})
	want := plainShape(3, 1, estimateSum(ladderRanges(5, theLadder), ladderRanges(5, theLadder), ladderRanges(5, other)))
	if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
		t.Errorf("shape = %+v, want two implement ranges and one review range summed: %+v", got, want)
	}
}

// TestPlanShapeEstimateWholeOrNothing (§6.2 "Combining with the plan"):
// unknown never turns into zero in the sum — a task whose class has no
// cohort leaves the four token and wall fields out, a cohort with no
// token-reporting task the two token fields alone, a cohort with four
// USD-eligible tasks the two USD fields alone.
func TestPlanShapeEstimateWholeOrNothing(t *testing.T) {
	small := ladderRanges(5, theLadder)
	t.Run("a class without a cohort", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classAnswer, "standard", 4, theLadder)
		plan, _ := seedEstimatePlan(e,
			[3]string{classImplement, "standard", taskPending},
			[3]string{classAnswer, "standard", taskPending})
		// The answer class has no range at all, so no token, wall or USD
		// range: the sum never leaves it out as though it cost nothing.
		want := plainShape(2, 0, planEstimate{})
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want every estimate left out: %+v", got, want)
		}
	})
	t.Run("a cohort without a token range", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		// Five finished tasks whose jobs report wall time and dollars but
		// no token counter: an all-null task is never a zero.
		f.cohort(classImplement, "standard", 5, func(i int) jobUsage {
			return jobUsage{wall: float64Ptr(60 * float64(i+1)), usd: float64Ptr(0.25 * float64(i+1))}
		})
		plan, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskPending})
		want := plainShape(1, 0, planEstimate{wallLow: small.wallLow, wallHigh: small.wallHigh, usdLow: small.usdLow, usdHigh: small.usdHigh})
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want the token fields alone left out: %+v", got, want)
		}
	})
	t.Run("a cohort without a USD range", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		// Five finished tasks, one whose job reported no cost: four
		// USD-eligible, and a null USD is never $0.
		for i := 0; i < 5; i++ {
			u := theLadder(i)
			if i == 0 {
				u.usd = nil
			}
			f.finished(classImplement, "standard", u)
		}
		plan, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskPending})
		want := plainShape(1, 0, planEstimate{tokensLow: small.tokensLow, tokensHigh: small.tokensHigh, wallLow: small.wallLow, wallHigh: small.wallHigh})
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want the USD fields alone left out: %+v", got, want)
		}
	})
}

// TestPlanShapeEstimatePerTier (§6.2 "Cohort narrowing"): a task's
// cohort is its class at its own stored effective tier, so two tasks of
// one class at different tiers may take different ranges; a tier's cut
// under five sends its tasks to the class's all-tiers cohort while the
// other tier keeps its narrowed one; a pair with no cohort at five
// either way leaves the plan's token and wall fields out.
func TestPlanShapeEstimatePerTier(t *testing.T) {
	small := ladderRanges(5, theLadder)
	big := ladderUsage(1000, 600, 2.5)
	t.Run("both tiers narrowed", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classImplement, "heavy", 5, big)
		plan, _ := seedEstimatePlan(e,
			[3]string{classImplement, "standard", taskPending},
			[3]string{classImplement, "heavy", taskPending})
		want := plainShape(2, 0, estimateSum(small, ladderRanges(5, big)))
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want each task its own tier's range: %+v", got, want)
		}
	})
	t.Run("one tier falls back", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classImplement, "heavy", 2, big)
		plan, _ := seedEstimatePlan(e,
			[3]string{classImplement, "standard", taskPending},
			[3]string{classImplement, "heavy", taskPending})
		// The heavy cut holds two, so the heavy task takes the class's
		// seven over all tiers while the standard task keeps its five.
		all := planEstimate{
			tokensLow: int64Ptr(400), tokensHigh: int64Ptr(1000),
			wallLow: float64Ptr(240), wallHigh: float64Ptr(600),
			usdLow: float64Ptr(1), usdHigh: float64Ptr(2.5),
		}
		want := plainShape(2, 0, estimateSum(small, all))
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want the standard range beside the all-tiers one: %+v", got, want)
		}
	})
	t.Run("a pair with no cohort", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classAnswer, "standard", 3, theLadder)
		plan, _ := seedEstimatePlan(e,
			[3]string{classImplement, "standard", taskPending},
			[3]string{classAnswer, "standard", taskPending},
			[3]string{classAnswer, "light", taskPending})
		// Both answer pairs want the class's three over all tiers, under
		// five as well: no cohort. A class whose other pair does qualify
		// always has an all-tiers cut of five or more, so a pair without
		// a cohort beside a qualifying one of its class cannot be seeded.
		want := plainShape(3, 0, planEstimate{})
		if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
			t.Errorf("shape = %+v, want every estimate left out: %+v", got, want)
		}
	})
}

// TestPlanShapeEstimateScopes (§6.2 "Combining with the plan"): the
// kept shape sums over the kept tasks and the remaining shape over the
// remaining alone, each taking its cohorts from its own tasks; a done
// kept task is estimated from its cohort like any other, never from its
// own actual.
func TestPlanShapeEstimateScopes(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	f.cohort(classImplement, "standard", 5, theLadder)
	plan, ids := seedEstimatePlan(e,
		[3]string{classImplement, "standard", taskDone},
		[3]string{classImplement, "standard", taskPending})
	// The done task's own job reported 10 tokens, no cost and 420 wall
	// seconds: an actual far under its cohort's, and a sixth task of the
	// cohort — tokens 10 beside 100 to 500, so 200 and 500 by nearest
	// rank; wall 60 to 300 beside 420, so 180 and 420; five costs, so
	// 0.75 and 1.25.
	f.job(ids[0], KindWork, statusDone, 0, jobUsage{in: int64Ptr(10), wall: float64Ptr(420)})
	perTask := planEstimate{
		tokensLow: int64Ptr(200), tokensHigh: int64Ptr(500),
		wallLow: float64Ptr(180), wallHigh: float64Ptr(420),
		usdLow: float64Ptr(0.75), usdHigh: float64Ptr(1.25),
	}
	want := plainShape(2, 0, estimateSum(perTask, perTask))
	if got := e.shapeOf(plan, planShapeKept); !reflect.DeepEqual(got, want) {
		t.Errorf("kept shape = %+v, want the done and the pending task each their cohort's range: %+v", got, want)
	}
	want = plainShape(1, 0, perTask)
	if got := e.shapeOf(plan, planShapeRemaining); !reflect.DeepEqual(got, want) {
		t.Errorf("remaining shape = %+v, want the pending task's range alone: %+v", got, want)
	}
}

// TestPlanShapeEstimateEmptyScope (§6.2 "Combining with the plan"): a
// scope with no task has all six est_* fields present at 0 and none
// omitted — the known sum of no tasks, never an unknown — though
// cohorts stand behind the project.
func TestPlanShapeEstimateEmptyScope(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	f.cohort(classImplement, "standard", 5, theLadder)
	cancelled, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskCancelled})
	finished, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskDone})
	zero := planEstimate{
		tokensLow: int64Ptr(0), tokensHigh: int64Ptr(0),
		usdLow: float64Ptr(0), usdHigh: float64Ptr(0),
		wallLow: float64Ptr(0), wallHigh: float64Ptr(0),
	}
	// Nothing is kept of a plan whose only task is cancelled; nothing
	// remains of a plan whose only task is done.
	for _, c := range []struct {
		plan  int64
		scope planShapeScope
	}{{cancelled, planShapeKept}, {finished, planShapeRemaining}} {
		got := e.shapeOf(c.plan, c.scope)
		if want := plainShape(0, 0, zero); !reflect.DeepEqual(got, want) {
			t.Errorf("the %s shape of plan %d = %+v, want six zeros: %+v", c.scope, c.plan, got, want)
		}
	}
	const wantJSON = `{"tasks":0,"critical_path":0,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":0,` +
		`"est_tokens_low":0,"est_tokens_high":0,"est_usd_low":0,"est_usd_high":0,"est_wall_seconds_low":0,"est_wall_seconds_high":0}`
	if got := shapeJSON(t, e.shapeOf(cancelled, planShapeKept)); got != wantJSON {
		t.Errorf("JSON of the empty kept scope = %s, want all six estimates at 0: %s", got, wantJSON)
	}
}

// TestPlanShapeEstimateReadsOnly: with cohorts behind it the shape's
// reads change no row inside a write transaction, and a failing query is
// an error, never an unknown shape.
func TestPlanShapeEstimateReadsOnly(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	f.cohort(classImplement, "standard", 5, theLadder)
	plan, _ := seedEstimatePlan(e, [3]string{classImplement, "standard", taskPending})
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		before := rowChanges(t, tx)
		for _, scope := range []planShapeScope{planShapeKept, planShapeRemaining} {
			if _, err := e.eng.planShapeTx(tx, plan, scope); err != nil {
				return err
			}
		}
		if after := rowChanges(t, tx); after != before {
			t.Errorf("rows changed by the shape reads = %d, want 0", after-before)
		}
		// The aggregate query reads jobs: with the table gone the shape
		// is an error naming it.
		if _, err := tx.Exec("ALTER TABLE jobs RENAME TO jobs_away"); err != nil {
			return err
		}
		_, err := e.eng.planShapeTx(tx, plan, planShapeKept)
		if err == nil || !strings.Contains(err.Error(), "jobs") {
			t.Errorf("the shape without the jobs table = %v, want an error naming them", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
