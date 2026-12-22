package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The plan review (§6.2): a plan — and an amendment of an active plan
// that adds or edits tasks — is reviewed before any of its work is
// queued, placed by the review family policy (issue #126) with the
// foreman as the author: an agent of a family other than the foreman's
// under review.family=require, the family steps of prefer — the
// foreman's own family and then the foreman's own agent — when no other
// family is available. The plan waits in
// planReviewing with all its tasks pending and one plan_review job on
// the key plan_review:<plan>; the verdict is the reviewer's result block
// (§7's verdict block), approve or changes with findings. Approve runs
// the approval rules (§6.3) as a no-review creation does; changes
// parks the plan at needs_foreman with the findings delivered to the
// foreman, whose amendment starts the next round or whose plan_accept
// accepts the plan as reviewed with a recorded reason. At most two
// rounds: the second changes verdict proceeds through the same
// evaluation as approve, the findings recorded and shown. A
// reviewer that cannot be had — no agent offers the
// review class, or the job never runs, runs past its hard cap or loses
// its runner too often — proceeds the same way. A reviewer that runs and
// gives no verdict is retried on another agent of the round's bounded
// set, as a task review is (§7); an exhausted set keeps the plan
// reviewing and wakes the foreman, whose amendment answers it.

// maxPlanReviewRounds is the plan review's round cap (§6.2): the
// creation's review, and one more round after a changes verdict the
// foreman answered with an amendment.
const maxPlanReviewRounds = 2

// planReviewKey is the plan review job's key: one live job per plan, so
// a plan is never reviewed twice concurrently.
func planReviewKey(plan int64) string {
	return fmt.Sprintf("plan_review:%d", plan)
}

// planReviewWanted reports whether a plan of these tasks is reviewed
// before it starts (§6.2): the project turned it off, or the plan
// is exactly one task of the review class — a review of a branch, which
// needs no review of its own.
func planReviewWanted(pr planReviewSettings, tasks []PlanTask) bool {
	if !pr.On {
		return false
	}
	if len(tasks) == 1 && classOf(tasks[0].Class).SoloSkipsPlanReview {
		return false
	}
	return true
}

// planReviewSkillView is one of a task's named skills as the plan
// review's input carries it (§5.10, check (h)): the name and the
// description the import recorded, never the text — the reviewer opens
// the SKILL.md itself and judges it.
type planReviewSkillView struct {
	Name        string
	Description string
}

// planReviewTaskView is one task of the plan under review, as the input
// names it: the spec verbatim, the check, the state, the class, the tier
// and the effort, the graph — deps by name, the base and the continued
// dep — the ordered skills the task named, its tool grants and the six
// fields the foreman sets beside the spec. A landed task (Landed set) is
// shown short: what it is, where it stands in the graph and the commit it
// landed as.
type planReviewTaskView struct {
	ID       int64
	Name     string
	Title    string
	Spec     string
	Check    string
	State    string
	Class    string
	Tier     string
	Effort   string
	Deps     []string
	DepIDs   []int64 // the same dependencies by task id, for the shape
	Base     string
	Continue string
	Skills   []planReviewSkillView
	// Caps is the task's round-caps override (§6.1), nil for the engine
	// defaults, as the shape's invocation count reads it.
	Caps map[string]int
	// ToolGrants are the Claude Code permission patterns the task grants
	// its worker (§6.1), nil for none; the reason for them is the spec's
	// own text.
	ToolGrants []string
	// Landed is the full commit sha of a done task whose landing is
	// pushed, "" for every other task.
	Landed string
	// CommitLines, Refs, Closes, WaitLanded, ReviewTier and ReviewEffort
	// are the task's own fields (§6.1), each zero when not set.
	CommitLines  []string
	Refs         []int64
	Closes       []int64
	WaitLanded   bool
	ReviewTier   string
	ReviewEffort string
}

// planReviewPlanView is the plan under review: its id, title and tasks,
// the engine's round caps, its kept shape and the project's approval
// controls (§6.3) the shape section shows beside them.
type planReviewPlanView struct {
	ID    int64
	Title string
	Tasks []planReviewTaskView
	// RoundCaps are the engine's round caps (§6.1) a task's caps
	// override key by key.
	RoundCaps RoundCaps
	// Shape is the plan's kept shape (§6.2 "Plan shape"), the twelve
	// fields as its rows stand, which the Plan shape: block shows in the
	// status shape: line's spelling.
	Shape PlanShape
	// MaxTasks is the resolved approval_max_tasks (§6.3), 0 or negative
	// when the count rule is off.
	MaxTasks int
	// Budget is the project's approval_budget (§6.3), "" when none.
	Budget string
}

// otherPlanTaskView is one task of another active plan, as the input's
// summary names it: its state and its result branch.
type otherPlanTaskView struct {
	ID     int64
	Name   string
	State  string
	Branch string
}

// otherPlanView is one other active plan of the project.
type otherPlanView struct {
	ID    int64
	Title string
	Tasks []otherPlanTaskView
}

// planShape is the plan's deterministic structural shape (§6.2): the task
// count, the critical-path length, the expected worker, fix and review
// invocations, and the planned verification runs — graph facts and round
// caps only, no historical estimates.
type planShape struct {
	tasks    int
	critical int
	worker   int
	fix      int
	review   int
	verify   int
}

// planShapeOf computes the plan review's structural shape (§6.2) from the
// view's graph and round caps: the task count; the critical path, the
// longest dependency chain; the expected invocations — the sum over the
// tasks of one worker plus fix_rounds fix rounds plus review_rounds
// review rounds, times the restart allowance (the restart cap plus one)
// — and the planned verification runs (§6.2 "Verification runs"): one
// per task whose class is review or whose wait_landed barrier is set,
// whatever its class, a review task with the barrier still one. Pure:
// the same view yields the same shape.
func planShapeOf(v planReviewPlanView) planShape {
	s := planShape{tasks: len(v.Tasks)}
	idx := make(map[int64]int, len(v.Tasks))
	for i, t := range v.Tasks {
		idx[t.ID] = i
	}
	depth := make([]int, len(v.Tasks))
	for i := range depth {
		depth[i] = -1
	}
	var walk func(int) int
	walk = func(i int) int {
		if depth[i] >= 0 {
			return depth[i]
		}
		d := 1
		for _, dep := range v.Tasks[i].DepIDs {
			if j, ok := idx[dep]; ok {
				if dj := walk(j) + 1; dj > d {
					d = dj
				}
			}
		}
		depth[i] = d
		return d
	}
	for i, t := range v.Tasks {
		if d := walk(i); d > s.critical {
			s.critical = d
		}
		fix := v.RoundCaps.Fix
		if c, ok := t.Caps[roundFix]; ok {
			fix = c
		}
		review := v.RoundCaps.Review
		if c, ok := t.Caps[roundReview]; ok {
			review = c
		}
		restart := v.RoundCaps.Restart
		if c, ok := t.Caps[roundRestart]; ok {
			restart = c
		}
		allowance := restart + 1
		s.worker += allowance
		s.fix += fix * allowance
		s.review += review * allowance
		// A string compare kept on purpose: the review class's row in the
		// class table (class.go) has no column for the structural shape's
		// verify count. The barrier counts a task of any class, the
		// review class with it included, once.
		class := classOrDefault(t.Class)
		if class == classReview || t.WaitLanded {
			s.verify++
		}
	}
	return s
}

// approvalControlsText renders the project's approval controls (§6.3)
// beside the shape: approval_max_tasks, off at 0 or below, and
// approval_budget, none when unset.
func approvalControlsText(maxTasks int, budget string) string {
	mt := "approval_max_tasks off"
	if maxTasks > 0 {
		mt = fmt.Sprintf("approval_max_tasks %d", maxTasks)
	}
	b := "approval_budget none"
	if budget != "" {
		b = "approval_budget " + budget
	}
	return mt + ", " + b
}

// planReviewLandedNote says once why the landed tasks carry no spec.
const planReviewLandedNote = "The specs of landed tasks are left out because that work has landed: the code at the named commit is the reference. " +
	"If a named commit isn't in your checkout, name it in your verdict instead of guessing about it."

