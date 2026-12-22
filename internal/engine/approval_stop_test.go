package engine

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// TestEveryHoldReasonHasASetting (§6.3): every hold reason the gates
// give maps to exactly one setting, and that setting is one the project
// can set.
func TestEveryHoldReasonHasASetting(t *testing.T) {
	for _, kind := range []string{
		holdGatePlan, holdGateLand, holdMaxTasks, holdBudget, holdAmendGrowth,
		holdClass, holdPath, holdTier, holdRestart, holdExtras, holdCheck, holdToolGrants, holdRetro,
	} {
		key, ok := holdSettingOf[kind]
		if !ok {
			t.Errorf("hold reason %q has no setting", kind)
			continue
		}
		if !slices.Contains(SettingKeys, key) {
			t.Errorf("hold reason %q maps to %q, which no project set takes", kind, key)
		}
	}
}

// TestStopAskingValues: each hold reason moves its own setting just far
// enough that the hold no longer trips (§6.3).
func TestStopAskingValues(t *testing.T) {
	one := 1
	s := approvalSettings{
		MaxTasks:          &one,
		Classes:           []string{"implement", "review"},
		ProtectedPaths:    []string{"go.mod", "infra/**"},
		ApprovalTiers:     []string{"light", "heavy"},
		ApprovalRestarted: true,
		ExtraRepos:        []ExtraRepo{{Name: "docs", Repo: "example.com/other/docs"}},
		ToolGrants:        []string{"Bash(git add:*)"},
	}
	got, unchanged := stopAskingValues(s, []holdAsk{
		{kind: holdClass, item: "answer"},
		{kind: holdPath, item: "go.mod"},
		{kind: holdTier, item: "heavy"},
		{kind: holdRestart},
		{kind: holdRetro},
		{kind: holdMaxTasks, count: 4},
		{kind: holdBudget, toks: 2_000_000, usd: 5},
		// A multi-pattern grant repeats the ask, one per pattern.
		{kind: holdToolGrants, item: "Bash(git merge --no-commit:*)"},
		{kind: holdToolGrants, item: "Bash(git restore:*)"},
		{kind: holdToolGrants, item: "Bash(git add:*)"},
	})
	want := map[string]string{
		SettingApprovalClasses:        "implement+review+answer",
		SettingApprovalProtectedPaths: "infra/**",
		SettingApprovalTiers:          "light",
		SettingApprovalRestarted:      "false",
		SettingApprovalRetro:          "false",
		SettingApprovalMaxTasks:       "4",
		SettingApprovalBudget:         "2000000+$5",
		SettingApprovalToolGrants:     "Bash(git add:*)+Bash(git merge --no-commit:*)+Bash(git restore:*)",
	}
	if len(got) != len(want) {
		t.Fatalf("values = %v, want %v", got, want)
	}
	if len(unchanged) != 0 {
		t.Errorf("unchanged = %v, want none: every ask moved its setting", unchanged)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	// The last tier and path go back to the default, not to empty lists.
	got, _ = stopAskingValues(s, []holdAsk{{kind: holdTier, item: "light"}, {kind: holdTier, item: "heavy"}})
	if got[SettingApprovalTiers] != "" {
		t.Errorf("the last tier removed leaves %q, want the empty default", got[SettingApprovalTiers])
	}
	if _, ok := got[SettingApprovalClasses]; ok {
		t.Error("an ask that changes nothing wrote a setting")
	}

	// An extra repository joins the project's default list.
	got, _ = stopAskingValues(s, []holdAsk{{kind: holdExtras, extra: &ExtraRepo{Name: "web", Repo: "example.com/other/web"}}})
	if got[SettingExtraRepos] != "docs example.com/other/docs+web example.com/other/web" {
		t.Errorf("extra_repos = %q", got[SettingExtraRepos])
	}
}

// TestApprovePlanStopAskingChangesTheRules: an approval with
// --and-stop-asking releases the hold and changes the rules that held
// the plan through the project set path, recorded in the history, so
// the same plan shape runs without asking again (§6.3).
func TestApprovePlanStopAskingChangesTheRules(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 1, "approval_protected_paths": ["go.mod"], "gate_plan": "ask", "default_check": "git diff go.mod", "approval_classes": ["implement", "review"]}`)
	tasks := []PlanTask{
		{Spec: "first"},
		{Spec: "second", Class: "answer", Check: "git diff go.mod"},
	}
	res := e.createPlan(tasks)
	e.assertAwaits(res, "gate_plan is ask")

	dec, err := e.eng.ApprovePlanVersion(e.ctx, 0, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if dec.State != "active" {
		t.Fatalf("decision state = %q", dec.State)
	}
	want := []string{
		"approval_classes=implement+review+answer",
		"approval_max_tasks=2",
		"approval_protected_paths=",
		"gate_plan=auto",
	}
	if !slices.Equal(dec.Settings, want) {
		t.Fatalf("settings changed = %v, want %v", dec.Settings, want)
	}
	settings := e.str("SELECT settings FROM projects WHERE id = ?", e.project)
	for _, w := range []string{`"approval_classes":["implement","review","answer"]`, `"approval_max_tasks":2`, `"gate_plan":"auto"`} {
		if !strings.Contains(settings, w) {
			t.Errorf("settings %s lack %s", settings, w)
		}
	}
	if strings.Contains(settings, "approval_protected_paths") {
		t.Errorf("settings %s still hold the protected path", settings)
	}
	if p, ok := e.eventPayloadOf(evProjectSettingSet); !ok || p.Reason != strings.Join(want, "; ") {
		t.Errorf("project_setting_set event = %+v (%t), want the key=value pairs", p, ok)
	}

	// The same question is not asked twice: the same shape runs.
	next := e.createPlan(tasks)
	if next.State != "active" || len(next.Reasons) != 0 {
		t.Errorf("the same plan shape again = %s %v, want active with no reasons", next.State, next.Reasons)
	}
}

// TestApprovePlanWithoutStopAskingChangesNothing: without the option the
// approval behaves as before — the rules stand and history records no
// setting change (§6.3).
func TestApprovePlanWithoutStopAskingChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"gate_plan": "ask"}`)
	res := e.createPlan(nTasks(1))
	e.assertAwaits(res, "gate_plan is ask")

	dec, err := e.eng.ApprovePlan(e.ctx, 0, res.PlanID)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if len(dec.Settings) != 0 {
		t.Errorf("decision changed settings: %v", dec.Settings)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evProjectSettingSet); n != 0 {
		t.Errorf("project_setting_set events = %d, want none", n)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, "gate_plan") {
		t.Errorf("settings = %s, want gate_plan still ask", got)
	}
}

