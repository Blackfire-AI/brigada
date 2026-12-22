package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/defaults"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// newPlanReviewEnv is an env with the plan review on (§6.2): the
// shared fixture turns it off, these tests turn it back to the default.
func newPlanReviewEnv(t *testing.T) *env {
	t.Helper()
	return newEnvCfg(t, func(c *Config) { c.PlanReview = nil })
}

// offerReviewer seeds, on runner 2, a codex-family agent offering the
// review class: the foreman's family (claude, offerForeman's) is the one
// a plan review must differ from.
func (e *env) offerReviewer() {
	e.t.Helper()
	e.exec(`INSERT INTO agents (runner_id, adapter, harness, model, family, account, classes, created_at, updated_at)
		VALUES (?, 'codex', 'codex', 'gpt-5', 'codex', 'codex', '["review"]', ?, ?)`, e.runner2, seedTS, seedTS)
}

// reviewVerdict completes a plan review's lease with a verdict block.
func (e *env) reviewVerdict(g *LeaseGrant, verdict, findings string) Answer {
	e.t.Helper()
	return e.complete(g, Completion{Result: fmt.Sprintf(`{"verdict":%q,"findings":%q}`, verdict, findings)})
}

// planReviewTaskLine is the header line the input renders for a task of
// the plan: its state named when it is not one that has yet to run, and
// no state at all on a pending task's unchanged line.
func (e *env) planReviewTaskLine(plan int64, name, state string) string {
	e.t.Helper()
	id := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = ?", plan, name)
	line := fmt.Sprintf("task %d %s: class implement, tier standard, effort default", id, name)
	if state != "" {
		line += ", state " + state
	}
	return line + "."
}

// theFindings is long enough to read as a verdict's real findings.
const theFindings = "The second task duplicates the first one's work; split the storage layer out before any of this runs."

// TestPlanReviewCreation: a multi-task plan of a project with the review
// on is created reviewing — every task pending, no work job, one
// plan_review job excluding the foreman's family — while a single
// review-class task, or the setting off, skips the review whole.
func TestPlanReviewCreation(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Spec: "first thing"}, {Spec: "second thing"}})
	if res.State != planReviewing {
		t.Fatalf("plan state = %q, want %s", res.State, planReviewing)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Errorf("stored plan state = %q", got)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 1 {
		t.Errorf("review round = %d, want 1", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none queued", got)
	}
	if got := e.int("SELECT COUNT(*) FROM tasks WHERE plan_id = ? AND state <> 'pending'", res.PlanID); got != 0 {
		t.Errorf("%d tasks left pending, want all held", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 1 {
		t.Fatalf("plan_review jobs = %d, want one queued", got)
	}
	if key := e.str("SELECT key FROM jobs WHERE kind = 'plan_review'"); key != planReviewKey(res.PlanID) {
		t.Errorf("plan review key = %q, want %s", key, planReviewKey(res.PlanID))
	}
	if fam := e.str("SELECT exclude_family FROM jobs WHERE kind = 'plan_review'"); fam != "claude" {
		t.Errorf("plan review excludes family %q, want claude (the foreman's)", fam)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanReviewQueued); got != 1 {
		t.Errorf("plan_review_queued events = %d, want one", got)
	}
	// The input carries every spec verbatim (§1.4) and the round.
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review'")
	for _, want := range []string{"round 1 of 2", "first thing", "second thing", `plan 2 "a plan to judge"`} {
		// The plan under review is the second plan of the fixture's store.
		if !strings.Contains(prompt, want) {
			t.Errorf("plan review input lacks %q:\n%s", want, prompt)
		}
	}
	// The foreman's own family takes nothing: a runner with only the
	// claude agent does not lease the review.
	if g := e.lease(e.runner1, nil, nil); g != nil {
		t.Fatalf("claude runner leased %s job %d, want nothing", g.Kind, g.JobID)
	}
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the plan_review job", g)
	}
	if g.AgentAdapter != "codex" || g.Agent != "codex" || g.AgentModel != "gpt-5" {
		t.Errorf("review agent = %s %s %s, want the codex reviewer", g.AgentAdapter, g.Agent, g.AgentModel)
	}

	// A single review-class task needs no review of its own.
	solo := e.createPlan([]PlanTask{{Spec: "review the branch", Class: "review"}})
	if solo.State != "active" || e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'") != 1 {
		t.Errorf("review-class task: state %s, plan_review jobs %d; want active, the one above", solo.State,
			e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'"))
	}

	// The project can turn the review off.
	e.setSettings(`{"plan_review": false}`)
	off := e.createPlan(nTasks(2))
	if off.State != "active" || e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'") != 3 {
		t.Errorf("plan_review off: state %s, work jobs %d; want active with the review-class plan's one and two more",
			off.State, e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"))
	}
}

// TestPlanReviewApproveActivatesAndQueues: an approve verdict runs the
// approval-rule evaluation as a no-review creation does — an untripped
// plan activates and its first wave queues, a tripped one awaits the
// user with the existing reasons.
func TestPlanReviewApproveActivatesAndQueues(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Deps: []string{"a"}}})
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after approve = %q, want active", got)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != verdictApprove {
		t.Errorf("recorded verdict = %q, want approve", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 1 {
		t.Errorf("work jobs = %d, want the first wave's one (b waits on a)", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE name = 'b' AND plan_id = ?", res.PlanID); got != taskPending {
		t.Errorf("task b = %s, want pending behind a", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanReviewed); got != 1 {
		t.Errorf("plan_reviewed events = %d, want one", got)
	}

	// A rule the plan trips holds it for the user after the verdict.
	e2 := newPlanReviewEnv(t)
	// An answer task trips the class hold.
	e2.setSettings(`{"approval_classes": ["implement", "review"]}`)
	e2.offerForeman(e2.runner1)
	e2.offerReviewer()
	held := e2.createPlan([]PlanTask{{Spec: "deploy it", Class: "answer"}})
	g2 := e2.lease(e2.runner2, nil, nil)
	e2.reviewVerdict(g2, verdictApprove, theFindings)
	if got := e2.str("SELECT state FROM plans WHERE id = ?", held.PlanID); got != planAwaitingApproval {
		t.Fatalf("tripped plan state after approve = %q, want %s", got, planAwaitingApproval)
	}
	if got := e2.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("tripped plan queued %d work jobs, want none", got)
	}
	if got := e2.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanAwaitingApproval); got != 1 {
		t.Errorf("plan_awaiting_approval events = %d, want one", got)
	}
	// The verdict reached the foreman: a turn was woken for it.
	if got := e2.int("SELECT COUNT(*) FROM jobs WHERE kind = 'foreman'"); got != 1 {
		t.Errorf("foreman turns = %d, want one woken with the verdict", got)
	}
}