// composePlanReviewInput builds the plan review's input (§6.2): the
// tasks the round covers (batch, nil or empty for the whole plan); the
// plan — every task, a landed one short (writePlanReviewTask), its kept
// shape as a Plan shape: block spelled as the status shape: line is, and,
// for a round over an amendment's tasks, the growth summary beside it
// (nil for a creation's round, which carries none); and a summary of the
// project's other active plans' tasks and branches, so the reviewer sees
// what the plan touches beside itself. A round past the first also
// carries the previous round's verdict and findings. A pure function: the
// same arguments render the same input.
func composePlanReviewInput(round int, plan planReviewPlanView, batch []int64, others []otherPlanView, growth *GrowthSummary, prevVerdict, prevFindings string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan review input, round %d of %d.\n", round, maxPlanReviewRounds)
	fmt.Fprintf(&b, "The plan under review is plan %d %q, %d tasks.\n", plan.ID, plan.Title, len(plan.Tasks))
	b.WriteString(planReviewCoverage(plan, batch) + "\n")
	// The plan's kept shape (§6.2 "Plan shape"): the twelve fields in the
	// one spelling of the status shape: line (PlanShapeLine's fields), the
	// estimate ranges included, so the two surfaces cannot drift. The
	// reviewer recomputes the invocations from the formula stated. A
	// round over an amendment carries its growth (§6.3 "Summaries and
	// invariants") as the plan_amend result does, and the project's
	// approval controls stand beside. Render-only: no gate or hold reads
	// the block.
	fmt.Fprintf(&b, "Plan shape: %s\n", planShapeFields(plan.Shape))
	b.WriteString("critical_path is the longest dependency chain; verification_runs counts tasks of the review class and tasks whose wait_landed barrier is set, each once; an est_* range is a heuristic historical estimate, never a guarantee or a budget cap, or insufficient_history where too few finished tasks exist to estimate it.\n")
	b.WriteString("Expected invocations are the sum over the tasks of (1 worker + fix_rounds fixes + review_rounds reviews), times the restart allowance (restart + 1).\n")
	if growth != nil {
		raw, err := json.Marshal(growth)
		if err != nil {
			// Unreachable: the summary holds numbers, strings and pointers.
			raw = []byte(fmt.Sprintf("%+v", *growth))
		}
		fmt.Fprintf(&b, "Amendment growth, the plan's approved shape (baseline) against its kept shape after the amendment (current) and the dimensions over amendment_growth_max_pct's allowance (exceeded): %s\n", raw)
	}
	fmt.Fprintf(&b, "Approval controls: %s.\n", approvalControlsText(plan.MaxTasks, plan.Budget))
	if prevVerdict != "" {
		b.WriteString("\nThe previous round's verdict was " + prevVerdict + ".\n")
		if prevFindings != "" {
			b.WriteString("Its findings, verbatim:\n" + prevFindings + "\n")
		}
		b.WriteString("\n")
	}
	if slices.ContainsFunc(plan.Tasks, func(t planReviewTaskView) bool { return t.Landed != "" }) {
		b.WriteString("\n" + planReviewLandedNote + "\n")
	}
	for _, t := range plan.Tasks {
		writePlanReviewTask(&b, t)
	}
	if len(others) == 0 {
		b.WriteString("\nThe project has no other active plans.\n")
	} else {
		b.WriteString("\nThe project's other active plans, summarized:\n")
		for _, o := range others {
			fmt.Fprintf(&b, "plan %d %q, %d tasks.\n", o.ID, o.Title, len(o.Tasks))
			for _, t := range o.Tasks {
				label := planReviewTaskLabel(t.ID, t.Name)
				state := t.State
				if t.Branch != "" {
					state += ", branch " + t.Branch
				}
				b.WriteString("  " + label + ": " + state + ".\n")
			}
		}
	}
	return b.String()
}

// planReviewTaskLabel names a task in the input: its id, and its name
// where it has one.
func planReviewTaskLabel(id int64, name string) string {
	label := fmt.Sprintf("task %d", id)
	if name != "" {
		label += " " + name
	}
	return label
}

// planReviewCoverage says which tasks the round covers: the batch's, in
// the plan's order, or the whole plan when there is no batch.
func planReviewCoverage(plan planReviewPlanView, batch []int64) string {
	if len(batch) == 0 {
		return "This round covers the whole plan."
	}
	var labels []string
	for _, t := range plan.Tasks {
		if slices.Contains(batch, t.ID) {
			labels = append(labels, planReviewTaskLabel(t.ID, t.Name))
		}
	}
	return "This round covers these tasks: " + strings.Join(labels, ", ") + "."
}

// writePlanReviewTask writes one task's entry. A landed task's is its
// label, title, class, state, commit and dependencies. Every other
// task's holds the class, tier, effort, the state when it is not one that
// has yet to run, the dependencies, check, skills, tool grants, the six
// fields that are set, and the spec verbatim.
func writePlanReviewTask(b *strings.Builder, t planReviewTaskView) {
	label := planReviewTaskLabel(t.ID, t.Name)
	class := classOrDefault(t.Class)
	var graph string
	if len(t.Deps) > 0 {
		graph = "it waits on " + strings.Join(t.Deps, ", ")
		if t.Base != "" {
			graph += "; its work starts from " + t.Base
		}
		if t.Continue != "" {
			graph += "; it continues " + t.Continue
		}
		graph += ".\n"
	}
	if t.Landed != "" {
		fmt.Fprintf(b, "\n%s %q: class %s, state %s, landed as %s.\n%s", label, t.Title, class, t.State, t.Landed, graph)
		return
	}
	tier := t.Tier
	if tier == "" {
		tier = adapter.TierStandard
	}
	effort := t.Effort
	if effort == "" {
		effort = "default"
	}
	// A round's input holds the plan's tasks whatever their state — an
	// amendment of an active plan composes over done, running and settled
	// tasks too — so a task that is not waiting to run names the state it
	// is in and never reads as live work.
	state := ""
	if t.State != taskPending && t.State != taskReady {
		state = ", state " + t.State
	}
	fmt.Fprintf(b, "\n%s: class %s, tier %s, effort %s%s.\n%s", label, class, tier, effort, state, graph)
	check := t.Check
	if check == "" {
		check = "none"
	}
	b.WriteString("check: " + check + "\n")
	if len(t.Skills) > 0 {
		parts := make([]string, len(t.Skills))
		for i, s := range t.Skills {
			if s.Description != "" {
				parts[i] = s.Name + " — " + s.Description
			} else {
				parts[i] = s.Name
			}
		}
		b.WriteString("skills, in order: " + strings.Join(parts, "; ") + "\n")
	} else {
		b.WriteString("skills: none\n")
	}
	if len(t.ToolGrants) > 0 {
		b.WriteString("tool grants: " + strings.Join(t.ToolGrants, ", ") + "\n")
	}
	if len(t.CommitLines) > 0 {
		b.WriteString("commit_lines, verbatim:\n" + strings.Join(t.CommitLines, "\n") + "\n")
	}
	for _, f := range []struct {
		name string
		nums []int64
	}{{"refs", t.Refs}, {"closes", t.Closes}} {
		if len(f.nums) == 0 {
			continue
		}
		nums := make([]string, len(f.nums))
		for i, n := range f.nums {
			nums[i] = strconv.FormatInt(n, 10)
		}
		b.WriteString(f.name + ": " + strings.Join(nums, ", ") + "\n")
	}
	if t.WaitLanded {
		b.WriteString("wait_landed: true\n")
	}
	if t.ReviewTier != "" {
		b.WriteString("review_tier: " + t.ReviewTier + "\n")
	}
	if t.ReviewEffort != "" {
		b.WriteString("review_effort: " + t.ReviewEffort + "\n")
	}
	if class == classImplement && len(t.Refs) == 0 && len(t.Closes) == 0 && len(t.CommitLines) == 0 {
		b.WriteString("It names no issue and no commit line.\n")
	}
	b.WriteString("spec, verbatim:\n" + t.Spec + "\n")
}