// TestPlanGateNeverHoldsForLandRules (§6.3): the tier, restart and
// budget rules hold landings and mid-plan starts, never an awaiting
// plan, so no ask for them can reach the plan approve's stop-asking.
func TestPlanGateNeverHoldsForLandRules(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_tiers": ["heavy"], "approval_restarted": true, "approval_budget": "100"}`)
	res := e.createPlan([]PlanTask{{Spec: "heavy work", Class: "implement"}})
	if res.State != "active" || len(res.Reasons) != 0 {
		t.Fatalf("the plan = %s %v, want active with no reasons", res.State, res.Reasons)
	}
	var asks []holdAsk
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		_, got, err := planHoldAsksTx(tx, e.project, res.PlanID)
		asks = got
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, a := range asks {
		if a.kind == holdTier || a.kind == holdRestart || a.kind == holdBudget {
			t.Errorf("a plan hold ask of kind %s reached the plan gate", a.kind)
		}
	}
}

// TestLandApproveStopAskingChangesTheRules: a land approval with
// --and-stop-asking releases the hold, changes the rules that held the
// landing and queues the land job (§6.3).
func TestLandApproveStopAskingChangesTheRules(t *testing.T) {
	// The author serves the heavy tier the task asks (issue #263's floor).
	e := newEnvCfg(t, func(c *Config) { c.Caps.Tier = map[string]string{"author/anthropic-1": "heavy"} })
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.set(map[string]string{SettingGateLand: GateAsk, SettingApprovalTiers: "heavy"})
	e.exec("UPDATE tasks SET effective_tier = 'heavy' WHERE id = ?", e.task)
	e.runToDone(author, reviewer)

	if n := e.landJobs(); n != 0 {
		t.Fatalf("land jobs = %d, want none while held", n)
	}
	res, err := e.eng.LandApprove(e.ctx, e.project, e.task, true)
	if err != nil {
		t.Fatalf("LandApprove: %v", err)
	}
	if !res.Released || !slices.Equal(res.Settings, []string{"approval_tiers=", "gate_land=auto"}) {
		t.Fatalf("LandApprove = %+v, want released with the rules changed", res)
	}
	if n := e.landJobs(); n != 1 {
		t.Errorf("land jobs after approve = %d, want 1", n)
	}
	settings := e.str("SELECT settings FROM projects WHERE id = ?", e.project)
	if strings.Contains(settings, "approval_tiers") {
		t.Errorf("settings %s still hold the tier", settings)
	}
	if !strings.Contains(settings, `"gate_land":"auto"`) {
		t.Errorf("settings %s lack gate_land auto", settings)
	}
	if p, ok := e.eventPayloadOf(evProjectSettingSet); !ok || !strings.Contains(p.Reason, "gate_land=auto") {
		t.Errorf("project_setting_set event = %+v (%t), want the key=value pairs", p, ok)
	}
}