// TestPlanReviewChangesWakesForeman: a changes verdict with a round left
// parks the plan at needs_foreman and carries the findings to the
// foreman verbatim, its turn woken.
func TestPlanReviewChangesWakesForeman(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictChanges, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planNeedsForeman {
		t.Fatalf("plan state after changes = %q, want %s (the foreman amends or accepts)", got, planNeedsForeman)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != verdictChanges {
		t.Errorf("recorded verdict = %q, want changes", got)
	}
	if got := e.str("SELECT review_findings FROM plans WHERE id = ?", res.PlanID); got != theFindings {
		t.Errorf("recorded findings = %q, want them verbatim", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC")
	if !strings.Contains(prompt, theFindings) {
		t.Errorf("the woken turn's prompt lacks the findings verbatim:\n%s", prompt)
	}
	if !strings.Contains(prompt, "changes") {
		t.Errorf("the woken turn's prompt lacks the verdict:\n%s", prompt)
	}
}

// TestPlanReviewRoundTwoForcedProceed: the foreman's amendment answers a
// changes verdict with round 2 — whose input carries the previous
// findings — and the second changes verdict proceeds through the same
// evaluation as approve, the findings recorded and shown.
func TestPlanReviewRoundTwoForcedProceed(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictChanges, theFindings)

	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Respec: []PlanRespec{{Task: "a", Spec: "do a, and only a"}},
	}); err != nil {
		t.Fatalf("amend the reviewing plan: %v", err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state after the answer = %q, want reviewing for round 2", got)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 2 {
		t.Fatalf("review round = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 1 {
		t.Fatalf("queued plan_review jobs = %d, want round 2's", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review' ORDER BY id DESC")
	if !strings.Contains(prompt, "round 2 of 2") || !strings.Contains(prompt, theFindings) {
		t.Errorf("round 2 input lacks the round or the previous findings:\n%s", prompt)
	}

	g2 := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g2, verdictChanges, "still wrong, but the rounds are spent")
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after the second changes = %q, want active (forced proceed)", got)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != verdictChanges {
		t.Errorf("recorded verdict = %q, want the second changes kept", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 1 {
		t.Errorf("work jobs = %d, want the first wave's one", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanReviewed); got != 2 {
		t.Errorf("plan_reviewed events = %d, want one per round", got)
	}
}

// TestPlanReviewCancelAnswerProceeds: an amendment that answers a changes
// verdict by cancelling a task, adding and respecifying none, asks for no
// new round; the plan proceeds through the same evaluation as approve.
func TestPlanReviewCancelAnswerProceeds(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictChanges, theFindings)

	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("b")}); err != nil {
		t.Fatalf("amend the reviewing plan: %v", err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after a cancel-only answer = %q, want active", got)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 1 {
		t.Errorf("review round = %d, want 1 (no new round)", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 0 {
		t.Errorf("queued plan_review jobs = %d, want none", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 1 {
		t.Errorf("work jobs = %d, want task a's one", got)
	}
}

// TestPlanReviewAmendmentHoldsAddedTasks: an amendment that adds tasks to
// an active plan queues a plan_review round over them; the added tasks
// stay pending until the verdict, then start — or hold alone at the plan
// gate when a per-task rule trips — while the plan's earlier work went
// on. Cancel, re-point and retier never trigger a review.
func TestPlanReviewAmendmentHoldsAddedTasks(t *testing.T) {
	e := newPlanReviewEnv(t)
	// An answer task trips the class hold.
	e.setSettings(`{"approval_classes": ["implement", "review"]}`)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	// A single review-class task skips the creation review (§6.2),
	// so the plan is active and running when the foreman adds to it.
	res := e.createPlan([]PlanTask{{Name: "solo", Spec: "look at the branch", Class: "review"}})
	if res.State != "active" {
		t.Fatalf("plan state = %q, want active", res.State)
	}
	am, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{
			{Name: "plain", Spec: "add the feature"},
			{Name: "gated", Spec: "touch infra/deploy.sh", Class: "answer"},
		},
	})
	if err != nil {
		t.Fatalf("amend: %v", err)
	}
	if am.State != planReviewing {
		t.Fatalf("amended plan state = %q, want %s", am.State, planReviewing)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Errorf("stored plan state = %q", got)
	}
	// The added tasks are held pending; the plan's own work job stays.
	if got := e.str("SELECT state FROM tasks WHERE name = 'plain' AND plan_id = ?", res.PlanID); got != taskPending {
		t.Errorf("added plain task = %s, want pending until the verdict", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE name = 'gated' AND plan_id = ?", res.PlanID); got != taskPending {
		t.Errorf("added gated task = %s, want pending until the verdict", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 1 {
		t.Errorf("work jobs = %d, want only the plan's own first one", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 1 {
		t.Fatalf("plan_review jobs = %d, want the amendment's round", got)
	}
	// The round's input names the added tasks and their specs verbatim.
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review'")
	if !strings.Contains(prompt, "add the feature") || !strings.Contains(prompt, "touch infra/deploy.sh") {
		t.Errorf("amendment round input lacks an added spec:\n%s", prompt)
	}

	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after approve = %q, want active", got)
	}
	// The plain addition started; the answer-class one holds alone.
	if got := e.str("SELECT state FROM tasks WHERE name = 'plain' AND plan_id = ?", res.PlanID); got != taskReady {
		t.Errorf("plain addition = %s, want ready and queued", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs j JOIN tasks t ON t.id = j.task_id WHERE t.name = 'plain'"); got != 1 {
		t.Errorf("plain addition queued %d work jobs, want one", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE name = 'gated' AND plan_id = ?", res.PlanID); got != taskNeedsForeman {
		t.Errorf("gated addition = %s, want needs_foreman at the plan gate", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND payload LIKE '%class answer%'", evTaskPlanHeld); got != 1 {
		t.Errorf("task_plan_held events = %d, want the gated addition's", got)
	}

	// Cancel, re-point and retier never trigger a review.
	plain := am.Added[0].TaskID
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Cancel: cancels(fmt.Sprintf("%d", plain)),
		Retier: []PlanRetier{{Task: "solo", Tier: "heavy"}},
	}); err != nil {
		t.Fatalf("cancel-and-retier amendment: %v", err)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'"); got != 1 {
		t.Errorf("plan_review jobs after cancel-and-retier = %d, want the one above", got)
	}
}

// TestPlanReviewCancelCancelsTheJob: cancelling the plan cancels its
// pending plan_review job with it.
func TestPlanReviewCancelCancelsTheJob(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	job := e.int("SELECT id FROM jobs WHERE kind = 'plan_review'")
	if job == 0 {
		t.Fatal("no plan_review job to cancel")
	}
	if _, err := e.eng.ArchiveProject(e.ctx, envRepo, true); err != nil {
		t.Fatalf("archive with cancel: %v", err)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", job); got != statusCancelled {
		t.Errorf("plan_review job = %s, want cancelled with the plan", got)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planCancelled {
		t.Errorf("plan = %s, want cancelled", got)
	}
}

// TestPlanReviewUnrunnableProceeds: a project with no reviewer at all —
// no agent of another family offers the review class — never queues the
// review job; the plan proceeds through the same evaluation as approve,
// the reason recorded and shown.
func TestPlanReviewUnrunnableProceeds(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1) // the foreman's own claude agent only
	res := e.createPlan(nTasks(2))
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active (the review cannot run)", got)
	}
	if res.State != "active" || res.JobID == 0 || res.Tasks[0].JobID == 0 || res.Tasks[1].JobID == 0 {
		t.Errorf("result = state %q, job %d, task jobs %d/%d; want active with the first wave's jobs",
			res.State, res.JobID, res.Tasks[0].JobID, res.Tasks[1].JobID)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'"); got != 0 {
		t.Errorf("plan_review jobs = %d, want none", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 2 {
		t.Errorf("work jobs = %d, want the first wave's two", got)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != planReviewSkipped {
		t.Errorf("recorded verdict = %q, want %s", got, planReviewSkipped)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC")
	if !strings.Contains(prompt, "skipped") || !strings.Contains(prompt, "review class") {
		t.Errorf("the foreman's turn lacks the skip's reason:\n%s", prompt)
	}
}

// TestPlanReviewSettingsParse: the plan review's keys parse, validate and
// refuse like the other project settings.
func TestPlanReviewSettingsParse(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		want       string
	}{
		{SettingPlanReview, "true", "true"},
		{SettingPlanReview, "false", "false"},
		{SettingPlanReviewTier, "light", "light"},
		{SettingPlanReviewTier, "heavy", "heavy"},
		{SettingPlanReviewEffort, "max", "max"},
	} {
		raw, err := parseSettingValue(tc.key, tc.value)
		if err != nil || strings.Trim(string(raw), `"`) != tc.want {
			t.Errorf("parse %s=%s = %s, %v; want %q", tc.key, tc.value, raw, err, tc.want)
		}
	}
	for _, tc := range []struct{ key, value string }{
		{SettingPlanReview, "maybe"},
		{SettingPlanReviewTier, "huge"},
		{SettingPlanReviewEffort, "extreme"},
	} {
		if _, err := parseSettingValue(tc.key, tc.value); err == nil {
			t.Errorf("parse %s=%q accepted, want a refusal", tc.key, tc.value)
		}
	}
}

// TestPlanReviewStatusShowsRoundAndVerdict: the status carries the
// review's state — the round under way, then the verdict and findings —
// so `brigada plan show`/status and the foreman's status tool read them.
func TestPlanReviewStatusShowsRoundAndVerdict(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	var plan *StatusPlan
	for i := range st.Plans {
		if st.Plans[i].ID == res.PlanID {
			plan = &st.Plans[i]
		}
	}
	if plan == nil || plan.State != planReviewing || plan.ReviewRound != 1 {
		t.Fatalf("status plan = %+v, want reviewing at round 1", plan)
	}
	if plan.ReviewVerdict != "" || plan.ReviewFindings != "" {
		t.Errorf("review = %q %q before a verdict, want neither", plan.ReviewVerdict, plan.ReviewFindings)
	}
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictChanges, theFindings)
	st, err = e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for i := range st.Plans {
		if st.Plans[i].ID == res.PlanID {
			plan = &st.Plans[i]
		}
	}
	if plan.State != planNeedsForeman || plan.ReviewRound != 1 || plan.ReviewVerdict != verdictChanges || plan.ReviewFindings != theFindings {
		t.Fatalf("status plan after changes = %+v, want parked with the verdict and findings kept", plan)
	}
}

// TestComposePlanReviewInput: the input is a pure function of its views —
// every spec verbatim, the graph by name, a task's state named whenever
// it is not pending or ready, the other active plans summarized with
// their branches, and the previous round's verdict and findings on a
// round past the first.
func TestComposePlanReviewInput(t *testing.T) {
	plan := planReviewPlanView{
		ID: 12, Title: "ship it",
		Tasks: []planReviewTaskView{
			{ID: 1, Name: "base", Title: "base", Spec: "do\nthe base\nwork", State: taskPending, Class: "", Tier: "", Effort: "high", Check: "go test ./..."},
			{ID: 2, Name: "top", Title: "top", Spec: "do the top", State: taskCancelled, Class: "deploy", Deps: []string{"base"}, Base: "base", Continue: "base"},
		},
	}
	others := []otherPlanView{{
		ID: 7, Title: "other plan",
		Tasks: []otherPlanTaskView{{ID: 3, Name: "running one", State: "running", Branch: "brigada/task-3"}},
	}}
	got := composePlanReviewInput(1, plan, nil, others, nil, "", "")
	for _, want := range []string{
		"round 1 of 2",
		`plan 12 "ship it", 2 tasks`,
		"spec, verbatim:\ndo\nthe base\nwork",
		"check: go test ./...",
		"task 1 base: class implement, tier standard, effort high.",
		"task 2 top: class deploy, tier standard, effort default, state cancelled.",
		"it waits on base; its work starts from base; it continues base.",
		`plan 7 "other plan", 1 tasks`,
		"task 3 running one: running, branch brigada/task-3.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("input lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "previous round") {
		t.Errorf("round 1 names a previous round:\n%s", got)
	}
	again := composePlanReviewInput(2, plan, nil, nil, nil, verdictChanges, theFindings)
	if !strings.Contains(again, "round 2 of 2") || !strings.Contains(again, "The previous round's verdict was changes.") ||
		!strings.Contains(again, theFindings) || !strings.Contains(again, "no other active plans") {
		t.Errorf("round 2 input lacks the round, verdict, findings or empty-others note:\n%s", again)
	}
	if composePlanReviewInput(1, plan, nil, others, nil, "", "") != got {
		t.Error("the input is not a pure function of its views")
	}
}

// TestPlanShapeOf (§6.2): the structural preflight's arithmetic — the task
// count, the critical path (the longest dependency chain), the expected
// worker, fix and review invocations from the round caps and the restart
// allowance, and the planned verification runs: the design's six rows,
// one task alone in a view — review-class, or wait_landed set, whatever
// the class, counts once.
func TestPlanShapeOf(t *testing.T) {
	view := planReviewPlanView{
		RoundCaps: RoundCaps{Fix: 2, Review: 2, Restart: 3},
		Tasks: []planReviewTaskView{
			{ID: 1, Class: "implement"},
			{ID: 2, Class: "implement", DepIDs: []int64{1}},
			{ID: 3, Class: "review", DepIDs: []int64{2}},
			{ID: 4, Class: "answer"},
			{ID: 5, Class: "implement", DepIDs: []int64{1, 4}, Caps: map[string]int{roundFix: 5, roundRestart: 1}},
		},
	}
	got := planShapeOf(view)
	if got.tasks != 5 {
		t.Errorf("tasks = %d, want 5", got.tasks)
	}
	if got.critical != 3 {
		t.Errorf("critical path = %d, want 3 (1 → 2 → 3)", got.critical)
	}
	// Defaults (fix 2, review 2, restart 3) give (1+2+2) × (3+1) = 20
	// invocations per task; task 5 overrides fix to 5 and restart to 1,
	// giving (1+5+2) × (1+1) = 16. The worker counts one per task times
	// the allowance: 4×4 + 2 = 18.
	if got.worker != 18 || got.fix != 42 || got.review != 36 {
		t.Errorf("invocations = worker %d, fix %d, review %d; want 18, 42, 36", got.worker, got.fix, got.review)
	}
	if got.verify != 1 {
		t.Errorf("verification runs = %d, want 1 (task 3 is review-class; no task sets the barrier)", got.verify)
	}

	// The design's table: verification_runs counts a task once if and
	// only if its class is review or its wait_landed barrier is set,
	// whatever its class, so a review task with the barrier is one run.
	for _, row := range []struct {
		class      string
		waitLanded bool
		want       int
	}{
		{class: classImplement, waitLanded: false, want: 0},
		{class: classImplement, waitLanded: true, want: 1},
		{class: classReview, waitLanded: false, want: 1},
		{class: classReview, waitLanded: true, want: 1},
		{class: classAnswer, waitLanded: false, want: 0},
		{class: classAnswer, waitLanded: true, want: 1},
	} {
		one := planReviewPlanView{Tasks: []planReviewTaskView{{ID: 1, Class: row.class, WaitLanded: row.waitLanded}}}
		if got := planShapeOf(one).verify; got != row.want {
			t.Errorf("class %s, wait_landed %v: verification runs = %d, want %d", row.class, row.waitLanded, got, row.want)
		}
	}
	// A barrier task in each class: one run per task, and an empty class
	// reads implement, its barrier counting too.
	barriers := planReviewPlanView{Tasks: []planReviewTaskView{
		{ID: 1, Class: classImplement, WaitLanded: true},
		{ID: 2, Class: classReview, WaitLanded: true},
		{ID: 3, Class: classAnswer, WaitLanded: true},
		{ID: 4, Class: "", WaitLanded: true},
	}}
	if got := planShapeOf(barriers).verify; got != 4 {
		t.Errorf("a barrier in every class: verification runs = %d, want 4, each task once", got)
	}
}

// TestComposePlanReviewInputShapeSection (§6.2): the input carries the
// plan's kept shape as a Plan shape: block — the twelve fields in the
// spelling of the status shape: line (PlanShapeLine), so the two surfaces
// cannot drift: every estimate range set, each as low..high; a range the
// estimator cannot compute reading insufficient_history in its place; the
// estimate ranges the block did not show before. The invocations' formula
// and the project's approval controls stay beside the block.
func TestComposePlanReviewInputShapeSection(t *testing.T) {
	plan := planReviewPlanView{
		ID: 12, Title: "ship it",
		MaxTasks: 3,
		Budget:   "2000000",
		Shape: PlanShape{
			Tasks: 3, CriticalPath: 3, ExpectedWork: 12, ExpectedFix: 24, ExpectedReview: 24, VerificationRuns: 1,
			EstTokensLow: int64Ptr(1000), EstTokensHigh: int64Ptr(2000),
			EstUSDLow: float64Ptr(1.5), EstUSDHigh: float64Ptr(2.25),
			EstWallSecondsLow: float64Ptr(600), EstWallSecondsHigh: float64Ptr(1200),
		},
		Tasks: []planReviewTaskView{
			{ID: 1, Name: "base", Class: ""},
			{ID: 2, Name: "top", Class: "deploy", DepIDs: []int64{1}},
			{ID: 3, Name: "check", Class: "review", DepIDs: []int64{2}},
		},
	}
	got := composePlanReviewInput(1, plan, nil, nil, nil, "", "")
	// The same twelve fields, in the same order and spelling as the
	// status line, under the block's own label.
	fields := strings.TrimPrefix(PlanShapeLine(plan.Shape), "shape: ")
	if want := "Plan shape: " + fields + "\n"; !strings.Contains(got, want) {
		t.Errorf("input lacks the Plan shape: block %q:\n%s", want, got)
	}
	for _, want := range []string{
		"Plan shape: tasks 3; critical_path 3; expected_work 12; expected_fix 24; expected_review 24; verification_runs 1; est_tokens 1000..2000; est_usd 1.5..2.25; est_wall_seconds 600..1200\n",
		"critical_path is the longest dependency chain; verification_runs counts tasks of the review class and tasks whose wait_landed barrier is set, each once; an est_* range is a heuristic historical estimate, never a guarantee or a budget cap, or insufficient_history where too few finished tasks exist to estimate it.\n",
		"Expected invocations are the sum over the tasks of (1 worker + fix_rounds fixes + review_rounds reviews), times the restart allowance (restart + 1).\n",
		"Approval controls: approval_max_tasks 3, approval_budget 2000000.\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("input lacks %q:\n%s", want, got)
		}
	}
	// The block, then its reading, the formula and the controls, in that
	// order and each once.
	block := "Plan shape: " + fields + "\n" +
		"critical_path is the longest dependency chain; verification_runs counts tasks of the review class and tasks whose wait_landed barrier is set, each once; an est_* range is a heuristic historical estimate, never a guarantee or a budget cap, or insufficient_history where too few finished tasks exist to estimate it.\n" +
		"Expected invocations are the sum over the tasks of (1 worker + fix_rounds fixes + review_rounds reviews), times the restart allowance (restart + 1).\n" +
		"Approval controls: approval_max_tasks 3, approval_budget 2000000.\n"
	if strings.Count(got, block) != 1 || strings.Count(got, "Plan shape:") != 1 {
		t.Errorf("the shape block stands whole %d times and its label %d times, want once each:\n%s", strings.Count(got, block), strings.Count(got, "Plan shape:"), got)
	}
	// The kept shape comes from the rows, not from the view's task list:
	// a task list the block's counts disagree with changes nothing.
	plan.Tasks = append(plan.Tasks, planReviewTaskView{ID: 4, Name: "gone", State: taskCancelled})
	if again := composePlanReviewInput(1, plan, nil, nil, nil, "", ""); !strings.Contains(again, block) {
		t.Errorf("a task of the view moved the kept shape:\n%s", again)
	}
	// An unknown range reads insufficient_history where the status line
	// prints it; the counts stand as they are.
	plan.Shape = PlanShape{Tasks: 3, CriticalPath: 3, ExpectedWork: 12, ExpectedFix: 24, ExpectedReview: 24, VerificationRuns: 2}
	if unknown := composePlanReviewInput(1, plan, nil, nil, nil, "", ""); !strings.Contains(unknown,
		"Plan shape: tasks 3; critical_path 3; expected_work 12; expected_fix 24; expected_review 24; verification_runs 2; est_tokens insufficient_history; est_usd insufficient_history; est_wall_seconds insufficient_history\n") {
		t.Errorf("input lacks the block with insufficient_history in an unknown range's place:\n%s", unknown)
	}
	if got := approvalControlsText(0, ""); got != "approval_max_tasks off, approval_budget none" {
		t.Errorf("controls off = %q, want the off and none words", got)
	}
}

// TestComposePlanReviewInputGrowth (§6.3 "Summaries and invariants"): a
// round that reviews an amendment carries the same compact growth fields
// as the plan_amend result — baseline, current and exceeded, as JSON —
// beside the shape, before the approval controls; a plan with no baseline
// reads null with exceeded an empty list, never null; and a creation's
// round carries no growth at all.
func TestComposePlanReviewInputGrowth(t *testing.T) {
	plan := planReviewPlanView{ID: 12, Title: "ship it", Shape: PlanShape{Tasks: 8}}
	growth := GrowthSummary{
		Baseline: &approvedShape{Tasks: 5, VerificationRuns: 1, EstTokensHigh: int64Ptr(1000)},
		Current:  approvedShape{Tasks: 8, VerificationRuns: 1, EstTokensHigh: int64Ptr(1500)},
		Exceeded: []string{"tasks"},
	}
	got := composePlanReviewInput(1, plan, []int64{6, 7, 8}, nil, &growth, "", "")
	const lead = "Amendment growth, the plan's approved shape (baseline) against its kept shape after the amendment (current) and the dimensions over amendment_growth_max_pct's allowance (exceeded): "
	want := lead + `{"baseline":{"tasks":5,"verification_runs":1,"est_tokens_high":1000},"current":{"tasks":8,"verification_runs":1,"est_tokens_high":1500},"exceeded":["tasks"]}` + "\n"
	if !strings.Contains(got, want) {
		t.Errorf("an amendment's round lacks the growth line %q:\n%s", want, got)
	}
	// The line stands between the invocations' formula and the approval
	// controls, once.
	if !strings.Contains(got, "times the restart allowance (restart + 1).\n"+want+"Approval controls: ") || strings.Count(got, "Amendment growth") != 1 {
		t.Errorf("the growth line does not stand once, before the approval controls:\n%s", got)
	}

	// No baseline: null, current still filled, exceeded an empty list.
	none := GrowthSummary{Current: approvedShape{Tasks: 3}, Exceeded: []string{}}
	if got := composePlanReviewInput(1, plan, []int64{2, 3}, nil, &none, "", ""); !strings.Contains(got,
		lead+`{"baseline":null,"current":{"tasks":3,"verification_runs":0},"exceeded":[]}`+"\n") {
		t.Errorf("a round without a baseline lacks the null baseline and the empty list:\n%s", got)
	}

	// A creation's round carries no growth fields.
	creation := composePlanReviewInput(1, plan, nil, nil, nil, "", "")
	if strings.Contains(creation, "Amendment growth") || strings.Contains(creation, "baseline") {
		t.Errorf("a creation's round carries growth fields:\n%s", creation)
	}
	if !strings.Contains(creation, "Expected invocations are the sum over the tasks of (1 worker + fix_rounds fixes + review_rounds reviews), times the restart allowance (restart + 1).\nApproval controls: approval_max_tasks off, approval_budget none.\n") {
		t.Errorf("a creation's round lost the formula or the controls:\n%s", creation)
	}
}

// TestPlanReviewInputMarksCancelledTask: a task cancelled under a live
// round is marked cancelled in the round the amendment work composes
// (#249), so a reviewer cannot read it as pending parallel work, while a
// pending task's line carries no state at all — a creation round, whose
// tasks are all pending, renders exactly as it did.
func TestPlanReviewInputMarksCancelledTask(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the running round", g)
	}
	first := e.str("SELECT prompt FROM jobs WHERE key = ?", planReviewKey(res.PlanID))
	for _, name := range []string{"a", "b"} {
		if want := e.planReviewTaskLine(res.PlanID, name, ""); !strings.Contains(first, want) {
			t.Errorf("round 1's input lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, ", state ") {
		t.Errorf("round 1 names a state, and every task of a creation is pending:\n%s", first)
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add:    []PlanTask{{Name: "c", Spec: "do c"}},
		Cancel: cancels("b"),
	}); err != nil {
		t.Fatalf("amend under a live round: %v", err)
	}
	e.reviewVerdict(g, verdictChanges, theFindings)
	second := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review' ORDER BY id DESC")
	if !strings.Contains(second, "round 2 of 2") {
		t.Fatalf("the changes verdict queued no round over the waiting amendment:\n%s", second)
	}
	for _, want := range []string{
		e.planReviewTaskLine(res.PlanID, "b", taskCancelled),
		e.planReviewTaskLine(res.PlanID, "a", ""),
		e.planReviewTaskLine(res.PlanID, "c", ""),
	} {
		if !strings.Contains(second, want) {
			t.Errorf("round 2's input lacks %q:\n%s", want, second)
		}
	}
}

// TestPlanReviewInputMarksDoneAndRetiredTasks: an amendment of an active
// plan composes a round over every task of it (§6.2), so a done and a
// retired task render the state they are in (#249) and the reviewer reads
// neither as work still to run.
func TestPlanReviewInputMarksDoneAndRetiredTasks(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}, {Name: "c", Spec: "do c"}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active", got)
	}
	e.exec("UPDATE tasks SET state = ? WHERE plan_id = ? AND name = 'a'", taskDone, res.PlanID)
	retired := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = 'b'", res.PlanID)
	if _, err := e.eng.Retire(e.ctx, e.project, []int64{retired}, "landed by hand on main", "foreman"); err != nil {
		t.Fatalf("retire b: %v", err)
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "d", Spec: "do d"}},
	}); err != nil {
		t.Fatalf("amend the active plan: %v", err)
	}
	in := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review' ORDER BY id DESC")
	for _, want := range []string{
		e.planReviewTaskLine(res.PlanID, "a", taskDone),
		e.planReviewTaskLine(res.PlanID, "b", taskRetired),
		e.planReviewTaskLine(res.PlanID, "c", ""),
		e.planReviewTaskLine(res.PlanID, "d", ""),
	} {
		if !strings.Contains(in, want) {
			t.Errorf("the amendment round's input lacks %q:\n%s", want, in)
		}
	}
}

// TestPlanReviewAmendedCreationRunsWholePlanRules: a creation review the
// foreman answers by adding a task reviews the whole plan again in round
// 2, and its approve runs the whole-plan rules (§6.3), so an added
// answer task, outside approval_classes, holds the plan for the user
// instead of only itself.
func TestPlanReviewAmendedCreationRunsWholePlanRules(t *testing.T) {
	e := newPlanReviewEnv(t)
	// An answer task trips the class hold.
	e.setSettings(`{"approval_classes": ["implement", "review"]}`)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)

	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "c", Spec: "deploy it", Class: "answer"}},
	}); err != nil {
		t.Fatalf("amend the reviewing plan: %v", err)
	}
	if got := e.str("SELECT review_batch FROM plans WHERE id = ?", res.PlanID); got != "" {
		t.Errorf("round 2 batch = %q, want the whole plan", got)
	}
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planAwaitingApproval {
		t.Fatalf("plan state after round 2 approve = %q, want %s", got, planAwaitingApproval)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none while the plan awaits the user", got)
	}
}

