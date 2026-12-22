package engine

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The summaries the planning results carry (§6.3 "Summaries and
// invariants"): the pure growth summary over the rule's one evaluation,
// the kept shape of a creation's result, and the shape and growth of an
// amendment's result, filled from what the hold holds by.

// TestGrowthSummaryOf (§6.3 "Summaries and invariants"): the summary is
// exactly baseline, current and exceeded — the baseline's five fields and
// the current kept shape's, and the names of the dimensions over their
// limits in the rule's order, the same ones growthHoldEval holds by; with
// no baseline, with the setting off, for an amendment adding no task and
// within every limit, exceeded is an empty list, never null, while
// current is still filled and a standing baseline still shows.
func TestGrowthSummaryOf(t *testing.T) {
	known := approvedShape{Tasks: 5, VerificationRuns: 3, EstTokensHigh: int64Ptr(1000), EstUSDHigh: float64Ptr(2.5), EstWallSecondsHigh: float64Ptr(600)}
	over := PlanShape{Tasks: 8, VerificationRuns: 5, EstTokensHigh: int64Ptr(1501), CriticalPath: 2, ExpectedWork: 32}
	every := growthSummaryOf(&known, over, 1, 50)
	if every.Baseline == nil || !reflect.DeepEqual(*every.Baseline, known) {
		t.Errorf("baseline = %+v, want the plan's %+v: %+v", every.Baseline, known, every)
	}
	if want := (approvedShape{Tasks: 8, VerificationRuns: 5, EstTokensHigh: int64Ptr(1501)}); !reflect.DeepEqual(every.Current, want) {
		t.Errorf("current = %+v, want the kept shape's five fields %+v", every.Current, want)
	}
	if want := []string{"tasks", "verification_runs", "est_tokens_high"}; !slices.Equal(every.Exceeded, want) {
		t.Errorf("exceeded = %v, want %v", every.Exceeded, want)
	}
	// The hold holds by the same dimensions: one names what the other
	// words.
	if _, reason, ok := growthHoldEval(&known, over, 1, 50); !ok || reason != "amendment_growth_max_pct task 8/7 run 5/4 tokens 1501/1500" {
		t.Errorf("the hold over the same inputs = %q %v, want the three dimensions exceeded", reason, ok)
	}

	for _, c := range []struct {
		name  string
		base  *approvedShape
		added int
		pct   int
	}{
		{"no baseline", nil, 1, 50},
		{"the setting off", &known, 1, 0},
		{"a negative setting", &known, 1, -5},
		{"an amendment adding no task", &known, 0, 50},
	} {
		g := growthSummaryOf(c.base, over, c.added, c.pct)
		if g.Exceeded == nil || len(g.Exceeded) != 0 {
			t.Errorf("%s: exceeded = %#v, want an empty list, never null", c.name, g.Exceeded)
		}
		if (g.Baseline == nil) != (c.base == nil) {
			t.Errorf("%s: baseline = %+v, want the plan's, null only without one", c.name, g.Baseline)
		}
		if g.Current.Tasks != 8 || g.Current.EstTokensHigh == nil || *g.Current.EstTokensHigh != 1501 {
			t.Errorf("%s: current = %+v, want the kept shape's five fields filled", c.name, g.Current)
		}
	}
	// Within every limit lists nothing, and an unknown estimate on either
	// side is no dimension: the tokens are left out of baseline and
	// current alike, never zero.
	within := growthSummaryOf(&known, PlanShape{Tasks: 7, VerificationRuns: 4, EstTokensHigh: int64Ptr(1500)}, 1, 50)
	if len(within.Exceeded) != 0 {
		t.Errorf("within every limit: exceeded = %v, want none", within.Exceeded)
	}
	unknown := growthSummaryOf(&approvedShape{Tasks: 2}, PlanShape{Tasks: 9, EstTokensHigh: int64Ptr(9999)}, 1, 50)
	if want := []string{"tasks"}; !slices.Equal(unknown.Exceeded, want) {
		t.Errorf("an unknown baseline estimate: exceeded = %v, want %v alone", unknown.Exceeded, want)
	}

	// The JSON object: exactly the three fields, baseline null without
	// one, exceeded an empty list and never null.
	raw, err := json.Marshal(every)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"baseline":{"tasks":5,"verification_runs":3,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600},"current":{"tasks":8,"verification_runs":5,"est_tokens_high":1501},"exceeded":["tasks","verification_runs","est_tokens_high"]}`; string(raw) != want {
		t.Errorf("JSON = %s, want %s", raw, want)
	}
	for _, g := range []GrowthSummary{within, growthSummaryOf(nil, PlanShape{Tasks: 1}, 1, 50)} {
		raw, err = json.Marshal(g)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(raw), `,"exceeded":[]}`) {
			t.Errorf("JSON = %s, want it to end with an empty exceeded list", raw)
		}
	}
	if raw, err = json.Marshal(growthSummaryOf(nil, PlanShape{Tasks: 1}, 1, 50)); err != nil || string(raw) != `{"baseline":null,"current":{"tasks":1,"verification_runs":0},"exceeded":[]}` {
		t.Errorf("JSON without a baseline = %s (%v)", raw, err)
	}
}

// TestCreatePlanResultShape (§6.3 "Summaries and invariants"): the
// plan_create result carries the kept shape of the plan its writes made —
// the whole plan, whatever state it takes: active, awaiting approval, or
// reviewing — as planShapeTx reads the rows, the estimate ranges included
// where history stands behind them; and the result's JSON carries it as
// `shape`, the existing fields encoding as they did.
func TestCreatePlanResultShape(t *testing.T) {
	tasks := []PlanTask{
		{Name: "a", Spec: "do a"},
		{Name: "b", Spec: "do b", Deps: []string{"a"}},
		{Name: "check", Spec: "check it", Class: classReview, Deps: []string{"b"}},
	}
	for _, c := range []struct {
		name     string
		env      func(*testing.T) *env
		settings string
		offer    func(*env)
		state    string
	}{
		{"active", newEnv, ``, nil, "active"},
		{"awaiting approval", newEnv, `{"gate_plan": "ask"}`, nil, planAwaitingApproval},
		{"reviewing", newPlanReviewEnv, ``, func(e *env) { e.offerForeman(e.runner1); e.offerReviewer() }, planReviewing},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := c.env(t)
			if c.settings != "" {
				e.setSettings(c.settings)
			}
			if c.offer != nil {
				c.offer(e)
			}
			res := e.createPlan(tasks)
			if res.State != c.state {
				t.Fatalf("plan state = %q, want %s", res.State, c.state)
			}
			want := PlanShape{Tasks: 3, CriticalPath: 3, ExpectedWork: 12, ExpectedFix: 24, ExpectedReview: 24, VerificationRuns: 1}
			if !reflect.DeepEqual(res.Shape, want) {
				t.Errorf("result shape = %+v, want %+v", res.Shape, want)
			}
			if !reflect.DeepEqual(res.Shape, e.shapeOf(res.PlanID, planShapeKept)) {
				t.Errorf("result shape = %+v, want the kept shape of the rows %+v", res.Shape, e.shapeOf(res.PlanID, planShapeKept))
			}
		})
	}

	// A kept shape with its estimate ranges: a cohort of five behind each
	// class fills the six est_* fields of the result's shape.
	e := newEnv(t)
	f := newCohortFixture(e)
	f.cohort(classImplement, "standard", 5, theLadder)
	f.cohort(classReview, "standard", 5, theLadder)
	res := e.createPlan(tasks)
	if res.Shape.EstTokensHigh == nil || *res.Shape.EstTokensHigh != 1500 || res.Shape.EstUSDHigh == nil || *res.Shape.EstUSDHigh != 3.75 ||
		res.Shape.EstWallSecondsHigh == nil || *res.Shape.EstWallSecondsHigh != 900 || res.Shape.EstTokensLow == nil || *res.Shape.EstTokensLow != 900 {
		t.Errorf("result shape = %+v, want the estimate ranges of three tasks at a p50 of 300 and a p85 of 500 tokens, 1.25 dollars and 300 wall seconds", res.Shape)
	}
	if !reflect.DeepEqual(res.Shape, e.shapeOf(res.PlanID, planShapeKept)) {
		t.Errorf("result shape = %+v, want the kept shape of the rows", res.Shape)
	}

	// The result's JSON: the shape under `shape`, an unknown estimate left
	// out; the existing fields as they encoded, by their Go names.
	raw, err := json.Marshal(CreatePlanResult{PlanID: 7, Shape: PlanShape{Tasks: 1, CriticalPath: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"Answer":"","PlanID":7,"TaskID":0,"JobID":0,"Run":0,"Tasks":null,"State":"","Reasons":null,"shape":{"tasks":1,"critical_path":1,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":0}}`; string(raw) != want {
		t.Errorf("JSON = %s, want %s", raw, want)
	}
}