// foremanFamilyTx reads the family a plan review must differ from
// (§6.2): the family of the project's foreman agent, the one
// registered for the project's foreman harness and model. A project with
// no foreman chosen, or whose pair no runner advertises, has no family to
// exclude: any agent offering the review class may review.
func foremanFamilyTx(tx *sql.Tx, project int64) (string, error) {
	var harness, model string
	if err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", project).
		Scan(&harness, &model); err != nil {
		return "", fmt.Errorf("read the foreman of project %d: %w", project, err)
	}
	if harness == "" || model == "" {
		return "", nil
	}
	var family string
	err := tx.QueryRow("SELECT family FROM agents WHERE harness = ? AND model = ? ORDER BY id LIMIT 1", harness, model).
		Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the foreman's agent of project %d: %w", project, err)
	}
	return family, nil
}

// planReviewerAvailableTx reports whether any registered agent could
// take the project's plan review: the same structural test a review
// job's placement applies (§7), over the review class and the family
// rule the review.family setting picks (issue #126) — the foreman's
// family excluded under require, every family step under prefer —
// health and cooling aside: a broken or cooling reviewer is a wait, a
// missing one is not.
func planReviewerAvailableTx(tx *sql.Tx, reviewFamily string, project int64, family string) (bool, error) {
	review := &jobRow{ProjectID: project, Kind: KindPlanReview, ExcludeFamily: family}
	agents, _, err := qualifyingAgentRowsTx(tx, reviewFamily, 0, review, string(KindReview), "")
	if err != nil {
		return false, err
	}
	return len(agents) > 0, nil
}

// planReviewTierTx reads the tier a plan review asks for (§6.2):
// the project's plan_review.tier setting, else standard.
func planReviewTierTx(tx *sql.Tx, cfg *Config, j *jobRow) (string, error) {
	settings, err := projectApprovalTx(tx, j.ProjectID)
	if err != nil {
		return "", err
	}
	return planReviewOf(cfg, settings).Tier, nil
}

// planReviewPlanTx loads the plan under review as the input's views: its
// title, and each task with the spec verbatim, the check, the state, the
// class, the tier and effort, the graph by name, the ordered skills
// the task named (§5.10) — names and descriptions, the text never: the
// reviewer opens the SKILL.md itself — its tool grants and the six
// fields beside the spec (§6.1), and, for a done task whose landing is
// pushed, the commit it landed as.
func planReviewPlanTx(tx *sql.Tx, plan int64) (planReviewPlanView, error) {
	var view planReviewPlanView
	if err := tx.QueryRow("SELECT id, title FROM plans WHERE id = ?", plan).Scan(&view.ID, &view.Title); err != nil {
		return planReviewPlanView{}, fmt.Errorf("read plan %d: %w", plan, err)
	}
	rows, err := tx.Query(`SELECT t.id, t.name, t.title, t.spec, COALESCE(t.check_cmd, ''), t.state, t.class,
			t.tier, COALESCE(NULLIF(t.effort, ''), 'default'), COALESCE(t.skills, ''), COALESCE(t.caps, ''), t.tool_grants,
			t.commit_lines, t.refs, t.closes, t.wait_landed, t.review_tier, t.review_effort,
			CASE WHEN t.state = ? AND l.pushed = 'pushed' THEN l.commit_sha ELSE '' END
		FROM tasks t LEFT JOIN landings l ON l.task_id = t.id
		WHERE t.plan_id = ? ORDER BY t.id`, taskDone, plan)
	if err != nil {
		return planReviewPlanView{}, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
	}
	var tasks []planReviewTaskView
	for rows.Next() {
		var t planReviewTaskView
		var rawSkills, rawCaps, rawGrants, rawLines, rawRefs, rawCloses string
		if err := rows.Scan(&t.ID, &t.Name, &t.Title, &t.Spec, &t.Check, &t.State, &t.Class, &t.Tier, &t.Effort, &rawSkills, &rawCaps, &rawGrants,
			&rawLines, &rawRefs, &rawCloses, &t.WaitLanded, &t.ReviewTier, &t.ReviewEffort, &t.Landed); err != nil {
			rows.Close()
			return planReviewPlanView{}, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
		}
		t.Caps = parseTaskCaps(rawCaps)
		t.ToolGrants = parseTaskToolGrants(rawGrants)
		t.CommitLines = parseCommitLines(rawLines)
		t.Refs = parseIssueLines(rawRefs)
		t.Closes = parseIssueLines(rawCloses)
		if rawSkills != "" {
			var recorded []TaskSkill
			if err := json.Unmarshal([]byte(rawSkills), &recorded); err != nil {
				rows.Close()
				return planReviewPlanView{}, fmt.Errorf("parse the skills of task %d: %w", t.ID, err)
			}
			for _, s := range recorded {
				t.Skills = append(t.Skills, planReviewSkillView{Name: s.Name, Description: s.Description})
			}
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return planReviewPlanView{}, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
	}
	rows.Close()
	idx := map[int64]int{}
	for i := range tasks {
		idx[tasks[i].ID] = i
	}
	edges, err := tx.Query(`SELECT d.task_id, x.id, x.name, d.is_base, d.is_continue
		FROM task_deps d JOIN tasks x ON x.id = d.depends_on_task_id
		WHERE d.plan_id = ? ORDER BY d.task_id, x.id`, plan)
	if err != nil {
		return planReviewPlanView{}, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
	}
	defer edges.Close()
	for edges.Next() {
		var owner, dep int64
		var name string
		var isBase, isContinue bool
		if err := edges.Scan(&owner, &dep, &name, &isBase, &isContinue); err != nil {
			return planReviewPlanView{}, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
		}
		i, ok := idx[owner]
		if !ok {
			continue
		}
		if name != "" {
			tasks[i].Deps = append(tasks[i].Deps, name)
		} else {
			tasks[i].Deps = append(tasks[i].Deps, fmt.Sprintf("#%d", dep))
		}
		tasks[i].DepIDs = append(tasks[i].DepIDs, dep)
		if isBase {
			tasks[i].Base = name
		}
		if isContinue {
			tasks[i].Continue = name
		}
	}
	view.Tasks = tasks
	return view, edges.Err()
}

// otherActivePlansTx summarizes the project's other active plans (§6.2):
// each task's state and result branch, the context the reviewer
// reads beside the plan under review.
func otherActivePlansTx(tx *sql.Tx, project, plan int64) ([]otherPlanView, error) {
	rows, err := tx.Query(`SELECT id, title FROM plans WHERE project_id = ? AND state = 'active' AND id <> ? ORDER BY id`, project, plan)
	if err != nil {
		return nil, fmt.Errorf("read the active plans of project %d: %w", project, err)
	}
	var plans []otherPlanView
	for rows.Next() {
		var o otherPlanView
		if err := rows.Scan(&o.ID, &o.Title); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the active plans of project %d: %w", project, err)
		}
		plans = append(plans, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read the active plans of project %d: %w", project, err)
	}
	rows.Close()
	for i := range plans {
		tasks, err := tx.Query(`SELECT t.id, t.name, t.state, COALESCE(t.branch, '')
			FROM tasks t WHERE t.plan_id = ? ORDER BY t.id`, plans[i].ID)
		if err != nil {
			return nil, fmt.Errorf("read the tasks of plan %d: %w", plans[i].ID, err)
		}
		for tasks.Next() {
			var t otherPlanTaskView
			if err := tasks.Scan(&t.ID, &t.Name, &t.State, &t.Branch); err != nil {
				tasks.Close()
				return nil, fmt.Errorf("read the tasks of plan %d: %w", plans[i].ID, err)
			}
			plans[i].Tasks = append(plans[i].Tasks, t)
		}
		if err := tasks.Err(); err != nil {
			tasks.Close()
			return nil, fmt.Errorf("read the tasks of plan %d: %w", plans[i].ID, err)
		}
		tasks.Close()
	}
	return plans, nil
}

// planReviewBatchJSON encodes the task ids a round covers; "" names the
// whole plan, as a creation's review does.
func planReviewBatchJSON(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(b)
}

// planReviewBatchTx reads the batch a round covers, nil for the whole
// plan.
func planReviewBatchTx(tx *sql.Tx, plan int64) ([]int64, error) {
	var raw string
	if err := tx.QueryRow("SELECT review_batch FROM plans WHERE id = ?", plan).Scan(&raw); err != nil {
		return nil, fmt.Errorf("read the review batch of plan %d: %w", plan, err)
	}
	return parseIDBatch(raw, plan, "review batch")
}

// planAmendBatchTx reads the waiting amendment work of a plan: the
// tasks an amendment added or respecified under the running round,
// which that round's verdict sends to the next round (§6.2) instead of
// starting them.
func planAmendBatchTx(tx *sql.Tx, plan int64) ([]int64, error) {
	var raw string
	if err := tx.QueryRow("SELECT amend_batch FROM plans WHERE id = ?", plan).Scan(&raw); err != nil {
		return nil, fmt.Errorf("read the amendment batch of plan %d: %w", plan, err)
	}
	return parseIDBatch(raw, plan, "amendment batch")
}

// parseIDBatch decodes a plans row's JSON id list; "" is nil, the whole
// plan for a review batch and no waiting work for an amendment batch.
func parseIDBatch(raw string, plan int64, what string) ([]int64, error) {
	if raw == "" {
		return nil, nil
	}
	var ids []int64
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("parse the %s of plan %d: %w", what, plan, err)
	}
	return ids, nil
}