// TestPlanReviewAmendDuringLiveRoundWaits: tasks added or respecified
// while a review round runs are accepted as waiting amendment work
// (§6.2): the running round keeps judging the plan as it was queued,
// the tasks stay pending with no work queued, `status` shows the
// waiting amendment, and the round's approve verdict queues the next
// round over them instead of starting work. A verdict past the round
// cap folds the waiting tasks into the batch it applies over.
func TestPlanReviewAmendDuringLiveRoundWaits(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the running round", g)
	}
	am, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add:    []PlanTask{{Name: "c", Spec: "do c too"}},
		Respec: []PlanRespec{{Task: "a", Spec: "do a, and only a"}},
		Cancel: cancels("b"),
	})
	if err != nil {
		t.Fatalf("amend under a live round: %v", err)
	}
	if am.State != planReviewing {
		t.Fatalf("amend result state = %q, want %s (the round still runs)", am.State, planReviewing)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Errorf("plan state = %q, want reviewing", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'c'", res.PlanID); got != taskPending {
		t.Errorf("added task c = %s, want pending until the verdict", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'b'", res.PlanID); got != taskCancelled {
		t.Errorf("cancelled task b = %s, want cancelled under the round too", got)
	}
	if got := e.str("SELECT spec FROM tasks WHERE plan_id = ? AND name = 'a'", res.PlanID); got != "do a, and only a" {
		t.Errorf("respec under the round: spec = %q, want the new one", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none under the round", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'"); got != 1 {
		t.Errorf("plan_review jobs = %d, want the running round only", got)
	}
	// The waiting amendment work is recorded — the respec and the
	// addition, in that order — and shows in the status.
	waiting := fmt.Sprintf("[%d,%d]",
		e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = 'a'", res.PlanID),
		am.Added[0].TaskID)
	if got := e.str("SELECT amend_batch FROM plans WHERE id = ?", res.PlanID); got != waiting {
		t.Errorf("amend_batch = %q, want %s", got, waiting)
	}
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for i := range st.Plans {
		if st.Plans[i].ID == res.PlanID && !st.Plans[i].WaitingAmendment {
			t.Errorf("status plan = %+v, want the waiting amendment shown", st.Plans[i])
		}
	}

	// The round's approve verdict queues round 2 over the waiting
	// amendment instead of starting work: the plan keeps reviewing,
	// nothing starts, and no foreman turn is woken — the amendment is
	// already in the engine's hands.
	e.reviewVerdict(g, verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state after the approve = %q, want %s (round 2 queued)", got, planReviewing)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 2 {
		t.Fatalf("review round after the approve = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs after the approve = %d, want none: round 2 reviews the amendment", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'c'", res.PlanID); got != taskPending {
		t.Errorf("added task c after the approve = %s, want still pending", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'a'", res.PlanID); got != taskPending {
		t.Errorf("respecified task a after the approve = %s, want still pending", got)
	}
	if got := e.foremanJobs(); got != 0 {
		t.Errorf("foreman turns = %d, want none: nothing waits on the foreman", got)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanReviewed); got != 1 {
		t.Errorf("plan_reviewed events = %d, want the deferred verdict's one", got)
	}
	// Round 2 covers the waiting amendment and carries round 1's
	// verdict and findings over.
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review' ORDER BY id DESC")
	for _, want := range []string{"round 2 of 2", "do c too", "do a, and only a", theFindings} {
		if !strings.Contains(prompt, want) {
			t.Errorf("round 2 input lacks %q:\n%s", want, prompt)
		}
	}

	// A second amendment under round 2 waits the same way, and round
	// 2's verdict — the cap spent — folds the waiting tasks into the
	// batch it applies over, so the whole plan starts at once.
	g2 := e.lease(e.runner2, nil, nil)
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "d", Spec: "do d as well"}},
	}); err != nil {
		t.Fatalf("amend under round 2: %v", err)
	}
	e.reviewVerdict(g2, verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after round 2's approve = %q, want active (the rounds are spent)", got)
	}
	for _, name := range []string{"a", "c", "d"} {
		if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = ?", res.PlanID, name); got != taskReady {
			t.Errorf("task %s = %s, want ready with its work queued", name, got)
		}
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 3 {
		t.Errorf("work jobs = %d, want the three tasks' one each", got)
	}
	if got := e.str("SELECT amend_batch FROM plans WHERE id = ?", res.PlanID); got != "" {
		t.Errorf("amend_batch = %q, want cleared at the conclusion", got)
	}
}