// TestLandApproveStopAskingRestartedRule: a spent restart's hold maps to
// approval_restarted, which the stop-asking approval turns off (§6.3).
func TestLandApproveStopAskingRestartedRule(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.set(map[string]string{SettingApprovalRestarted: "true"})
	e.exec("INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES (?, ?, ?, '{}', '2026-01-01 00:00:00')",
		evTaskTierBumped, e.project, e.task)
	e.runToDone(author, reviewer)

	if got := e.str("SELECT reason FROM land_holds WHERE task_id = ?", e.task); !strings.Contains(got, "restarted") {
		t.Fatalf("hold reason = %q, want the restart rule", got)
	}
	res, err := e.eng.LandApprove(e.ctx, e.project, e.task, true)
	if err != nil {
		t.Fatalf("LandApprove: %v", err)
	}
	if !res.Released || !slices.Equal(res.Settings, []string{"approval_restarted=false"}) {
		t.Fatalf("LandApprove = %+v, want released with approval_restarted=false", res)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"approval_restarted":false`) {
		t.Errorf("settings = %s, want approval_restarted off", got)
	}
	if n := e.landJobs(); n != 1 {
		t.Errorf("land jobs after approve = %d, want 1", n)
	}
}

// TestProjectSetRecordsHistory: the project set path records its change
// in the history, as the approvals' stop-asking does (§6.3).
func TestProjectSetRecordsHistory(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingGatePlan: GateAsk})
	if p, ok := e.eventPayloadOf(evProjectSettingSet); !ok || p.Reason != "gate_plan=ask" {
		t.Errorf("project_setting_set event = %+v (%t), want gate_plan=ask", p, ok)
	}
}

// TestGrowthHoldAskKind (§6.3): the growth rule's ask is the structural
// holdAmendGrowth kind alone, mapped to amendment_growth_max_pct; a held
// task's event persists the kind in hold_kinds; and no path emits it — the
// asks a stop-asking approval reads never carry it, so the release of a
// growth hold writes no setting.
func TestGrowthHoldAskKind(t *testing.T) {
	ask, reason, ok := growthHoldEval(&approvedShape{Tasks: 1}, PlanShape{Tasks: 3}, 2, 50)
	if !ok || ask != (holdAsk{kind: holdAmendGrowth}) || reason != "amendment_growth_max_pct task 3/1" {
		t.Fatalf("growthHoldEval = %+v %q %v, want the growth kind alone and the reason", ask, reason, ok)
	}
	if holdAmendGrowth != "amendment_growth" {
		t.Errorf("holdAmendGrowth = %q, want amendment_growth", holdAmendGrowth)
	}
	for _, other := range []string{holdMaxTasks, holdBudget} {
		if other == holdAmendGrowth || holdSettingOf[other] == SettingAmendmentGrowthMaxPct {
			t.Errorf("the %s ask shares the growth hold's kind or setting", other)
		}
	}
	if key := holdSettingOf[holdAmendGrowth]; key != SettingAmendmentGrowthMaxPct {
		t.Errorf("holdSettingOf[%s] = %q, want %s", holdAmendGrowth, key, SettingAmendmentGrowthMaxPct)
	}

	// Persisted in hold_kinds, and kept out of the emitted asks.
	e := newEnv(t)
	e.setSettings(`{"amendment_growth_max_pct": 50}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: classAnswer}})
	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "b", Spec: "b", Class: classAnswer}}})
	if len(am.Held) != 1 {
		t.Fatalf("amendment = %+v, want the added task held for growth", am)
	}
	held := am.Held[0].TaskID
	if kinds, isHeld := e.heldKindsOf(held); !isHeld || !slices.Equal(kinds, []string{holdAmendGrowth}) {
		t.Fatalf("hold kinds = %v (held %v), want [%s]", kinds, isHeld, holdAmendGrowth)
	}
	if p, ok := e.eventPayloadOf(evTaskPlanHeld); !ok || !slices.Equal(p.HoldKinds, []string{holdAmendGrowth}) {
		t.Errorf("task_plan_held event = %+v (%t), want hold_kinds [%s]", p, ok, holdAmendGrowth)
	}
	var asks []holdAsk
	var growthHeld bool
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		_, got, _, grown, err := heldTaskEvalTx(tx, e.project, res.PlanID, []int64{held})
		asks, growthHeld = got, grown
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(asks) != 0 {
		t.Errorf("heldTaskEvalTx asks = %+v, want none: a growth hold is no count or budget ask", asks)
	}
	if !growthHeld {
		t.Error("heldTaskEvalTx growthHeld = false, want the held growth task read off its record")
	}
	dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if len(dec.Settings) != 0 || e.countEvents(evProjectSettingSet) != 0 {
		t.Errorf("a stop-asking release of a growth hold changed settings: %+v", dec.Settings)
	}
	if !slices.Equal(dec.Unchanged, []string{unchangedGrowth}) {
		t.Errorf("a stop-asking release of a growth hold answers %q, want the growth line alone", dec.Unchanged)
	}
	if got, err := e.eng.ProjectSettings(e.ctx, envRepo); err != nil {
		t.Fatal(err)
	} else if s := settingOf(t, *got, SettingAmendmentGrowthMaxPct); s.Value != "50" {
		t.Errorf("amendment_growth_max_pct = %+v after the release, want 50 unchanged", s)
	}
}