// addAmendBatchTx adds ids to the plan's waiting amendment work (§6.2):
// tasks an amendment added or respecified under the running round.
func addAmendBatchTx(tx *sql.Tx, plan int64, ids []int64, now time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	waiting, err := planAmendBatchTx(tx, plan)
	if err != nil {
		return err
	}
	merged := unionIDs(waiting, ids)
	if _, err := tx.Exec(`UPDATE plans SET amend_batch = ?, updated_at = ? WHERE id = ?`,
		planReviewBatchJSON(merged), fmtTime(now), plan); err != nil {
		return fmt.Errorf("record the waiting amendment of plan %d: %w", plan, err)
	}
	return nil
}

// unionIDs merges two id lists, each id once, in order.
func unionIDs(a, b []int64) []int64 {
	seen := make(map[int64]bool, len(a)+len(b))
	var out []int64
	for _, id := range append(a, b...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// foldWaitingBatch widens a round's batch with the plan's waiting
// amendment work (§6.2). A nil batch names the whole plan, which the
// waiting tasks are already part of, so it stays nil.
func foldWaitingBatch(batch, waiting []int64) []int64 {
	if batch == nil {
		return nil
	}
	return unionIDs(batch, waiting)
}

// queuePlanReviewRoundTx queues the plan's review round (§6.2): one
// plan_review job on the plan's key, placed by the review family policy
// with the foreman as the author (issue #126), carrying the input
// composed from the plan and the
// project's other active plans. The one-live-job-per-key rule keeps a
// plan from being reviewed twice concurrently: a submit that coalesced
// behind a live review queues nothing and changes nothing. A round
// covers the batch it is given widened by the plan's waiting amendment
// work — tasks an amendment added or respecified under the round before
// — which the round then holds for its own verdict.
func (e *Engine) queuePlanReviewRoundTx(tx *sql.Tx, project, plan, round int64, batch []int64, now time.Time) error {
	waiting, err := planAmendBatchTx(tx, plan)
	if err != nil {
		return err
	}
	batch = foldWaitingBatch(batch, waiting)
	family, err := foremanFamilyTx(tx, project)
	if err != nil {
		return err
	}
	available, err := planReviewerAvailableTx(tx, e.cfg.Review.Family, project, family)
	if err != nil {
		return err
	}
	if !available {
		// The reviewer cannot be run (§6.2): the plan proceeds
		// through the same evaluation as approve, the reason recorded.
		// The round and its batch are written first, so the evaluation
		// judges what this round covers — an amendment's tasks alone,
		// or the whole plan — not an earlier round's batch.
		if _, err := tx.Exec(`UPDATE plans SET review_round = ?, review_batch = ?, amend_batch = '', updated_at = ? WHERE id = ?`,
			round, planReviewBatchJSON(batch), fmtTime(now), plan); err != nil {
			return fmt.Errorf("record the review round of plan %d: %w", plan, err)
		}
		reason := "no agent offers the review class"
		if family != "" && !familyPrefer(e.cfg.Review.Family) {
			reason = "no agent of a family other than the foreman's offers the review class, review.family=require"
		}
		return e.planReviewConcludedTx(tx, project, plan, 0, planReviewSkipped, "", reason, now, true)
	}
	view, err := planReviewPlanTx(tx, plan)
	if err != nil {
		return err
	}
	approval, err := projectApprovalTx(tx, project)
	if err != nil {
		return err
	}
	view.MaxTasks = *approval.MaxTasks
	view.Budget = approval.Budget
	// The Plan shape: block shows the plan's kept shape (§6.2 "Plan
	// shape"), the twelve fields as the rows stand, with the project's
	// approval controls beside it. A round over an amendment's tasks — a
	// batch, where nil names the whole plan of a creation — carries its
	// growth summary too (§6.3 "Summaries and invariants"), read by the
	// inputs the verdict's release holds by (planReviewAppliedTx).
	if view.Shape, err = e.planShapeTx(tx, plan, planShapeKept); err != nil {
		return err
	}
	var growth *GrowthSummary
	if batch != nil {
		// The round reviews an amendment's tasks.
		g, err := e.planGrowthSummaryTx(tx, plan, approval)
		if err != nil {
			return err
		}
		growth = &g
	}
	others, err := otherActivePlansTx(tx, project, plan)
	if err != nil {
		return err
	}
	prevVerdict, prevFindings := "", ""
	if round > 1 {
		if err := tx.QueryRow("SELECT review_verdict, review_findings FROM plans WHERE id = ?", plan).
			Scan(&prevVerdict, &prevFindings); err != nil {
			return fmt.Errorf("read the review of plan %d: %w", plan, err)
		}
	}
	// The role texts are resolved from the store per job (§5.9), never
	// from a text in the binary: the plan reviewer's own, and the
	// foreman's as the convention the plan author followed. A role not
	// configured adds no section — the review runs on the contract
	// alone.
	planReviewText, err := storedRoleTextTx(tx, project, RolePlanReview)
	if err != nil {
		return err
	}
	foremanText, err := storedRoleTextTx(tx, project, RoleForeman)
	if err != nil {
		return err
	}
	// On base: default each role's shipped base comes first (§5.9).
	planReviewBase, err := roleBaseTx(tx, project, RolePlanReview)
	if err != nil {
		return err
	}
	foremanBase, err := roleBaseTx(tx, project, RoleForeman)
	if err != nil {
		return err
	}
	meta := promptMeta{Template: prompt.PlanReviewTemplateVersion}.withBases(foremanBase, planReviewBase)
	if planReviewText != "" {
		meta.Reviewer = instructionsDigest(planReviewText)
	}
	if foremanText != "" {
		meta.Instructions = instructionsDigest(foremanText)
	}
	text := prompt.ComposePlanReviewPrompt(composePlanReviewInput(int(round), view, batch, others, growth, prevVerdict, prevFindings),
		prompt.WithPlanReviewDefault(baseText(planReviewBase)), prompt.WithPlanReviewInstructions(planReviewText),
		prompt.WithForemanDefault(baseText(foremanBase)), prompt.WithForemanInstructions(foremanText))
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           planReviewKey(plan),
		ProjectID:     project,
		Kind:          KindPlanReview,
		Mode:          ModeFresh,
		Prompt:        text,
		PromptMeta:    marshalPromptMeta(meta),
		ExcludeFamily: family,
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		// A live review holds the key: nothing to queue, nothing to
		// change — the running round is the plan's review.
		return nil
	}
	if _, err := tx.Exec(`UPDATE plans SET review_round = ?, review_verdict = '', review_findings = '', review_batch = ?, amend_batch = '', updated_at = ?
		WHERE id = ?`, round, planReviewBatchJSON(batch), fmtTime(now), plan); err != nil {
		return fmt.Errorf("record the review round of plan %d: %w", plan, err)
	}
	var version int64
	if err := tx.QueryRow("SELECT version FROM plans WHERE id = ?", plan).Scan(&version); err != nil {
		return fmt.Errorf("read the version of plan %d: %w", plan, err)
	}
	_, err = appendEventTx(tx, evPlanReviewQueued, project, 0, sr.JobID,
		eventPayload{Plan: plan, Run: round, Version: version}, now)
	return err
}

// planReviewJobVersionTx reads the plan version a plan_review job reads,
// from the job's plan_review_queued event; 0 when the event records none
// (a job queued before versions were recorded).
func planReviewJobVersionTx(tx *sql.Tx, job int64) (int64, error) {
	var version int64
	err := tx.QueryRow(`SELECT COALESCE(json_extract(payload, '$.version'), 0) FROM events
		WHERE job_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, job, evPlanReviewQueued).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the version of review job %d: %w", job, err)
	}
	return version, nil
}

// latestPlanReviewTx returns the status of the plan's latest
// plan_reviewed event and the plan version that verdict was given for
// (§6.2): "" and 0 when the plan has none, and version 0 when the latest
// one is no review of a version — skipped, accepted, no verdict, or a
// verdict concluded over waiting amendment work nobody read. A version
// equal to plans.version says the plan has not changed since that review.
func latestPlanReviewTx(tx *sql.Tx, plan int64) (status string, version int64, err error) {
	err = tx.QueryRow(`SELECT COALESCE(json_extract(payload, '$.status'), ''), COALESCE(json_extract(payload, '$.version'), 0)
		FROM events WHERE kind = ? AND json_extract(payload, '$.plan') = ? ORDER BY id DESC LIMIT 1`,
		evPlanReviewed, plan).Scan(&status, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read the latest review of plan %d: %w", plan, err)
	}
	return status, version, nil
}

// The plan review's verdict words: the reviewer's own (§7), the
// engine's word for a round that never ran, and the word an acceptance
// records (§6.2): the foreman took the plan as reviewed.
const (
	planReviewSkipped  = "skipped"
	planReviewNoRun    = "no_verdict"
	planReviewAccepted = "accepted"
)

// planReviewBeginTx starts the plan's review at round 1 over a batch of
// task ids (nil = the whole plan), on a plan that just entered
// planReviewing.
func (e *Engine) planReviewBeginTx(tx *sql.Tx, project, plan int64, batch []int64, now time.Time) error {
	return e.queuePlanReviewRoundTx(tx, project, plan, 1, batch, now)
}

// planReviewAnswerTx queues the next round after the foreman's amendment
// answered a changes verdict (§6.2): over the whole plan again when the
// review is a creation's, so its verdict still runs the whole-plan rules
// (§6.3), else over the tasks the earlier round covered and the
// amendment's added and respecified ones. An
// amendment that adds and respecifies none — a cancel, a re-point, a
// retier — asks for no review, and the plan proceeds through the same
// evaluation as approve, as it does past the round cap; a round still
// running stays the plan's review, and the tasks the amendment added or
// respecified under it wait for its verdict (amendPlanTx records them).
func (e *Engine) planReviewAnswerTx(tx *sql.Tx, project, plan int64, batch []int64, now time.Time) error {
	var live int
	if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE key = ? AND status IN ('queued', 'leased', 'running')",
		planReviewKey(plan)).Scan(&live); err != nil {
		return fmt.Errorf("read the live review of plan %d: %w", plan, err)
	}
	if live > 0 {
		return nil
	}
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	if round >= maxPlanReviewRounds {
		return e.planReviewConcludedTx(tx, project, plan, 0, planReviewSkipped, "",
			"the plan review's rounds are spent; the plan proceeds", now, true)
	}
	if len(batch) == 0 {
		return e.planReviewConcludedTx(tx, project, plan, 0, planReviewSkipped, "",
			"the amendment added or respecified no task; the plan proceeds", now, true)
	}
	reviewed, err := planReviewBatchTx(tx, plan)
	if err != nil {
		return err
	}
	if reviewed == nil {
		batch = nil // a creation's review: the whole plan, as amended
	} else {
		// An amendment's review covers every task its rounds held,
		// the earlier round's with the answer's, so none starts at
		// the verdict without its per-task rules.
		batch = unionIDs(reviewed, batch)
	}
	return e.queuePlanReviewRoundTx(tx, project, plan, round+1, batch, now)
}

// planReviewCompletedTx applies a plan_review job's completion (§6.2):
// the verdict block read as a task review reads it (§7). Approve
// runs the approval rules as a no-review creation does; changes carries
// the findings to the foreman and waits for its amendment, unless the
// rounds are spent, when the plan proceeds with the findings recorded.
// Both substantive verdicts count as successful reviews on the outcome
// record, as a task review's do (§8); anything else — no block, a
// malformed one, an approve without substantive findings, a run that
// ended in an error — is no verdict and records a reliability failure,
// retried on another reviewer of the round's bounded set and then held
// for the foreman (planReviewFailedTx). A reviewer that could not run at
// all — quota, auth, setup, infrastructure — is an availability event
// and charges nothing, and neither does a prompt too big for its CLI.
func (e *Engine) planReviewCompletedTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	plan := planReviewOfJobTx(job)
	if plan == 0 {
		return nil
	}
	var state string
	if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", plan).Scan(&state); err != nil {
		return fmt.Errorf("read plan %d: %w", plan, err)
	}
	if state != planReviewing {
		return nil // a late answer for a plan the foreman or user ended
	}
	var v verdictBlock
	haveVerdict := c.Error == "" && json.Unmarshal([]byte(c.Result), &v) == nil &&
		(v.Verdict == verdictApprove || v.Verdict == verdictChanges)
	switch {
	case haveVerdict && v.Verdict == verdictApprove && len(v.Findings) >= minSubstantiveFindings:
		// A substantive approve counts on the reviewer's outcome
		// record, as a task review's does (§7).
		if err := recordOutcomeTx(tx, job, now); err != nil {
			return err
		}
		return e.planReviewConcludedTx(tx, job.ProjectID, plan, job.ID, verdictApprove, v.Findings, "", now, false)
	case haveVerdict && v.Verdict == verdictChanges:
		// A substantive changes verdict is a successful review too (§8).
		if err := recordOutcomeTx(tx, job, now); err != nil {
			return err
		}
		return e.planReviewConcludedTx(tx, job.ProjectID, plan, job.ID, verdictChanges, v.Findings, "", now, false)
	default:
		reason := "no verdict in the plan review result"
		switch {
		case c.Error != "":
			reason = c.Error
		case haveVerdict:
			reason = "approve without substantive findings"
		}
		if c.ErrorKind == ErrorKindInfra {
			if handled, err := e.retryPlanReviewInfraTx(tx, job, plan, c, now); handled || err != nil {
				return err
			}
		}
		if reviewFailureCharged(c) {
			if err := recordReviewFailureTx(tx, job, now); err != nil {
				return err
			}
		}
		return e.planReviewFailedTx(tx, job, plan, reason, now)
	}
}

// retryPlanReviewInfraTx answers a plan review that failed on the
// job's own plumbing (§5.1) as a task job's infra failure is answered:
// the same question is requeued on the plan's key — the same
// exclusions, held out of leasing for the infra backoff's not-before —
// until the streak fills the retry window, spending no retry round and
// waking nobody. A spent window holds the plan for the foreman with the
// outage named, as an unusable review holds it (§6.2); a hold with no
// streak names the failure alone.
func (e *Engine) retryPlanReviewInfraTx(tx *sql.Tx, job *jobRow, plan int64, c Completion, now time.Time) (bool, error) {
	streak, err := infraStreakTx(tx, job.Key)
	if err != nil {
		return false, err
	}
	spent := infraRunSpent(streak)
	if streak == 0 || spent {
		return true, e.planReviewHeldTx(tx, job.ProjectID, plan, "", infraParkText(c.Error, spent), now)
	}
	// The completing job freed the key earlier in this transaction, so
	// no live job can hold this submit; any answer but a created job
	// would lose the round silently.
	notBefore := now.Add(infraDelayFor(streak))
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		Kind:          KindPlanReview,
		Mode:          ModeFresh,
		Prompt:        job.Prompt,
		PromptMeta:    job.PromptMeta,
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: job.ExcludeAgents,
		NotBefore:     notBefore,
	}, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		return false, fmt.Errorf("queue the infra retry of plan %d: submit %s answered %s", plan, job.Key, sr.Answer)
	}
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return false, fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	// The retry carries the same input, so it reads the same version.
	version, err := planReviewJobVersionTx(tx, job.ID)
	if err != nil {
		return false, err
	}
	reason := fmt.Sprintf("the plan review is retried, not leased before %s, after an %s",
		fmtTime(notBefore), infraFailureText(c.Error))
	_, err = appendEventTx(tx, evPlanReviewQueued, job.ProjectID, 0, sr.JobID,
		eventPayload{Plan: plan, Run: round, Version: version, Reason: boundNote(reason)}, now)
	return true, err
}

// planReviewFailedTx answers a plan review that ran and gave no verdict
// as a task review's unusable answer is answered (§7): on another
// reviewer of the round's logical attempt — the same question on the
// plan's key, the failed agents excluded for the whole attempt, at most
// maxStageAgents distinct agents in all, not counting the ones the prompt
// was too big for (sizeRefusals) — and when the bound is reached or no
// other agent can take it, the plan stays reviewing and the
// foreman is woken with the reason (planReviewHeldTx). A plan_review
// job is never leased by an agent-less runner, so a run always names
// its agent.
func (e *Engine) planReviewFailedTx(tx *sql.Tx, job *jobRow, plan int64, reason string, now time.Time) error {
	excluded := appendExcluded(job.ExcludeAgents, job.AgentID)
	refusals, err := sizeRefusalsTx(tx, job, excluded)
	if err != nil {
		return err
	}
	spent := len(excluded)-refusals.count >= maxStageAgents
	retry := &jobRow{ProjectID: job.ProjectID, Kind: KindPlanReview, ExcludeFamily: job.ExcludeFamily, ExcludeAgents: excluded}
	noAgent, err := noReviewAgentTx(tx, e.cfg.Review.Family, retry)
	if err != nil {
		return err
	}
	if job.AgentID == 0 || spent || noAgent {
		why := "; the retry on another reviewer gave no verdict either"
		if noAgent && !spent && (len(job.ExcludeAgents) == 0 || refusals.count > 0) {
			why = "; no other agent can take the retry"
			if len(excluded) == 1 && familyPrefer(e.cfg.Review.Family) {
				// The family steps found no one but the excluded reviewer
				// (issue #126): say so, since no family rule is the cause.
				why += ": the only available reviewer was the one excluded"
			}
		}
		// The refusals for size lead, with the size, the limit and the
		// agents; the judged review's own error is then already said.
		if refusals.judged {
			reason = strings.TrimPrefix(why, "; ")
		} else {
			reason += why
		}
		lead := refusals.text()
		if lead != "" && len(refusals.others) > 0 {
			lead += "; also tried: " + cutRune(strings.Join(refusals.others, ", "), 180)
		}
		return e.planReviewHeldTx(tx, job.ProjectID, plan, lead, reason, now)
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		Kind:          KindPlanReview,
		Mode:          ModeFresh,
		Prompt:        job.Prompt,
		PromptMeta:    job.PromptMeta,
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: excluded,
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		// The failed run freed the key earlier in this transaction: no
		// answer but a created job is expected.
		return fmt.Errorf("queue the review retry of plan %d: submit %s answered %s", plan, job.Key, sr.Answer)
	}
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	// The retry carries the same input, so it reads the same version.
	version, err := planReviewJobVersionTx(tx, job.ID)
	if err != nil {
		return err
	}
	_, err = appendEventTx(tx, evPlanReviewQueued, job.ProjectID, 0, sr.JobID,
		eventPayload{Plan: plan, Run: round, Version: version, Reason: boundNote(reason + "; retried on another reviewer")}, now)
	return err
}

// planReviewHeldTx keeps a plan whose review gave no verdict reviewing
// (§6.2): the verdict is recorded as no verdict, and the reason reaches
// the foreman with a wake. Its amendment answers: one that adds or
// respecifies tasks starts the next round while one is left, and one that
// adds and respecifies none — a cancel, a retier — lets the plan proceed.
// lead, when set, opens the reason on top of the note's bound, so neither
// it nor the ways to answer are cut for the other.
func (e *Engine) planReviewHeldTx(tx *sql.Tx, project, plan int64, lead, reason string, now time.Time) error {
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	if _, err := tx.Exec(`UPDATE plans SET review_verdict = ?, review_findings = '', updated_at = ? WHERE id = ?`,
		planReviewNoRun, fmtTime(now), plan); err != nil {
		return fmt.Errorf("record the review verdict of plan %d: %w", plan, err)
	}
	note := boundNote(reason + "; the plan stays reviewing: amend it to answer — adding or respecifying tasks starts another round, " +
		"an amendment that adds and respecifies none (a cancel, a retier) lets the plan proceed")
	if lead != "" {
		note = lead + "; " + note
	}
	if err := inboxEventTx(tx, evPlanReviewed, project, 0, 0,
		eventPayload{Plan: plan, Status: planReviewNoRun, Reason: note, Run: round}, now); err != nil {
		return err
	}
	return e.wakeForemanTx(tx, project, now)
}

// planReviewRecoveredTx requeues the review round of a plan recovery
// restored as reviewing (§6.4): the restored store holds no job for it,
// so without one the plan would wait forever. A live round is left as it
// is; a verdict the snapshot holds is older than the file and is not
// waited on — the round is asked again. A project whose review is now
// off proceeds at once, and a round no reviewer can take proceeds as
// queuePlanReviewRoundTx decides.
func (e *Engine) planReviewRecoveredTx(tx *sql.Tx, project, plan int64, now time.Time) error {
	live, err := liveJobTx(tx, planReviewKey(plan))
	if err != nil {
		return err
	}
	if live != nil {
		return nil
	}
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	round = max(round, 1)
	batch, err := planReviewBatchTx(tx, plan)
	if err != nil {
		return err
	}
	settings, err := projectApprovalTx(tx, project)
	if err != nil {
		return err
	}
	if !e.planReview(settings).On {
		if _, err := tx.Exec(`UPDATE plans SET review_round = ?, updated_at = ? WHERE id = ?`, round, fmtTime(now), plan); err != nil {
			return fmt.Errorf("record the review round of plan %d: %w", plan, err)
		}
		return e.planReviewConcludedTx(tx, project, plan, 0, planReviewSkipped, "",
			"the project's plan review is off; the recovered plan proceeds", now, true)
	}
	return e.queuePlanReviewRoundTx(tx, project, plan, round, batch, now)
}

// planReviewOfJobTx reads the plan a plan_review job's key names; 0 when
// the key names none.
func planReviewOfJobTx(job *jobRow) int64 {
	id, err := strconv.ParseInt(strings.TrimPrefix(job.Key, "plan_review:"), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// planReviewConcludedTx records a verdict with its findings and applies
// it (§6.2): the plan leaves reviewing through the approval rules'
// evaluation, or — for a changes verdict with a round left — parks at
// needs_foreman with the findings delivered to the foreman and a wake,
// the foreman's to answer with an amendment (the next round) or
// plan_accept. Waiting amendment work — tasks an amendment added or
// respecified under the round — defers both while a round is left: the
// verdict is recorded and the next round is queued over the waiting
// tasks, so no work starts at this verdict unreviewed.
// reviewJob names the plan_review job whose verdict this
// is, 0 when no job ran; the plan_reviewed event carries it, so the
// history's --job view holds the verdict beside the findings. It also
// carries, as version, the plan version that job read — unless waiting
// amendment work is folded into the batch the verdict applies over, work
// nobody reviewed; a conclusion with no job carries none either. The
// event lands in the foreman's inbox whenever the foreman has a
// judgment to read: the findings it must answer, or a plan that now
// waits for the user's yes.
func (e *Engine) planReviewConcludedTx(tx *sql.Tx, project, plan, reviewJob int64, verdict, findings, note string, now time.Time, force bool) error {
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	findings = boundPlanReviewFindings(findings)
	if verdict == verdictChanges && note == "" && round >= maxPlanReviewRounds && !force {
		note = "the review rounds are spent; the plan proceeds"
	}
	if verdict == verdictChanges && !force && round < maxPlanReviewRounds && note == "" {
		note = "the plan parks at needs_foreman for your answer: amend it to answer the findings (the next round reviews the change), or accept it as reviewed with plan_accept and a reason"
	}
	if _, err := tx.Exec(`UPDATE plans SET review_verdict = ?, review_findings = ?, updated_at = ? WHERE id = ?`,
		verdict, findings, fmtTime(now), plan); err != nil {
		return fmt.Errorf("record the review verdict of plan %d: %w", plan, err)
	}
	payload := eventPayload{Plan: plan, Status: verdict, Findings: findings, Reason: note, Run: round, Job: reviewJob}
	if reviewJob > 0 {
		version, err := planReviewJobVersionTx(tx, reviewJob)
		if err != nil {
			return err
		}
		payload.Version = version
	}
	settings, err := projectApprovalTx(tx, project)
	if err != nil {
		return err
	}
	// Waiting amendment work (§6.2): tasks an amendment added or
	// respecified under the round this verdict ends. A verdict with a
	// round left concludes nothing — approve included — but queues the
	// next round over them, the verdict and its findings carried to it,
	// so no task starts unreviewed and nothing waits on the foreman.
	// A forced conclusion or a spent round cap folds them into the
	// batch the verdict applies over instead.
	waiting, err := planAmendBatchTx(tx, plan)
	if err != nil {
		return err
	}
	if len(waiting) > 0 && !force && round < maxPlanReviewRounds {
		payload.Reason = boundNote("an amendment added or respecified tasks under this round; the next round reviews them, this verdict and its findings carried over")
		if _, err := appendEventTx(tx, evPlanReviewed, project, 0, reviewJob, payload, now); err != nil {
			return err
		}
		reviewed, err := planReviewBatchTx(tx, plan)
		if err != nil {
			return err
		}
		return e.queuePlanReviewRoundTx(tx, project, plan, round+1, reviewed, now)
	}
	// Past here the verdict applies over the waiting tasks too, which its
	// reviewer never read: it is no review of any version.
	if len(waiting) > 0 {
		payload.Version = 0
	}
	// A changes verdict with a round left is the foreman's to answer:
	// the plan parks at needs_foreman — the needs-you queue shows it
	// with its findings — and its amendment (the next round) or
	// plan_accept moves it on. Everything else concludes.
	if verdict == verdictChanges && !force && round < maxPlanReviewRounds {
		if _, err := tx.Exec(`UPDATE plans SET state = ?, updated_at = ? WHERE id = ?`,
			planNeedsForeman, fmtTime(now), plan); err != nil {
			return fmt.Errorf("park plan %d at %s: %w", plan, planNeedsForeman, err)
		}
		if err := inboxEventTx(tx, evPlanReviewed, project, 0, reviewJob, payload, now); err != nil {
			return err
		}
		return e.wakeForemanTx(tx, project, now)
	}
	batch, err := planReviewBatchTx(tx, plan)
	if err != nil {
		return err
	}
	batch = foldWaitingBatch(batch, waiting)
	state, err := e.planReviewAppliedTx(tx, project, plan, batch, settings, now)
	if err != nil {
		return err
	}
	if state != "active" || force || verdict != verdictApprove {
		// The foreman reads every verdict but a clean approve that
		// starts the plan: a changes it must answer or that proceeded
		// over spent rounds, a skipped or unusable review, and a plan
		// the rules now hold for the user's yes.
		if err := inboxEventTx(tx, evPlanReviewed, project, 0, reviewJob, payload, now); err != nil {
			return err
		}
		return e.wakeForemanTx(tx, project, now)
	}
	_, err = appendEventTx(tx, evPlanReviewed, project, 0, reviewJob, payload, now)
	return err
}

// planReviewAppliedTx moves a plan out of reviewing the way a no-review
// creation moves (§6.3): the approval rules over the whole
// plan when the round covered it — a creation's review — with an
// awaiting plan holding its tasks and its reasons event, an active one
// queueing its first wave; and over the batch alone when the round
// covered an amendment's added and respecified tasks, each released or
// held by the existing per-task rules while the plan's earlier work goes
// on. The tasks the amendment added are also held while the plan's task
// count is over approval_max_tasks, and while the kept shape has grown
// past the approved-shape baseline's allowance (plangrowth.go). Returns
// the state the plan reached.
func (e *Engine) planReviewAppliedTx(tx *sql.Tx, project, plan int64, batch []int64, settings approvalSettings, now time.Time) (string, error) {
	nowStr := fmtTime(now)
	if _, err := tx.Exec(`UPDATE plans SET state = ?, review_batch = '', amend_batch = '', updated_at = ? WHERE id = ?`, "active", nowStr, plan); err != nil {
		return "", fmt.Errorf("activate plan %d: %w", plan, err)
	}
	if len(batch) == 0 {
		if err := clearAmendAddedTx(tx, plan); err != nil {
			return "", err
		}
		// The whole plan, as createPlanTx judges it: every task
		// against the rules, the whole-plan triggers included.
		nodes, err := loadAmendNodesTx(tx, plan)
		if err != nil {
			return "", err
		}
		var tasks []PlanTask
		var retroTask int64
		for _, n := range nodes {
			if n.state != taskCancelled {
				tasks = append(tasks, PlanTask{Spec: n.spec, Check: n.check, Class: n.class, ExtraRepos: n.extra, ToolGrants: n.grants, Retro: n.retro})
				if n.retro {
					retroTask = n.id
				}
			}
		}
		verdict := settings.evaluate(tasks)
		if verdict.Retro {
			if verdict.RetroOffered, err = retroOfferedCountTx(tx, retroTask); err != nil {
				return "", err
			}
		}
		if verdict.Needed {
			reasons := verdict.reasons(settings.Classes, settings.DefaultCheck)
			if _, err := tx.Exec(`UPDATE plans SET state = ?, updated_at = ? WHERE id = ?`,
				planAwaitingApproval, nowStr, plan); err != nil {
				return "", fmt.Errorf("hold plan %d for approval: %w", plan, err)
			}
			if _, err := appendEventTx(tx, evPlanAwaitingApproval, project, 0, 0, eventPayload{
				Plan:    plan,
				Count:   int64(len(tasks)),
				Classes: verdict.Classes,
				Paths:   verdict.Paths,
				Reason:  strings.Join(reasons, "; "),
			}, now); err != nil {
				return "", err
			}
			return planAwaitingApproval, nil
		}
	} else {
		// An amendment's batch: each of its tasks still pending is
		// released, or held alone by the per-task rules (§6.3), as an
		// amendment's own verdict would hold it.
		count, err := planTaskCountTx(tx, plan)
		if err != nil {
			return "", err
		}
		overMax := settings.maxTasksHold(count)
		// The amendment-growth rule follows the count (§6.3): the plan's
		// baseline against its kept shape as the rows stand, the batch's
		// additions written, over the tasks the batch marks as added.
		base, err := readApprovedShapeTx(tx, plan)
		if err != nil {
			return "", err
		}
		additions, err := amendAddedCountTx(tx, plan)
		if err != nil {
			return "", err
		}
		growth, growthOK, err := growthHoldOverTx(base, additions, settings.AmendmentGrowthMaxPct, func() (PlanShape, error) {
			return e.planShapeTx(tx, plan, planShapeKept)
		})
		if err != nil {
			return "", err
		}
		for _, id := range batch {
			var state, spec, check, class string
			var extraRec, grants string
			var added bool
			err := tx.QueryRow(`SELECT state, spec, COALESCE(check_cmd, ''), class, COALESCE(extra_repos, ''), tool_grants, amend_added
				FROM tasks WHERE id = ?`, id).Scan(&state, &spec, &check, &class, &extraRec, &grants, &added)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return "", fmt.Errorf("read task %d: %w", id, err)
			}
			if state != taskPending {
				continue
			}
			var extra []ExtraRepo
			if specRec := parseExtraReposRecord(extraRec); specRec != nil && specRec.Source == ExtraSourceTask {
				extra = specRec.Repos
			}
			holds := settings.taskHolds(PlanTask{Spec: spec, Check: check, Class: class, ExtraRepos: extra, ToolGrants: parseTaskToolGrants(grants)})
			// The count and the growth hold an added task alone, never
			// one the batch only respecified.
			if added && overMax != "" {
				holds = append(holds, planHold{holdMaxTasks, overMax})
			}
			if added && growthOK {
				holds = append(holds, planHold{holdAmendGrowth, growth})
			}
			if len(holds) == 0 {
				continue
			}
			held := eventPayload{Status: taskNeedsForeman, Reason: holdReason(holds), HoldKinds: holdKinds(holds)}
			if err := e.parkTaskTx(tx, id, keepLandCause, evTaskPlanHeld, held, now); err != nil {
				return "", fmt.Errorf("hold task %d at the plan gate: %w", id, err)
			}
			if _, err := appendEventTx(tx, evTaskPlanHeld, project, id, 0, held, now); err != nil {
				return "", err
			}
		}
		if err := clearAmendAddedTx(tx, plan); err != nil {
			return "", err
		}
	}
	if _, _, err := e.readyPlanTasksTx(tx, project, plan, now); err != nil {
		return "", err
	}
	closed, err := e.finishPlanIfClosedTx(tx, project, plan, 0, 0, now)
	if err != nil {
		return "", err
	}
	if closed {
		return planDone, nil
	}
	// A plan this verdict first activates gets its approved-shape baseline
	// (§6.3); one that has a baseline keeps it.
	if err := e.initApprovedShapeTx(tx, plan); err != nil {
		return "", err
	}
	return "active", nil
}

// amendAddedCountTx counts the tasks the plan's standing round marks as an
// amendment's additions (tasks.amend_added): the added count the
// amendment-growth rule is evaluated over at the verdict's release.
func amendAddedCountTx(tx *sql.Tx, plan int64) (int, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE plan_id = ? AND amend_added = 1`, plan).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the added tasks of plan %d: %w", plan, err)
	}
	return n, nil
}