// TestPlanReviewAmendDuringLiveRoundChangesDefers: a changes verdict
// over waiting amendment work defers like an approve does (§6.2): the
// plan does not park, the next round is queued over the amendment with
// the findings carried to it, and its verdict concludes the review.
func TestPlanReviewAmendDuringLiveRoundChangesDefers(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	g := e.lease(e.runner2, nil, nil)
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add:      []PlanTask{{Name: "c", Spec: "do c too"}},
		Retarget: []PlanRetarget{{Task: "b", Deps: []string{"a"}}},
	}); err != nil {
		t.Fatalf("amend under a live round: %v", err)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'b'", res.PlanID); got != taskPending {
		t.Errorf("retargeted task b = %s, want pending behind a under the round too", got)
	}
	e.reviewVerdict(g, verdictChanges, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state after the changes = %q, want %s (round 2 queued, no park)", got, planReviewing)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 2 {
		t.Fatalf("review round = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none", got)
	}
	if got := e.foremanJobs(); got != 0 {
		t.Errorf("foreman turns = %d, want none: the engine answers itself", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'plan_review' ORDER BY id DESC")
	if !strings.Contains(prompt, "round 2 of 2") || !strings.Contains(prompt, theFindings) || !strings.Contains(prompt, "do c too") {
		t.Errorf("round 2 input lacks the round, the findings or the added spec:\n%s", prompt)
	}
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after round 2's approve = %q, want active", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 2 {
		t.Errorf("work jobs = %d, want a's and c's (b waits on a)", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'b'", res.PlanID); got != taskPending {
		t.Errorf("task b = %s, want pending behind a", got)
	}
}

// TestPlanReviewNoReviewerAmendment: an active plan's amendment with no
// reviewer to be had judges the added tasks alone — a rule-held task
// holds by itself, the plan stays active — and the result says active
// with the started work.
func TestPlanReviewNoReviewerAmendment(t *testing.T) {
	e := newPlanReviewEnv(t)
	// An answer task trips the class hold.
	e.setSettings(`{"approval_classes": ["implement", "review"]}`)
	e.offerForeman(e.runner1) // no agent of another family
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	am, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "c", Spec: "deploy it", Class: "answer"}, {Name: "d", Spec: "do d"}},
	})
	if err != nil {
		t.Fatalf("amend: %v", err)
	}
	if am.State != "active" {
		t.Errorf("amend result state = %q, want active", am.State)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active (only the answer task holds)", got)
	}
	if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = 'c'", res.PlanID); got != taskNeedsForeman {
		t.Errorf("task c = %s, want held at %s", got, taskNeedsForeman)
	}
	started := false
	for _, s := range am.Started {
		started = started || s.Name == "d"
	}
	if !started || am.Added[1].JobID == 0 {
		t.Errorf("result started = %+v, added = %+v; want task d's work job", am.Started, am.Added)
	}
}