// TestAmendPlanResultShapeAndGrowth (§6.3 "Summaries and invariants"): the
// plan_amend result carries the kept shape the amendment leaves and its
// growth — for a plan with a baseline, the baseline's five fields, the
// projected shape's and the dimensions over their limits, the very ones
// the hold names; for a plan with no baseline, a null baseline, a filled
// current and an empty exceeded; with the setting off, an empty exceeded;
// and the result's JSON carries `shape` and `growth`, exceeded an empty
// list and never null.
func TestAmendPlanResultShapeAndGrowth(t *testing.T) {
	t.Run("a plan with a baseline", func(t *testing.T) {
		e := newEnv(t)
		f := newCohortFixture(e)
		f.cohort(classAnswer, "standard", 5, theLadder) // a p85 of 500 tokens, 1.25 dollars and 300 wall seconds a task
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		res := e.createPlan(namedAnswers("a", "b"))
		e.wantBaseline(res.PlanID, "at creation", `{"tasks":2,"verification_runs":0,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600}`)

		// At the allowance: the baseline and the projected shape, and
		// nothing exceeded — the third task and its 1500 tokens at their
		// limits.
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("c")})
		baseline := approvedShape{Tasks: 2, VerificationRuns: 0, EstTokensHigh: int64Ptr(1000), EstUSDHigh: float64Ptr(2.5), EstWallSecondsHigh: float64Ptr(600)}
		if am.Growth.Baseline == nil || !reflect.DeepEqual(*am.Growth.Baseline, baseline) {
			t.Errorf("baseline = %+v, want the stored %+v: %+v", am.Growth.Baseline, baseline, am.Growth)
		}
		if want := (approvedShape{Tasks: 3, VerificationRuns: 0, EstTokensHigh: int64Ptr(1500), EstUSDHigh: float64Ptr(3.75), EstWallSecondsHigh: float64Ptr(900)}); !reflect.DeepEqual(am.Growth.Current, want) {
			t.Errorf("current = %+v, want the projected kept shape's five fields %+v", am.Growth.Current, want)
		}
		if len(am.Growth.Exceeded) != 0 || len(am.Held) != 0 {
			t.Errorf("at the allowance: exceeded = %v, held = %+v, want none", am.Growth.Exceeded, am.Held)
		}
		if want := (PlanShape{Tasks: 3, CriticalPath: 1, ExpectedWork: 12, ExpectedFix: 24, ExpectedReview: 24, EstTokensHigh: int64Ptr(1500)}); !reflect.DeepEqual(am.Shape, e.shapeOf(res.PlanID, planShapeKept)) ||
			am.Shape.Tasks != want.Tasks || am.Shape.CriticalPath != want.CriticalPath || am.Shape.ExpectedWork != want.ExpectedWork ||
			am.Shape.ExpectedFix != want.ExpectedFix || am.Shape.ExpectedReview != want.ExpectedReview || am.Shape.EstTokensHigh == nil || *am.Shape.EstTokensHigh != *want.EstTokensHigh {
			t.Errorf("result shape = %+v, want the kept shape of the rows %+v", am.Shape, e.shapeOf(res.PlanID, planShapeKept))
		}

		// History raises the estimate — the p85 is now 2000 tokens a task
		// — and every dimension goes over its limit: the fifth task past
		// the allowance of three, a verification run past none, the 10000
		// tokens past 1500. The summary names the dimensions the hold
		// does.
		f.cohort(classAnswer, "standard", 5, func(int) jobUsage { return jobUsage{in: int64Ptr(2000), wall: float64Ptr(60)} })
		am = e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "d", Spec: "d", Class: classAnswer}, {Name: "gate", Spec: "gate", Class: classAnswer, WaitLanded: true}}})
		const reason = "amendment_growth_max_pct task 5/3 run 1/0 tokens 10000/1500"
		if want := []string{"tasks", "verification_runs", "est_tokens_high"}; !slices.Equal(am.Growth.Exceeded, want) {
			t.Errorf("exceeded = %v, want %v", am.Growth.Exceeded, want)
		}
		if len(am.Held) != 2 {
			t.Fatalf("held = %+v, want the two added tasks held for growth", am.Held)
		}
		for _, h := range am.Held {
			if h.Reason != reason {
				t.Errorf("held = %+v, want the growth reason %q", h, reason)
			}
		}
		if am.Growth.Current.Tasks != 5 || am.Growth.Current.VerificationRuns != 1 || am.Growth.Current.EstTokensHigh == nil || *am.Growth.Current.EstTokensHigh != 10000 ||
			am.Shape.VerificationRuns != 1 || am.Shape.Tasks != 5 {
			t.Errorf("current = %+v, shape = %+v, want five tasks, one verification run and 10000 tokens", am.Growth.Current, am.Shape)
		}
		// The baseline stands; nothing rewrote it.
		e.wantBaseline(res.PlanID, "after the hold", `{"tasks":2,"verification_runs":0,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600}`)
	})

	t.Run("a plan with no baseline", func(t *testing.T) {
		// A plan awaiting approval was never active: no baseline stands,
		// and none is judged.
		e := newEnv(t)
		e.setSettings(`{"gate_plan": "ask", "amendment_growth_max_pct": 50}`)
		res := e.createPlan(namedAnswers("t1", "t2"))
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3", "t4")})
		if am.State != planAwaitingApproval || len(am.Held) != 0 {
			t.Fatalf("amendment = %+v, want still awaiting with nothing held", am)
		}
		if am.Growth.Baseline != nil {
			t.Errorf("baseline = %+v, want null for a plan that was never active", am.Growth.Baseline)
		}
		if want := (approvedShape{Tasks: 4}); !reflect.DeepEqual(am.Growth.Current, want) {
			t.Errorf("current = %+v, want the projected kept shape %+v", am.Growth.Current, want)
		}
		if am.Growth.Exceeded == nil || len(am.Growth.Exceeded) != 0 || am.Shape.Tasks != 4 || !reflect.DeepEqual(am.Shape, e.shapeOf(res.PlanID, planShapeKept)) {
			t.Errorf("exceeded = %#v, shape = %+v, want an empty list and the kept shape of four tasks", am.Growth.Exceeded, am.Shape)
		}
		e.wantBaseline(res.PlanID, "after the amendment", "")
	})

	t.Run("a legacy active plan", func(t *testing.T) {
		// An active plan from before the baseline stores its pre-amendment
		// kept shape first and is judged against it (§6.3), so the summary
		// carries that baseline — the one the hold read — and never a null
		// one for a plan that stands active.
		e := newEnv(t)
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		res := e.createPlan(namedAnswers("t1", "t2"))
		e.exec("UPDATE plans SET approved_shape_json = NULL WHERE id = ?", res.PlanID)
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3")})
		want := approvedShape{Tasks: 2}
		if am.Growth.Baseline == nil || !reflect.DeepEqual(*am.Growth.Baseline, want) {
			t.Errorf("baseline = %+v, want the pre-amendment kept shape %+v", am.Growth.Baseline, want)
		}
		if am.Growth.Current.Tasks != 3 || len(am.Growth.Exceeded) != 0 || len(am.Held) != 0 {
			t.Errorf("growth = %+v, want three tasks within the allowance of three and nothing held", am.Growth)
		}
		e.wantBaseline(res.PlanID, "after the first amendment", `{"tasks":2,"verification_runs":0}`)
		// The next amendment is judged against it, and says so.
		if am = e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t4")}); !slices.Equal(am.Growth.Exceeded, []string{"tasks"}) ||
			len(am.Held) != 1 || am.Held[0].Reason != "amendment_growth_max_pct task 4/3" {
			t.Errorf("the next amendment = exceeded %v, held %+v, want the tasks dimension the hold names", am.Growth.Exceeded, am.Held)
		}
	})

	t.Run("the setting off", func(t *testing.T) {
		e := newEnv(t)
		res := e.createPlan(namedAnswers("t1", "t2"))
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("t3", "t4", "t5")})
		if am.Growth.Baseline == nil || am.Growth.Baseline.Tasks != 2 || am.Growth.Current.Tasks != 5 {
			t.Errorf("growth = %+v, want the baseline of two against five tasks", am.Growth)
		}
		if am.Growth.Exceeded == nil || len(am.Growth.Exceeded) != 0 || len(am.Held) != 0 {
			t.Errorf("the setting off: exceeded = %#v, held = %+v, want an empty list and no hold", am.Growth.Exceeded, am.Held)
		}
	})

	t.Run("an amendment adding no task", func(t *testing.T) {
		// With the plan over its allowance — its eighth task held — an
		// amendment that respecifies, notes, retiers or cancels only lists
		// nothing, as it holds nothing.
		e := newEnv(t)
		res, baseline := growthPlan(e, 50, 5) // limit 7
		plan := res.PlanID
		e.amend(plan, PlanAmendment{Add: []PlanTask{
			{Name: "p", Spec: "p", Class: classAnswer, Deps: []string{"t1"}},
			{Name: "q", Spec: "q", Class: classAnswer, Deps: []string{"t1"}},
		}})
		if second := e.amend(plan, PlanAmendment{Add: namedAnswers("r")}); len(second.Held) != 1 || !slices.Equal(second.Growth.Exceeded, []string{"tasks"}) {
			t.Fatalf("the eighth task: held = %+v, exceeded = %v, want it held for growth and the tasks dimension listed", second.Held, second.Growth.Exceeded)
		}
		for _, c := range []struct {
			name string
			am   PlanAmendment
		}{
			{"a respec only", PlanAmendment{Respec: []PlanRespec{{Task: "p", Spec: "p, carefully"}}}},
			{"a note only", PlanAmendment{Note: []PlanNote{{Task: "q", Note: "look twice"}}}},
			{"a retier only", PlanAmendment{Retier: []PlanRetier{{Task: "q", Tier: "heavy"}}}},
			{"a cancel only", PlanAmendment{Cancel: cancels("q")}},
		} {
			am := e.amend(plan, c.am)
			if am.Growth.Exceeded == nil || len(am.Growth.Exceeded) != 0 || len(am.Held) != 0 {
				t.Errorf("%s: exceeded = %#v, held = %+v, want none", c.name, am.Growth.Exceeded, am.Held)
			}
			if am.Growth.Baseline == nil || am.Growth.Baseline.Tasks != 5 || !reflect.DeepEqual(am.Shape, e.shapeOf(plan, planShapeKept)) {
				t.Errorf("%s: growth = %+v, shape = %+v, want the standing baseline and the kept shape of the rows", c.name, am.Growth, am.Shape)
			}
		}
		e.wantBaseline(plan, "after them", baseline)
	})

	// The result's JSON: shape and growth under their names, exceeded an
	// empty list and never null, baseline null without one; the existing
	// fields as they encoded, by their Go names.
	raw, err := json.Marshal(AmendPlanResult{PlanID: 7, State: "active", Shape: PlanShape{Tasks: 2}, Growth: growthSummaryOf(nil, PlanShape{Tasks: 2}, 1, 50)})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"PlanID":7,"State":"active","Added":null,"Cancelled":null,"Retargeted":null,"Retiered":null,"Respecced":null,"Noted":null,"Started":null,"Held":null,"Reasons":null,` +
		`"shape":{"tasks":2,"critical_path":0,"expected_work":0,"expected_fix":0,"expected_review":0,"verification_runs":0},` +
		`"growth":{"baseline":null,"current":{"tasks":2,"verification_runs":0},"exceeded":[]}}`; string(raw) != want {
		t.Errorf("JSON = %s, want %s", raw, want)
	}
}