// clearAmendAddedTx drops the plan's tasks.amend_added marks once a
// verdict has judged the additions: a later round that respecifies one
// does not add it again.
func clearAmendAddedTx(tx *sql.Tx, plan int64) error {
	if _, err := tx.Exec(`UPDATE tasks SET amend_added = 0 WHERE plan_id = ? AND amend_added = 1`, plan); err != nil {
		return fmt.Errorf("clear the added marks of plan %d: %w", plan, err)
	}
	return nil
}

// AcceptPlan is the foreman's plan_accept (§6.2, §12.2): a plan its
// review parked at needs_foreman is accepted as reviewed, with the
// reason recorded — and the plan proceeds exactly as a spent round's
// verdict does (planReviewAppliedTx): active with its first wave
// queued, or awaiting the user's yes when the approval rules hold it,
// the foreman told which. The reason is required, bounded like other
// notes; a plan not parked is refused whole. project scopes the plan to
// one project; 0 names any.
func (e *Engine) AcceptPlan(ctx context.Context, project, plan int64, reason string) (PlanDecision, error) {
	if strings.TrimSpace(reason) == "" {
		return PlanDecision{}, fmt.Errorf("reason is required: say why the plan is accepted as reviewed")
	}
	var res PlanDecision
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		r, err := e.acceptPlanTx(tx, project, plan, reason, now)
		if err != nil {
			return err
		}
		res = r
		return nil
	})
	if err != nil {
		return PlanDecision{}, fmt.Errorf("accept plan %d: %w", plan, err)
	}
	return res, nil
}