// TestPlanReviewHardCapProceeds: a plan review past its hard cap gives no
// verdict, and the plan proceeds instead of waiting in reviewing.
func TestPlanReviewHardCapProceeds(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) {
		c.PlanReview = nil
		c.HardCaps = map[Kind]time.Duration{KindPlanReview: time.Minute}
		c.LeaseTTL = 10 * time.Minute // the cap fires, not the expiry
	})
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	if g := e.lease(e.runner2, nil, nil); g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the plan review", g)
	}
	e.clock.Advance(2 * time.Minute)
	if rep := e.mustSweep(); len(rep.HardCapped) != 1 {
		t.Fatalf("the sweep hard-capped nothing: %+v", rep)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active after the capped review", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 2 {
		t.Errorf("work jobs = %d, want the first wave's two", got)
	}
}

// TestPlanReviewLazyApproveIsNoVerdict: an approve without substantive
// findings is no verdict, as a task review's is (§7), and counts as a
// reliability failure on the reviewer's outcome record (§8); a
// substantive approve counts as a success.
func TestPlanReviewLazyApproveIsNoVerdict(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	lazy := e.createPlan(nTasks(2))
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, "LGTM")
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", lazy.PlanID); got != planReviewNoRun {
		t.Errorf("lazy approve recorded %q, want %s", got, planReviewNoRun)
	}
	if a, s := e.outcomeOf(e.agentOf(e.runner2), "review"); a != 1 || s != 0 {
		t.Errorf("lazy approve outcome = %d/%d, want 1/0", a, s)
	}
	real := e.createPlan(nTasks(2))
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", real.PlanID); got != verdictApprove {
		t.Errorf("substantive approve recorded %q, want approve", got)
	}
	if got := e.int("SELECT COALESCE(SUM(successes), 0) FROM outcomes WHERE class = 'review'"); got != 1 {
		t.Errorf("review successes = %d, want the substantive approve's one", got)
	}
}