// wantHoldKinds asserts what the latest settling event of task persisted:
// that a plan rule holds it, with exactly these hold kinds.
func wantHoldKinds(t *testing.T, e *env, task int64, want []string) {
	t.Helper()
	if kinds, held := e.heldKindsOf(task); !held || !slices.Equal(kinds, want) {
		t.Errorf("hold kinds of task %d = %v (held %v), want %v", task, kinds, held, want)
	}
}

// heldEvalOf is heldTaskEvalTx over the test store: the asks it lists for
// the held tasks, and whether one is held for growth.
func heldEvalOf(t *testing.T, e *env, plan int64, held []int64) (asks []holdAsk, growthHeld bool) {
	t.Helper()
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		_, asks, _, growthHeld, err = heldTaskEvalTx(tx, e.project, plan, held)
		return err
	}); err != nil {
		t.Fatalf("evaluate the held tasks of plan %d: %v", plan, err)
	}
	return asks, growthHeld
}

// TestGrowthHoldStopAskingUnchanged (§6.3 "Reason and stop-asking"): a
// growth hold's --and-stop-asking answer is the unchanged line alone —
// no setting is written, amendment_growth_max_pct least of all — read
// off the hold record, the persisted hold_kinds, never off amend_added,
// a reason text or a re-evaluation. The count guard stays where it was
// and narrows as the design says: the count ask follows a record's own
// list, so only a hold that carries max_tasks raises approval_max_tasks.
func TestGrowthHoldStopAskingUnchanged(t *testing.T) {
	const line = "amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance"
	if unchangedGrowth != line {
		t.Fatalf("unchangedGrowth = %q, want the design's line %q", unchangedGrowth, line)
	}
	// growthSetting is amendment_growth_max_pct as the project shows it.
	growthSetting := func(t *testing.T, e *env) string {
		t.Helper()
		got, err := e.eng.ProjectSettings(e.ctx, envRepo)
		if err != nil {
			t.Fatal(err)
		}
		return settingOf(t, *got, SettingAmendmentGrowthMaxPct).Value
	}

	t.Run("a growth hold answers the unchanged line and writes no setting", func(t *testing.T) {
		// Under plan review the amendment's additions are marked, and the
		// verdict's release holds them for growth and clears the mark: the
		// answer reads the hold record, never the mark.
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		plan := growthReviewPlan(e, 50, true).PlanID // the allowance is 5 + 2: limit 7
		am := e.amend(plan, threeAdditions())
		if am.State != planReviewing {
			t.Fatalf("amended plan = %s, want %s", am.State, planReviewing)
		}
		const marked = "SELECT COUNT(*) FROM tasks WHERE plan_id = ? AND amend_added = 1"
		if got := e.int(marked, plan); got != 3 {
			t.Fatalf("added marks under review = %d, want the three additions'", got)
		}
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		if got := e.int(marked, plan); got != 0 {
			t.Fatalf("added marks after the verdict = %d, want none", got)
		}
		held := make([]int64, 0, len(am.Added))
		for _, a := range am.Added {
			held = append(held, a.TaskID)
			wantHoldKinds(t, e, a.TaskID, []string{holdAmendGrowth})
		}
		if asks, growthHeld := heldEvalOf(t, e, plan, held); !growthHeld || len(asks) != 0 {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want no ask and the growth read off the record", asks, growthHeld)
		}
		before := e.str("SELECT settings FROM projects WHERE id = ?", e.project)
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, plan, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if !slices.Equal(dec.Unchanged, []string{unchangedGrowth}) {
			t.Errorf("unchanged = %q, want the growth line alone", dec.Unchanged)
		}
		if len(dec.Settings) != 0 {
			t.Errorf("settings changed = %v, want none: a growth hold writes no setting", dec.Settings)
		}
		if n := e.countEvents(evProjectSettingSet); n != 0 {
			t.Errorf("project_setting_set events = %d, want none", n)
		}
		if after := e.str("SELECT settings FROM projects WHERE id = ?", e.project); after != before {
			t.Errorf("settings = %s, want them as they were: %s", after, before)
		}
		if got := growthSetting(t, e); got != "50" {
			t.Errorf("amendment_growth_max_pct = %s after the release, want 50 unchanged", got)
		}
		for _, id := range held {
			if got := e.taskState(id); got != taskReady {
				t.Errorf("released task %d = %q, want ready", id, got)
			}
		}
	})

	t.Run("a growth hold beside a count hold raises approval_max_tasks alone", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"approval_max_tasks": 2, "amendment_growth_max_pct": 50}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: classAnswer}})
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("b", "c")})
		if len(am.Held) != 2 {
			t.Fatalf("amendment = %+v, want both added tasks held", am)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdMaxTasks, holdAmendGrowth})
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if !slices.Equal(dec.Settings, []string{"approval_max_tasks=3"}) {
			t.Errorf("settings changed = %v, want approval_max_tasks raised to the plan's total alone", dec.Settings)
		}
		if !slices.Equal(dec.Unchanged, []string{unchangedGrowth}) {
			t.Errorf("unchanged = %q, want the growth line alone", dec.Unchanged)
		}
		if got := growthSetting(t, e); got != "50" {
			t.Errorf("amendment_growth_max_pct = %s, want 50 unchanged", got)
		}
	})

	t.Run("a growth hold acquires no count ask from a later setting change", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"amendment_growth_max_pct": 50}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: classAnswer}})
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("b")})
		if len(am.Held) != 1 {
			t.Fatalf("amendment = %+v, want the added task held for growth", am)
		}
		held := am.Held[0].TaskID
		wantHoldKinds(t, e, held, []string{holdAmendGrowth})
		// The user lowers the count limit under the plan's two tasks
		// while the hold waits: the record carries no max_tasks, so no
		// count ask answers the release.
		e.setSettings(`{"amendment_growth_max_pct": 50, "approval_max_tasks": 1}`)
		if asks, growthHeld := heldEvalOf(t, e, res.PlanID, []int64{held}); !growthHeld || len(asks) != 0 {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want no count ask and the growth read off the record", asks, growthHeld)
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if len(dec.Settings) != 0 {
			t.Errorf("settings changed = %v, want none: a growth hold is no count hold", dec.Settings)
		}
		if !slices.Equal(dec.Unchanged, []string{unchangedGrowth}) {
			t.Errorf("unchanged = %q, want the growth line alone", dec.Unchanged)
		}
	})

	t.Run("a budget re-hold that became the latest event prints no growth line", func(t *testing.T) {
		e := newEnv(t)
		e.addAgent(e.runner1, "claude", "sonnet", "work")
		e.setSettings(`{"approval_budget": "1000", "amendment_growth_max_pct": 50}`)
		// z keeps the plan open once a is done: the budget holds it as
		// it would start.
		res := e.createPlan([]PlanTask{
			{Name: "a", Spec: "a", Class: classAnswer},
			{Name: "z", Spec: "z", Class: classAnswer, Deps: []string{"a"}},
		})
		if ans := e.complete(e.leaseAny(e.runner1), budgetUsage(600, 500, nil)); ans != AnsOK {
			t.Fatal(ans)
		}
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("b", "c")})
		if len(am.Held) != 2 {
			t.Fatalf("amendment = %+v, want both additions held for growth", am)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdAmendGrowth})
		}
		// The approval releases all three, and the budget holds them all
		// again at once: each latest event now carries the budget kind
		// alone, so the growth record is superseded.
		if _, err := e.eng.ApprovePlan(e.ctx, e.project, res.PlanID); err != nil {
			t.Fatalf("approve: %v", err)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdBudget})
		}
		if asks, growthHeld := heldEvalOf(t, e, res.PlanID, []int64{am.Held[0].TaskID, am.Held[1].TaskID}); growthHeld || len(asks) != 0 {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want no ask and no growth", asks, growthHeld)
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve with --and-stop-asking: %v", err)
		}
		if len(dec.Unchanged) != 0 {
			t.Errorf("unchanged = %q, want no growth line: no task is held for growth now", dec.Unchanged)
		}
		if len(dec.Settings) != 0 {
			t.Errorf("settings changed = %v, want none", dec.Settings)
		}
		if got := growthSetting(t, e); got != "50" {
			t.Errorf("amendment_growth_max_pct = %s, want 50 unchanged", got)
		}
	})

	t.Run("a hold_kinds-null event keeps the old re-evaluation", func(t *testing.T) {
		e := newEnv(t)
		res := e.createPlan([]PlanTask{
			{Name: "a", Spec: "a", Class: classAnswer},
			{Name: "b", Spec: "b", Class: classAnswer, Deps: []string{"a"}},
		})
		e.setSettings(`{"approval_max_tasks": 1}`)
		b := res.Tasks[1].TaskID
		// A hold written before hold_kinds existed: its event carries
		// no list.
		e.exec("UPDATE tasks SET state = ? WHERE id = ?", taskNeedsForeman, b)
		e.addTaskEvent(b, e.project, evTaskPlanHeld, `{"status":"needs_foreman","reason":"held"}`)
		if kinds, held := e.heldKindsOf(b); !held || kinds != nil {
			t.Fatalf("hold kinds = %v (held %v), want nil and held", kinds, held)
		}
		// The plan's two tasks are over the limit of one: with no list to
		// narrow it, the count ask is the re-evaluation's, as before.
		if asks, growthHeld := heldEvalOf(t, e, res.PlanID, []int64{b}); growthHeld || len(asks) != 1 || asks[0] != (holdAsk{kind: holdMaxTasks, count: 2}) {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want the plan's count as the max_tasks ask", asks, growthHeld)
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if !slices.Equal(dec.Settings, []string{"approval_max_tasks=2"}) {
			t.Errorf("settings changed = %v, want approval_max_tasks raised to the plan's count", dec.Settings)
		}
		if len(dec.Unchanged) != 0 {
			t.Errorf("unchanged = %q, want none", dec.Unchanged)
		}
	})

	t.Run("a per-task-only hold under a lowered limit raises no count", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"approval_classes": ["implement"]}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}, {Name: "b", Spec: "b"}})
		am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "c", Spec: "c", Class: classAnswer}}})
		if len(am.Held) != 1 {
			t.Fatalf("amendment = %+v, want the added task held for its class", am)
		}
		held := am.Held[0].TaskID
		wantHoldKinds(t, e, held, []string{holdClass})
		// The user lowers the count limit under the plan's three tasks
		// while the hold waits: no count hold coexists, so the record's
		// list carries no max_tasks and no count ask answers the release.
		e.setSettings(`{"approval_classes": ["implement"], "approval_max_tasks": 1}`)
		if asks, growthHeld := heldEvalOf(t, e, res.PlanID, []int64{held}); growthHeld || len(asks) != 1 || asks[0] != (holdAsk{kind: holdClass, item: classAnswer}) {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want the class ask alone", asks, growthHeld)
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if !slices.Equal(dec.Settings, []string{"approval_classes=implement+answer"}) {
			t.Errorf("settings changed = %v, want the class alone, no approval_max_tasks", dec.Settings)
		}
		if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"approval_max_tasks":1`) {
			t.Errorf("settings = %s, want approval_max_tasks still 1", got)
		}
		if len(dec.Unchanged) != 0 {
			t.Errorf("unchanged = %q, want none", dec.Unchanged)
		}
	})

	t.Run("a count hold under a raised limit changes nothing", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"approval_max_tasks": 2}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a", Class: classAnswer}})
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("b", "c")})
		if len(am.Held) != 2 {
			t.Fatalf("amendment = %+v, want both added tasks held for the count", am)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdMaxTasks})
		}
		// The user raises the limit over the plan's three tasks while
		// the hold waits: the plan is no longer over it, so no ask and
		// no same-value setting change answer the release.
		e.setSettings(`{"approval_max_tasks": 5}`)
		if asks, growthHeld := heldEvalOf(t, e, res.PlanID, []int64{am.Held[0].TaskID, am.Held[1].TaskID}); growthHeld || len(asks) != 0 {
			t.Fatalf("heldTaskEvalTx = asks %+v growthHeld %v, want none", asks, growthHeld)
		}
		dec, err := e.eng.ApprovePlanVersion(e.ctx, e.project, res.PlanID, 0, true)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if len(dec.Settings) != 0 || len(dec.Unchanged) != 0 {
			t.Errorf("decision = settings %v unchanged %q, want no setting written and no line", dec.Settings, dec.Unchanged)
		}
		if n := e.countEvents(evProjectSettingSet); n != 0 {
			t.Errorf("project_setting_set events = %d, want none", n)
		}
	})
}

// TestPlanHoldKinds (§6.3): every task_plan_held writer records in
// hold_kinds each rule that holds the task, once and in reason order — the
// unreviewed added-task writer, the review's verdict release, the
// unreviewed respec writer and the plan budget's park; a budget re-hold
// after an approved growth hold becomes the latest event with the budget
// kind alone; and an event older than the field reads as held with no
// kinds.
func TestPlanHoldKinds(t *testing.T) {
	// everything trips every per-task rule under tripping: its class, a
	// protected path, a check other than the default, an extra repository
	// and a tool grant; the count and the growth allowances are on too.
	everything := PlanTask{Name: "everything", Spec: "edit go.mod", Class: classAnswer, Check: "echo other",
		ExtraRepos: []ExtraRepo{{Name: "tools", Repo: toolsHTTPS}},
		ToolGrants: []string{"Bash(git merge --no-commit:*)"}}
	const tripping = `{"approval_classes": ["implement"], "approval_protected_paths": ["go.mod"], "default_check": "echo default", "approval_max_tasks": 2, "amendment_growth_max_pct": 50}`

	t.Run("an added task, unreviewed", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(tripping)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "a"}})
		am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{everything, {Name: "plain", Spec: "plain"}}})
		if len(am.Held) != 2 {
			t.Fatalf("amendment = %+v, want both added tasks held", am)
		}
		wantHoldKinds(t, e, am.Held[0].TaskID, []string{holdClass, holdPath, holdCheck, holdExtras, holdToolGrants, holdMaxTasks, holdAmendGrowth})
		wantHoldKinds(t, e, am.Held[1].TaskID, []string{holdMaxTasks, holdAmendGrowth})
		// The payload carries the list, and the reasons run in its order,
		// the count's then the growth's last.
		raw := e.str("SELECT payload FROM events WHERE kind = ? AND task_id = ?", evTaskPlanHeld, am.Held[0].TaskID)
		if want := `"hold_kinds":["class","path","check_command","extras","tool_grants","max_tasks","amendment_growth"]`; !strings.Contains(raw, want) {
			t.Errorf("payload = %s, want %s", raw, want)
		}
		if want := "; 3 tasks, over the limit of 2; amendment_growth_max_pct task 3/1"; !strings.HasSuffix(am.Held[0].Reason, want) {
			t.Errorf("reason = %q, want it to end %q", am.Held[0].Reason, want)
		}
	})

	t.Run("the review's verdict release", func(t *testing.T) {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		e.setSettings(tripping)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Deps: []string{"a"}}})
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		am := e.amend(res.PlanID, PlanAmendment{
			Add: []PlanTask{
				{Name: "c", Spec: "edit go.mod"},
				{Name: "d", Spec: "do d", ExtraRepos: []ExtraRepo{{Name: "tools", Repo: toolsHTTPS}}},
			},
			Respec: []PlanRespec{{Task: "b", Spec: "edit go.mod too"}},
		})
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
		c, d, b := am.Added[0].TaskID, am.Added[1].TaskID, res.Tasks[1].TaskID
		for _, id := range []int64{c, d, b} {
			if got := e.taskState(id); got != taskNeedsForeman {
				t.Fatalf("task %d = %s after the verdict, want held at needs_foreman", id, got)
			}
		}
		// An added task's per-task kinds, then the count and the growth; a
		// stored extra repository included. The respecified task carries
		// its own kinds alone.
		wantHoldKinds(t, e, c, []string{holdPath, holdMaxTasks, holdAmendGrowth})
		wantHoldKinds(t, e, d, []string{holdExtras, holdMaxTasks, holdAmendGrowth})
		wantHoldKinds(t, e, b, []string{holdPath})
	})

	t.Run("a respecified task", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"default_check": "echo one"}`)
		res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Class: classReview, Deps: []string{"a"}}})
		// The rules move under the waiting b — its stored check now
		// differs from the default, its class is no longer approved — and
		// the count and the growth allowances are on.
		e.setSettings(`{"approval_classes": ["implement"], "approval_protected_paths": ["go.mod"], "default_check": "echo two", "approval_max_tasks": 1, "amendment_growth_max_pct": 50}`)
		am := e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "b", Spec: "edit go.mod", ToolGrants: []string{"Bash(git merge --no-commit:*)"}}}})
		if len(am.Held) != 1 {
			t.Fatalf("amendment = %+v, want the respecified task held", am)
		}
		wantHoldKinds(t, e, am.Held[0].TaskID, []string{holdClass, holdPath, holdCheck, holdToolGrants})
	})

	t.Run("the plan budget", func(t *testing.T) {
		e := newEnv(t)
		e.addAgent(e.runner1, "claude", "sonnet", "work")
		e.setSettings(`{"approval_budget": "1000"}`)
		res := e.createPlan([]PlanTask{
			{Name: "a", Spec: "a", Class: classAnswer},
			{Name: "b", Spec: "b", Class: classAnswer, Deps: []string{"a"}},
		})
		if ans := e.complete(e.leaseAny(e.runner1), budgetUsage(600, 500, nil)); ans != AnsOK {
			t.Fatal(ans)
		}
		wantHoldKinds(t, e, res.Tasks[1].TaskID, []string{holdBudget})
	})

	t.Run("a budget re-hold after an approved growth hold", func(t *testing.T) {
		e := newEnv(t)
		e.addAgent(e.runner1, "claude", "sonnet", "work")
		e.setSettings(`{"approval_budget": "1000", "amendment_growth_max_pct": 50}`)
		// z keeps the plan open once a is done: the budget holds it as it
		// would start.
		res := e.createPlan([]PlanTask{
			{Name: "a", Spec: "a", Class: classAnswer},
			{Name: "z", Spec: "z", Class: classAnswer, Deps: []string{"a"}},
		})
		if ans := e.complete(e.leaseAny(e.runner1), budgetUsage(600, 500, nil)); ans != AnsOK {
			t.Fatal(ans)
		}
		wantHoldKinds(t, e, res.Tasks[1].TaskID, []string{holdBudget})
		// The spend is over the budget. The amendment's two additions are
		// held for growth first: the baseline of two tasks allows three.
		am := e.amend(res.PlanID, PlanAmendment{Add: namedAnswers("b", "c")})
		if len(am.Held) != 2 {
			t.Fatalf("amendment = %+v, want both additions held", am)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdAmendGrowth})
		}
		// The approval releases everything the plan gate holds, and the
		// budget holds it all again at once: the latest event of each task
		// now carries the budget kind alone.
		dec, err := e.eng.ApprovePlan(e.ctx, e.project, res.PlanID)
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if len(dec.Held) != 3 {
			t.Fatalf("decision = %+v, want the three released tasks held again by the budget", dec)
		}
		for _, h := range am.Held {
			wantHoldKinds(t, e, h.TaskID, []string{holdBudget})
		}
		wantHoldKinds(t, e, res.Tasks[1].TaskID, []string{holdBudget})
		if got := e.int("SELECT COUNT(*) FROM events e WHERE e.kind = ? AND e.id = (SELECT MAX(id) FROM events WHERE task_id = e.task_id) AND json_extract(e.payload, '$.hold_kinds') = ?", evTaskPlanHeld, `["budget"]`); got != 3 {
			t.Errorf("latest events carrying hold_kinds [\"budget\"] alone = %d, want the three re-held tasks'", got)
		}
	})

	t.Run("an event before the field", func(t *testing.T) {
		e := newEnv(t)
		task := e.task
		if kinds, held := e.heldKindsOf(task); held || kinds != nil {
			t.Errorf("a task with no settling event reads kinds %v held %v, want none and false", kinds, held)
		}
		e.addTaskEvent(task, e.project, evTaskPlanHeld, `{"status":"needs_foreman","reason":"held"}`)
		if kinds, held := e.heldKindsOf(task); !held || kinds != nil {
			t.Errorf("a hold written before hold_kinds reads kinds %v held %v, want nil and true", kinds, held)
		}
		e.addTaskEvent(task, e.project, evTaskPlanReleased, `{"status":"pending"}`)
		if kinds, held := e.heldKindsOf(task); held || kinds != nil {
			t.Errorf("a released task reads kinds %v held %v, want none and false", kinds, held)
		}
		e.addTaskEvent(task, e.project, evTaskPlanHeld, `{"status":"needs_foreman","reason":"held","hold_kinds":["class","path"]}`)
		wantHoldKinds(t, e, task, []string{"class", "path"})
		e.addTaskEvent(task, e.project, evTaskRunning, `{}`)
		if kinds, held := e.heldKindsOf(task); held || kinds != nil {
			t.Errorf("a started task reads kinds %v held %v, want none and false", kinds, held)
		}
	})
}