// acceptPlanTx is AcceptPlan's own transaction: it clears the parked
// state through the same evaluation a spent round's verdict runs,
// records the plan_reviewed event with the reason, and returns what the
// acceptance started.
func (e *Engine) acceptPlanTx(tx *sql.Tx, project, plan int64, reason string, now time.Time) (PlanDecision, error) {
	var proj int64
	var state string
	err := tx.QueryRow("SELECT project_id, state FROM plans WHERE id = ?", plan).Scan(&proj, &state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project != 0 && proj != project) {
		return PlanDecision{}, fmt.Errorf("%w: %d", ErrNoPlan, plan)
	}
	if err != nil {
		return PlanDecision{}, fmt.Errorf("read plan %d: %w", plan, err)
	}
	if err := activeProjectTx(tx, proj); err != nil {
		return PlanDecision{}, err
	}
	if state != planNeedsForeman {
		return PlanDecision{}, fmt.Errorf("%w: plan %d is %s; only a plan its review parked is accepted", ErrPlanNotParked, plan, state)
	}
	settings, err := projectApprovalTx(tx, proj)
	if err != nil {
		return PlanDecision{}, err
	}
	batch, err := planReviewBatchTx(tx, plan)
	if err != nil {
		return PlanDecision{}, err
	}
	var round int64
	if err := tx.QueryRow("SELECT review_round FROM plans WHERE id = ?", plan).Scan(&round); err != nil {
		return PlanDecision{}, fmt.Errorf("read the review round of plan %d: %w", plan, err)
	}
	reached, err := e.planReviewAppliedTx(tx, proj, plan, batch, settings, now)
	if err != nil {
		return PlanDecision{}, err
	}
	res := PlanDecision{PlanID: plan, State: reached}
	if reached == "active" {
		if res.Tasks, err = startedWorkTx(tx, plan, now); err != nil {
			return PlanDecision{}, err
		}
	}
	payload := eventPayload{Plan: plan, Status: planReviewAccepted,
		Reason: boundNote("accepted as reviewed: " + reason), Run: round}
	if reached == "active" {
		// The foreman itself accepted: no wake of its own, the event is
		// the log's record, as a clean approve's is.
		_, err = appendEventTx(tx, evPlanReviewed, proj, 0, 0, payload, now)
		return res, err
	}
	// A plan the rules now hold waits for the user's yes: the foreman
	// reads the acceptance's outcome and relays it.
	if err := inboxEventTx(tx, evPlanReviewed, proj, 0, 0, payload, now); err != nil {
		return PlanDecision{}, err
	}
	return res, e.wakeForemanTx(tx, proj, now)
}

// planReviewUnrunnableTx concludes the review of the plan a failed
// plan_review job names (§6.2): a job the queue TTL failed — no
// runner ever took it — means the reviewer cannot be run, and the plan
// proceeds through the same evaluation as approve with the reason
// recorded. A plan no longer reviewing is left alone.
func (e *Engine) planReviewUnrunnableTx(tx *sql.Tx, project int64, plan int64, reason string, now time.Time) error {
	var state string
	if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", plan).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read plan %d: %w", plan, err)
	}
	if state != planReviewing {
		return nil
	}
	return e.planReviewConcludedTx(tx, project, plan, 0, planReviewSkipped, "", reason, now, true)
}

// cancelPlanReviewTx stops the plan's live plan_review job, as a
// cancelled plan cancels its tasks' jobs (§6.2).
func (e *Engine) cancelPlanReviewTx(tx *sql.Tx, plan int64, now time.Time) error {
	job, err := liveJobTx(tx, planReviewKey(plan))
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}
	_, err = e.cancelTx(tx, job, "plan cancelled", now)
	return err
}