// TestPlanReviewAmendmentRoundTwoKeepsTheBatch: round 2 of an active
// plan's amendment review covers the tasks round 1 held as well as the
// answer's, so each still gets its per-task rules at the verdict.
func TestPlanReviewAmendmentRoundTwoKeepsTheBatch(t *testing.T) {
	e := newPlanReviewEnv(t)
	// An answer task trips the class hold.
	e.setSettings(`{"approval_classes": ["implement", "review"]}`)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)

	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Add: []PlanTask{{Name: "c", Spec: "deploy c", Class: "answer"}, {Name: "d", Spec: "deploy d", Class: "answer"}},
	}); err != nil {
		t.Fatalf("amend: %v", err)
	}
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Respec: []PlanRespec{{Task: "c", Spec: "deploy c, carefully"}},
	}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	for _, name := range []string{"c", "d"} {
		if got := e.str("SELECT state FROM tasks WHERE plan_id = ? AND name = ?", res.PlanID, name); got != taskNeedsForeman {
			t.Errorf("task %s = %s, want held at %s by the answer class", name, got, taskNeedsForeman)
		}
	}
}

// offerSecondReviewer seeds, on runner 2, a kimi-family agent offering
// the review class: another reviewer for a plan review's retry.
func (e *env) offerSecondReviewer() {
	e.t.Helper()
	e.exec(`INSERT INTO agents (runner_id, adapter, harness, model, family, account, classes, created_at, updated_at)
		VALUES (?, 'kimi', 'kimi', 'kimi-k2', 'kimi', 'kimi', '["review"]', ?, ?)`, e.runner2, seedTS, seedTS)
}

// TestPlanReviewFailedRetriesThenHolds: a plan reviewer that runs and
// gives no verdict is retried once on another reviewer, the first one
// excluded; a retry that gives none either keeps the plan reviewing and
// wakes the foreman with the reason, and the foreman's amendment that
// respecifies a task starts the next round.
func TestPlanReviewFailedRetriesThenHolds(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.offerSecondReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})

	g1 := e.lease(e.runner2, nil, nil)
	if g1 == nil || g1.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the plan review", g1)
	}
	first := e.int("SELECT agent_id FROM jobs WHERE id = ?", g1.JobID)
	e.complete(g1, Completion{Result: "I looked at it and it seems fine."})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state after a malformed review = %q, want %s (retried)", got, planReviewing)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 1 {
		t.Fatalf("queued plan_review jobs = %d, want the retry", got)
	}
	if got, want := e.str("SELECT exclude_agents FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"), fmt.Sprintf("[%d]", first); got != want {
		t.Errorf("retry exclude_agents = %s, want the first reviewer %s", got, want)
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND payload LIKE '%retried on another reviewer%'", evPlanReviewQueued); got != 1 {
		t.Errorf("retry events = %d, want one", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none while the retry runs", got)
	}

	g2 := e.lease(e.runner2, nil, nil)
	if g2 == nil || g2.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the retry", g2)
	}
	if got := e.int("SELECT agent_id FROM jobs WHERE id = ?", g2.JobID); got == first {
		t.Fatalf("the retry ran on the first reviewer %d", got)
	}
	e.complete(g2, Completion{Error: "worker CLI failed", ErrorKind: "other"})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state after the failed retry = %q, want %s (held for the foreman)", got, planReviewing)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != planReviewNoRun {
		t.Errorf("recorded verdict = %q, want %s", got, planReviewNoRun)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status IN ('queued', 'leased', 'running')"); got != 0 {
		t.Errorf("live plan_review jobs = %d, want none past the retry", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 0 {
		t.Errorf("work jobs = %d, want none: the plan did not proceed", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC")
	for _, want := range []string{"worker CLI failed", "gave no verdict either", "stays reviewing"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the woken turn's prompt lacks %q:\n%s", want, prompt)
		}
	}

	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Respec: []PlanRespec{{Task: "a", Spec: "do a, smaller"}},
	}); err != nil {
		t.Fatalf("answer the held review: %v", err)
	}
	if got := e.int("SELECT review_round FROM plans WHERE id = ?", res.PlanID); got != 2 {
		t.Errorf("review round = %d, want 2", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued' AND exclude_agents = '[]'"); got != 1 {
		t.Errorf("round 2 plan_review jobs = %d, want one, no agent excluded", got)
	}
}

// TestPlanReviewFailedNoOtherReviewerHolds: a reviewer that gives no
// verdict with no other agent to take the retry holds the plan for the
// foreman at once; a cancel-only answer lets it proceed.
func TestPlanReviewFailedNoOtherReviewerHolds(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}})
	e.complete(e.lease(e.runner2, nil, nil), Completion{Error: "usage limit reached", ErrorKind: "other"})
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state = %q, want %s", got, planReviewing)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review'"); got != 1 {
		t.Errorf("plan_review jobs = %d, want no retry", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC")
	if !strings.Contains(prompt, "no other agent can take the retry") {
		t.Errorf("the woken turn's prompt lacks the reason:\n%s", prompt)
	}
	if _, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Cancel: cancels("b")}); err != nil {
		t.Fatalf("cancel-only answer: %v", err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after a cancel-only answer = %q, want active", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 1 {
		t.Errorf("work jobs = %d, want task a's one", got)
	}
}

// TestPlanReviewLostRunnerProceeds: a plan review that lost its runner
// MaxAttempts times fails at the lease, and the plan proceeds instead of
// waiting in reviewing with no live job.
func TestPlanReviewLostRunnerProceeds(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	e.exec("UPDATE jobs SET attempts = 3 WHERE kind = 'plan_review'")
	e.lease(e.runner2, nil, nil)
	if got := e.str("SELECT status FROM jobs WHERE kind = 'plan_review'"); got != statusFailed {
		t.Errorf("plan_review job = %s, want failed", got)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active after the lost review", got)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work'"); got != 2 {
		t.Errorf("work jobs = %d, want the first wave's two", got)
	}
}

// TestPlanReviewRecoveredRoundRequeued: a reviewing plan with no live
// review job — what a recovered store holds — gets its round queued
// again, and proceeds when no reviewer can run it.
func TestPlanReviewRecoveredRoundRequeued(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) {
		c.PlanReview = nil
		c.Review.Family = ReviewFamilyRequire
	})
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	e.exec("UPDATE jobs SET status = 'failed' WHERE kind = 'plan_review'")
	recovered := func(plan int64) {
		t.Helper()
		if err := e.eng.store.Store.Update(e.ctx, func(tx *sql.Tx) error {
			return e.eng.planReviewRecoveredTx(tx, e.project, plan, e.clock.Now())
		}); err != nil {
			t.Fatalf("recover the review: %v", err)
		}
	}
	recovered(res.PlanID)
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE key = ? AND status = 'queued'", planReviewKey(res.PlanID)); got != 1 {
		t.Fatalf("queued plan_review jobs = %d, want the round requeued", got)
	}
	recovered(res.PlanID) // a live round stays the plan's review
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'plan_review' AND status = 'queued'"); got != 1 {
		t.Errorf("queued plan_review jobs = %d, want the one round", got)
	}

	e.exec("UPDATE jobs SET status = 'failed' WHERE kind = 'plan_review'")
	e.exec("UPDATE agents SET family = 'claude' WHERE family = 'codex'")
	recovered(res.PlanID)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state = %q, want active with no reviewer to be had", got)
	}
}

// TestPlanReviewInfraFailureRequeuesOnTheBackoff pins the plan review's
// infra retry (§5.1): a round whose fetch or CLI connection failed is
// requeued on the plan's key under the infra backoff — the same
// question, the same exclusions, no retry round spent and no foreman
// wake — and the retried round ends as any round does.
func TestPlanReviewInfraFailureRequeuesOnTheBackoff(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	key := planReviewKey(res.PlanID)
	leaseRound := func() *LeaseGrant {
		t.Helper()
		g := e.lease(e.runner2, nil, nil)
		if g == nil || g.Kind != KindPlanReview {
			t.Fatalf("plan review lease = %+v", g)
		}
		return g
	}
	if ans := e.complete(leaseRound(), Completion{Error: "Cannot connect to API", ErrorKind: ErrorKindInfra}); ans != AnsOK {
		t.Fatalf("complete the infra failure: %s", ans)
	}
	retry := e.int("SELECT id FROM jobs WHERE key = ? AND status = 'queued'", key)
	if retry == 0 {
		t.Fatal("no infra retry of the plan review queued")
	}
	if nb := e.str("SELECT not_before FROM jobs WHERE id = ?", retry); nb != fmtTime(e.clock.Now().Add(infraDelayFor(1))) {
		t.Errorf("retry not_before = %s, want now + %s", nb, infraDelayFor(1))
	}
	if exclude := e.str("SELECT exclude_family FROM jobs WHERE id = ?", retry); exclude != "claude" {
		t.Errorf("retry exclude_family = %q, want the foreman's family kept", exclude)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state = %q, want reviewing through the retry", got)
	}
	if got := e.foremanJobs(); got != 0 {
		t.Errorf("foreman turns = %d, want none while the window lasts", got)
	}
	if got := e.countEvents(evPlanReviewed); got != 0 {
		t.Errorf("plan_reviewed events = %d, want none through the retry", got)
	}
	// The retry runs after the backoff and its verdict moves the plan.
	e.elapse(infraDelayFor(1))
	if ans := e.reviewVerdict(leaseRound(), verdictApprove, theFindings); ans != AnsOK {
		t.Fatalf("complete the retried round: %s", ans)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Errorf("plan state after the retried round = %q, want active", got)
	}
}

// TestPlanReviewInfraWindowSpentHoldsThePlan: an outage that outlasts
// the infra retry window holds the plan for the foreman with the outage
// named (§5.1) — the round never ran, so the plan stays reviewing and
// the foreman reads why in its wake.
func TestPlanReviewInfraWindowSpentHoldsThePlan(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	key := planReviewKey(res.PlanID)
	start := e.clock.Now()
	for {
		g := e.lease(e.runner2, nil, nil)
		if g == nil || g.Kind != KindPlanReview {
			t.Fatal("no plan review round to lease")
		}
		if ans := e.complete(g, Completion{Error: "Cannot connect to API", ErrorKind: ErrorKindInfra}); ans != AnsOK {
			t.Fatalf("complete = %s", ans)
		}
		if e.countEvents(evPlanReviewed) > 0 {
			break
		}
		if e.clock.Now().Sub(start) > infraRetryWindow+30*time.Minute {
			t.Fatal("the outage outlasted the window but the plan was never held")
		}
		e.waitOutInfraRetry(key)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != planReviewing {
		t.Fatalf("plan state = %q, want reviewing: held for the foreman", got)
	}
	if got := e.str("SELECT review_verdict FROM plans WHERE id = ?", res.PlanID); got != planReviewNoRun {
		t.Errorf("recorded verdict = %q, want %s", got, planReviewNoRun)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE key = ? AND status IN ('queued', 'leased', 'running')", key); got != 0 {
		t.Errorf("live plan_review jobs = %d, want none past the window", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC")
	if !strings.Contains(prompt, "the network outage outlasted the "+capText(infraRetryWindow)+" infra retry window") {
		t.Errorf("the woken turn's prompt lacks the outage:\n%s", prompt)
	}
}

// TestPlanReviewResolvesRoleTextsAndSkills: the plan review's prompt
// resolves its role texts from the store per job (§5.9) — never a text
// in the binary: a project with neither configured runs the review on
// the contract alone, and configured texts reach the next plan's
// review in their own sections. The input names each task's ordered
// skills with their descriptions (§5.10, check (h)), and says none
// for a task without them; the job records the template version and
// the role texts' digests beside the prompt.
func TestPlanReviewResolvesRoleTextsAndSkills(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()

	// Neither role configured: no role section, none of the binary's
	// defaults, and a task without skills is named as having none.
	plain := e.createPlan(nTasks(2))
	reviewPrompt := e.str("SELECT prompt FROM jobs WHERE key = ?", planReviewKey(plain.PlanID))
	for _, tag := range []string{"<plan-review-instructions>", "<foreman-instructions>"} {
		if strings.Contains(reviewPrompt, tag) {
			t.Errorf("a not-configured role added %s:\n%s", tag, reviewPrompt)
		}
	}
	for _, role := range []string{RolePlanReview, RoleForeman} {
		if live, err := defaults.LiveRoleText(role); err == nil && strings.Contains(reviewPrompt, live) {
			t.Errorf("a not-configured %s role fell back to the binary's default text (§5.9)", role)
		}
	}
	if !strings.Contains(reviewPrompt, "skills: none") {
		t.Errorf("a task without skills is not named as having none:\n%s", reviewPrompt)
	}
	if meta := e.str("SELECT prompt_meta FROM jobs WHERE key = ?", planReviewKey(plain.PlanID)); meta != fmt.Sprintf(`{"template":%d}`, prompt.PlanReviewTemplateVersion) {
		t.Errorf("a review without role texts records prompt_meta %q; want the plan review template's version alone", meta)
	}

	// Configured texts and named skills reach the next plan's review:
	// the reviewer's own text and the foreman's as the convention the
	// plan author followed, each in its own section; the skills in
	// order with their descriptions; the meta naming template and
	// digests.
	const planReviewText = "Judge the plan against the checkout, not its telling of itself."
	const foremanText = "Plan in small steps; one concern per task."
	e.setRole(RolePlanReview, planReviewText)
	e.setRole(RoleForeman, foremanText)
	e.importSkills(
		Skill{Name: "bugfix", Description: "Reproduce the failure before fixing it.", Text: "reproduce first"},
		Skill{Name: "docs", Description: "Docs ship with the change that needs them.", Text: "write the docs"},
	)
	skilled := e.createPlan([]PlanTask{
		{Name: "fix", Spec: "fix the bug", Skills: []string{"bugfix", "docs"}},
		{Name: "walk", Spec: "no skills on this one"},
	})
	reviewPrompt = e.str("SELECT prompt FROM jobs WHERE key = ?", planReviewKey(skilled.PlanID))
	for _, want := range []string{
		"<plan-review-instructions>\n" + planReviewText + "\n</plan-review-instructions>",
		"<foreman-instructions>\n" + foremanText + "\n</foreman-instructions>",
		"skills, in order: bugfix — Reproduce the failure before fixing it.; docs — Docs ship with the change that needs them.",
		"skills: none",
	} {
		if !strings.Contains(reviewPrompt, want) {
			t.Errorf("the plan review input lacks %q:\n%s", want, reviewPrompt)
		}
	}
	meta := e.str("SELECT prompt_meta FROM jobs WHERE key = ?", planReviewKey(skilled.PlanID))
	for _, want := range []string{
		fmt.Sprintf(`"template":%d`, prompt.PlanReviewTemplateVersion),
		instructionsDigest(planReviewText),
		instructionsDigest(foremanText),
	} {
		if !strings.Contains(meta, want) {
			t.Errorf("the review's prompt_meta = %q, want it to name %q", meta, want)
		}
	}
}

func TestPlanReviewContractAndProjectJudgmentOrder(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	plain := e.createPlan(nTasks(2))
	without := e.str("SELECT prompt FROM jobs WHERE key = ?", planReviewKey(plain.PlanID))
	planText, err := defaults.LiveRoleText(RolePlanReview)
	if err != nil {
		t.Fatal(err)
	}
	foremanText, err := defaults.LiveRoleText(RoleForeman)
	if err != nil {
		t.Fatal(err)
	}
	markers := []string{"(a)", "(b)", "(c)", "(d)", "(e)", "(f)", "(g)", "(h)", "30 minutes", "5 numbered", "15 files"}
	for _, marker := range markers {
		if strings.Contains(without, marker) {
			t.Errorf("unconfigured template contains %q", marker)
		}
	}
	e.setRole(RolePlanReview, planText)
	e.setRole(RoleForeman, foremanText)
	configured := e.createPlan([]PlanTask{{Name: "first", Spec: "unique plan spec"}, {Name: "second", Spec: "another spec"}})
	got := e.str("SELECT prompt FROM jobs WHERE key = ?", planReviewKey(configured.PlanID))
	prev := -1
	for _, part := range []string{"End your final message with exactly one JSON verdict block", "<plan-review-instructions>", "<foreman-instructions>", "\n<plan-review-input>", "unique plan spec"} {
		pos := strings.Index(got, part)
		if pos <= prev {
			t.Fatalf("%q absent or out of order", part)
		}
		prev = pos
	}
	for _, marker := range markers {
		want := strings.Count(planText, marker) + strings.Count(foremanText, marker)
		if count := strings.Count(got, marker); want == 0 || count != want {
			t.Errorf("%q occurs %d times, role texts contain %d", marker, count, want)
		}
	}
}
