package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// PlanTask is one task of a plan as its creator names it (§6.1): the
// title, the spec verbatim (§1.4), the check the runner runs after a
// done (§5.5), and the class. Name is the short handle the plan's author
// gives it so others can depend on it, and Deps the names of the tasks of
// the same plan it waits for (§6.1). Caps and per-task repos arrive with
// the plan tools of phase 3.
type PlanTask struct {
	Title  string
	Name   string // '' = unnamed: nothing can depend on it
	Spec   string
	Check  string
	Class  string // '' = implement
	Tier   string // '' = standard
	Effort string // '' = the agent's own level
	// ReviewTier and ReviewEffort are the task's own tier and effort for
	// its reviews (§7, §8); '' = the engine default (review.tier,
	// review.effort).
	ReviewTier   string
	ReviewEffort string
	// Caps overrides the engine's round caps for this task, key by key
	// (fix_rounds, review_rounds, restart; 0 to 10); nil keeps them all.
	Caps map[string]int
	Deps []string
	// Base names the one of Deps whose result branch this task's work
	// starts from; '' = the only dep when there is exactly one, the
	// continued dep when Continue names one, else the project's default
	// branch.
	Base string
	// Continue names the one of Deps whose author's session this task's
	// first work job resumes (§6.1): the worker that wrote the dep's
	// approved result starts the new task warm, in its own session.
	// '' = start fresh like any other task.
	Continue string
	// ExtraRepos are the read-only repositories the task is given (§5.8).
	// nil = inherit the project default; non-nil, even empty, replaces it.
	ExtraRepos []ExtraRepo
	// Skills names, in order, the project's imported skills the task's
	// prompts carry (§5.10): resolved and copied onto the task once, at
	// creation; nil or empty = none.
	Skills []string
	// WaitLanded marks a dependent whose release waits for landing, not
	// mere completion (§6.1): false (the default) releases the task as
	// soon as its dependencies are done; true holds it pending until
	// every implement dependency has actually landed on the target.
	WaitLanded bool
	// ToolGrants are the Claude Code permission patterns the task grants
	// its worker (§6.1), each one of ToolGrantAllowlist; nil or empty =
	// none.
	ToolGrants []string
	// Closes and Refs are the issue numbers the task's work finishes and
	// does part of (§6.1): positive integers, none in both lists, at most
	// 10 in the two together; nil or empty = none.
	Closes []int64
	Refs   []int64
	// CommitLines are the whole lines the task's landed commit message
	// must carry (§6.1): at most 5, each one non-empty line of at most
	// 200 bytes; nil or empty = none.
	CommitLines []string
	// Retro marks the task a retro (§14.1): CreatePlan takes it only as
	// the one task of a plan answering the project's open retro offer,
	// binds it to that offer and moves the retro cursor; AmendPlan never
	// adds one.
	Retro bool
}

// CreatedTask is one task CreatePlan made: its id, its name, and the
// work job queued for it — zero for a task that waits on dependencies.
type CreatedTask struct {
	TaskID int64
	Name   string
	JobID  int64
	// answer and run are the queued job's own submit answer and run
	// number, kept for the caller that reports the first of them.
	answer Answer
	run    int
}

// CreatePlanResult is what CreatePlan did: the plan, its tasks, the
// first ready task's work job's own submit answer — created or, should
// a live job already hold the key, pending — and the plan's kept shape.
// TaskID, JobID and Run are that first ready task's: for the one-task
// plan, the task.
type CreatePlanResult struct {
	Answer Answer
	PlanID int64
	TaskID int64
	JobID  int64
	Run    int
	Tasks  []CreatedTask
	// State is the plan's: "active", or planAwaitingApproval when the
	// approval limit holds it (§6.3), with Reasons — one phrase each —
	// saying why. A held plan queued no job: TaskID, JobID and Run are
	// zero.
	State   string
	Reasons []string
	// Shape is the plan's kept shape (§6.2 "Plan shape"), the twelve
	// fields as its tasks and edges stand once the creation has
	// written them: the whole proposed plan, whatever state it takes.
	// The summary the plan_create result carries (§6.3 "Summaries and
	// invariants"); no gate or hold reads it.
	Shape PlanShape `json:"shape"`
}

// CreatePlan is the foreman's plan_create (§6.2, §12.2): one plan
// holding its tasks (§6.1), active from the start unless the project's
// approval limit (§6.3) holds it for the user's yes — then no job is
// queued and the plan_awaiting_approval event says why. A task with no dependencies is ready
// and its first work job is queued on the task's key, its prompt
// composed here from the versioned template plus the spec verbatim
// (§1.4, §5.3); a task with dependencies waits, pending, until the last
// of them is done. The graph is validated whole before anything is
// written: a dependency naming no task of the plan, a self-dependency
// or a cycle refuses the plan. Plan, tasks, edges, jobs, the
// plan_created event, each task's task_spec_recorded event and the
// task_spec messages land in one transaction, so a caller never sees a plan half made.
func (e *Engine) CreatePlan(ctx context.Context, project int64, title string, tasks []PlanTask) (CreatePlanResult, error) {
	return e.CreatePlanWith(ctx, project, title, tasks, CreatePlanOptions{})
}

// CreatePlanOptions are plan_create's optional settings.
type CreatePlanOptions struct{}

// CreatePlanWith is CreatePlan with its options.
//
// With the project's require_issue on (§6.1), the creation runs twice:
// once rolled back, which makes every check above and collects each
// implement task's issue numbers, then, after the tracker confirms each
// number is an open issue, for real (issueCheckedUpdate).
func (e *Engine) CreatePlanWith(ctx context.Context, project int64, title string, tasks []PlanTask, opts CreatePlanOptions) (CreatePlanResult, error) {
	var res CreatePlanResult
	err := e.issueCheckedUpdate(ctx, issueCall{project: project, caller: issueCallerPlanCreate,
		write: func(tx *sql.Tx, collect bool) ([]issueCheckTask, error) {
			now := e.cfg.Now()
			if _, err := e.sweepTx(tx, now); err != nil {
				return nil, err
			}
			// Each pass writes from the caller's tasks as given:
			// createPlanTx narrows a task's grants in place.
			r, err := e.createPlanTx(tx, project, title, slices.Clone(tasks), opts, now)
			if err != nil {
				return nil, fmt.Errorf("create plan %q: %w", title, err)
			}
			res = r
			if !collect {
				return nil, nil
			}
			return issueTasksTx(tx, project, r.Tasks)
		}})
	if err != nil {
		return CreatePlanResult{}, err
	}
	return res, nil
}

// validatePlanGraph checks a plan's names and dependencies (§6.1) and
// returns each task's dependencies as indexes into tasks, duplicates
// folded, each task's base as an index into tasks (-1 = none named), and
// each task's continued dep the same way. Names are unique where set;
// every dep names a task of the plan and not its own; a base or a
// continued dep is one of the task's own deps; the continued dep is the
// task's base (§6.1): a base naming another dep is refused, and a base
// none names defaults to the continued dep; the graph has no cycle, the
// refusal naming the cycle's tasks. crossDep, when not nil, checks a dep
// that names no task of the plan (§6.1): one it accepts — the id of a
// landed task of another plan — is already satisfied, so no edge is
// written for it and nothing waits on it.
func validatePlanGraph(tasks []PlanTask, crossDep func(ref string) (bool, string, error)) ([][]int, []int, []int, error) {
	byName := map[string]int{}
	for i, t := range tasks {
		if t.Name == "" {
			continue
		}
		if j, dup := byName[t.Name]; dup {
			return nil, nil, nil, fmt.Errorf("task name %q is used by tasks %d and %d: names are unique in a plan", t.Name, j+1, i+1)
		}
		byName[t.Name] = i
	}
	label := func(i int) string {
		if tasks[i].Name != "" {
			return tasks[i].Name
		}
		return fmt.Sprintf("task %d", i+1)
	}
	deps := make([][]int, len(tasks))
	bases := make([]int, len(tasks))
	continues := make([]int, len(tasks))
	for i, t := range tasks {
		bases[i] = -1
		continues[i] = -1
		seen := map[int]bool{}
		for _, d := range t.Deps {
			j, ok := byName[d]
			if !ok {
				// A dep naming no task of the plan may name a landed
				// task of another plan (§6.1): already satisfied, so
				// no edge waits on it.
				if crossDep != nil {
					sat, why, err := crossDep(d)
					if err != nil {
						return nil, nil, nil, err
					}
					if sat {
						continue
					}
					if why != "" {
						return nil, nil, nil, fmt.Errorf("%s depends on %q: %s", label(i), d, why)
					}
				}
				return nil, nil, nil, fmt.Errorf("%s depends on %q, which names no task of this plan", label(i), d)
			}
			if j == i {
				return nil, nil, nil, fmt.Errorf("%s depends on itself", label(i))
			}
			if !seen[j] {
				seen[j] = true
				deps[i] = append(deps[i], j)
			}
		}
		if t.Base != "" {
			j, ok := byName[t.Base]
			if !ok || !seen[j] {
				if err := CheckBaseFetchable(t.Base); err != nil {
					return nil, nil, nil, fmt.Errorf("%s has %w", label(i), err)
				}
				return nil, nil, nil, fmt.Errorf("%s has base %q, which is not one of its deps: a base is the name of a task it depends on", label(i), t.Base)
			}
			bases[i] = j
		}
		if t.Continue != "" {
			j, ok := byName[t.Continue]
			if !ok || !seen[j] {
				return nil, nil, nil, fmt.Errorf("%s continues %q, which is not one of its deps: a continued dep is the name of a task it depends on", label(i), t.Continue)
			}
			continues[i] = j
			// The continued dep is the base (§6.1): the work starts
			// from the branch of the dep whose session it resumes.
			switch {
			case t.Base == "":
				bases[i] = j
			case bases[i] != j:
				return nil, nil, nil, fmt.Errorf("%s has base %q but continues %q: a continuing task's base is its continued dep", label(i), t.Base, t.Continue)
			}
		}
	}
	if c := findCycle(deps); c != nil {
		names := make([]string, len(c))
		for k, idx := range c {
			names[k] = label(idx)
		}
		return nil, nil, nil, fmt.Errorf("dependency cycle: %s", strings.Join(names, " -> "))
	}
	return deps, bases, continues, nil
}

// findCycle searches a dependency graph (each node's dependencies as
// indexes) for a cycle and returns its nodes, the first repeated at the
// end; nil when the graph is acyclic.
func findCycle(deps [][]int) []int {
	// Depth-first search: state 1 = on the current path, 2 = finished
	// with no cycle through it.
	state := make([]int, len(deps))
	var path []int
	var visit func(i int) []int
	visit = func(i int) []int {
		state[i] = 1
		path = append(path, i)
		for _, j := range deps[i] {
			switch state[j] {
			case 1:
				for k, p := range path {
					if p == j {
						return append(append([]int{}, path[k:]...), j)
					}
				}
			case 0:
				if c := visit(j); c != nil {
					return c
				}
			}
		}
		path = path[:len(path)-1]
		state[i] = 2
		return nil
	}
	for i := range deps {
		if state[i] != 0 {
			continue
		}
		if c := visit(i); c != nil {
			return c
		}
	}
	return nil
}

func (e *Engine) createPlanTx(tx *sql.Tx, project int64, title string, tasks []PlanTask, _ CreatePlanOptions, now time.Time) (CreatePlanResult, error) {
	if err := activeProjectTx(tx, project); err != nil {
		return CreatePlanResult{}, err
	}
	if title == "" {
		return CreatePlanResult{}, fmt.Errorf("plan title is required")
	}
	if len(tasks) == 0 {
		return CreatePlanResult{}, fmt.Errorf("a plan takes at least one task")
	}
	for i, t := range tasks {
		if err := validateTaskTierEffort(t); err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
		if err := validateTaskCaps(t.Caps); err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
		grants, err := validateToolGrants(t.ToolGrants)
		if err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
		tasks[i].ToolGrants = grants // stored, held and leased in the narrow form
		if err := validateIssueLines(t.Closes, t.Refs); err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
		if err := validateCommitLines(t.CommitLines); err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
		if t.Spec == "" {
			return CreatePlanResult{}, fmt.Errorf("task %d: spec is required: the worker's task, verbatim (§1.4)", i+1)
		}
		if err := ValidateClass(t.Class); err != nil {
			return CreatePlanResult{}, fmt.Errorf("task %d %q: %w", i+1, t.Name, err)
		}
	}
	// A retro task (§14.1) is checked before anything else resolves:
	// the plan's one task, answering the open offer.
	if err := refuseRetroPlanTx(tx, project, tasks); err != nil {
		return CreatePlanResult{}, err
	}
	// What each task's prompts carry (§5.9 'Versioning', §5.10 'Resolved
	// once') resolves here, before anything is written: the effective
	// role texts and the named skills, copied onto each task below. A
	// refusal — an unknown or repeated skill, a prompt over its bound —
	// refuses the plan whole, the task named.
	snaps := make([]TaskInstructions, len(tasks))
	for i, t := range tasks {
		label := t.Name
		if label == "" {
			label = fmt.Sprintf("task %d", i+1)
		}
		ti, terr := resolveTaskInstructionsTx(tx, project, label, t.Skills)
		if terr != nil {
			return CreatePlanResult{}, terr
		}
		snaps[i] = ti
	}
	deps, bases, continues, err := validatePlanGraph(tasks, func(ref string) (bool, string, error) {
		return crossPlanDepTx(tx, project, ref)
	})
	if err != nil {
		return CreatePlanResult{}, err
	}
	// The worktree's fallback base is the project's default branch; the
	// land target below is the branch the plan's tasks build on when one
	// is set (§6.1, §6.3).
	var defaultBranch string
	err = tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", project).Scan(&defaultBranch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return CreatePlanResult{}, fmt.Errorf("no such project %d", project)
	case err != nil:
		return CreatePlanResult{}, fmt.Errorf("read project %d: %w", project, err)
	}
	nowStr := fmtTime(now)

	// The plan review (§6.2) comes first: a plan the project has it
	// on — everything but one task of the review class — is created in
	// reviewing, its tasks pending, no work queued and one plan_review
	// job, and the approval rules (§6.3) wait for the verdict. The
	// approval limit otherwise, after validation and before any work is
	// queued.
	settings, err := projectApprovalTx(tx, project)
	if err != nil {
		return CreatePlanResult{}, err
	}
	// The worktree starts from the project's land target — land_target
	// when set (§6.3), else the default branch — the branch approved
	// work lands on (§7.1): the runner materializes that branch (§5.1)
	// and the land job's diff is taken against the same base. A task
	// stacked on a dependency moves to that dependency's branch when
	// its work is queued (resolveBaseTx below).
	baseRef := defaultBranch
	if t := settings.LandTarget; t != "" {
		baseRef = t
	}
	reviewWanted := planReviewWanted(e.planReview(settings), tasks)
	tasks = settings.withDefaultCheck(tasks)
	// The extra repositories (§5.8) resolve once, here: each task's own
	// list canonicalized, the effective list (its own or the project
	// default) recorded with the task.
	extraDef, err := projectExtraReposTx(tx, project)
	if err != nil {
		return CreatePlanResult{}, err
	}
	tasks, extraRecs, err := resolveTaskExtras(extraDef, tasks, func(i int) string { return fmt.Sprintf("task %d", i+1) })
	if err != nil {
		return CreatePlanResult{}, err
	}
	verdict := settings.evaluate(tasks)
	if verdict.Retro {
		// The offer is still open here: the bind comes with the task.
		_, offered, err := openRetroOfferTx(tx, project)
		if err != nil {
			return CreatePlanResult{}, err
		}
		verdict.RetroOffered = len(offered)
	}
	planState := "active"
	switch {
	case reviewWanted:
		planState = planReviewing
	case verdict.Needed:
		planState = planAwaitingApproval
	}

	plan, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, project, title, planState, nowStr, nowStr)
	if err != nil {
		return CreatePlanResult{}, fmt.Errorf("create the plan: %w", err)
	}
	planID, err := plan.LastInsertId()
	if err != nil {
		return CreatePlanResult{}, fmt.Errorf("create the plan: last insert id: %w", err)
	}
	if _, err := appendEventTx(tx, evPlanCreated, project, 0, 0,
		eventPayload{Answer: string(AnsCreated)}, now); err != nil {
		return CreatePlanResult{}, err
	}

	res := CreatePlanResult{PlanID: planID, State: planState, Tasks: make([]CreatedTask, len(tasks))}
	if !reviewWanted && verdict.Needed {
		res.Reasons = verdict.reasons(settings.Classes, settings.DefaultCheck)
		if _, err := appendEventTx(tx, evPlanAwaitingApproval, project, 0, 0, eventPayload{
			Plan:    planID,
			Count:   int64(len(tasks)),
			Classes: verdict.Classes,
			Paths:   verdict.Paths,
			Reason:  strings.Join(res.Reasons, "; "),
		}, now); err != nil {
			return CreatePlanResult{}, err
		}
	}

	// The tasks (§6.1): pending on the project's repo and base ref; the
	// first wave — the tasks waiting for nothing — turns ready with its
	// work jobs queued below, unless the plan awaits approval or reviews,
	// when every task stays pending for the user's yes or the verdict.
	// readyPlanTasksTx is the same code the approval and the plan
	// review's verdict ready a held plan's wave with.
	setupRec, err := taskProjectSetupTx(tx, project)
	if err != nil {
		return CreatePlanResult{}, err
	}
	for i, t := range tasks {
		class := classOrDefault(t.Class)
		taskTitle := t.Title
		if taskTitle == "" {
			taskTitle = taskTitleOf(t.Spec)
		}
		state := taskPending
		r, err := tx.Exec(`INSERT INTO tasks (plan_id, name, title, spec, check_cmd, class, state, base_ref, caps, setup, extra_repos, tier, effective_tier, effort, effective_effort, review_tier, review_effort, wait_landed, tool_grants, closes, refs, commit_lines, retro, created_at, updated_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			planID, t.Name, taskTitle, t.Spec, t.Check, class, state, baseRef, taskCapsJSON(t.Caps), setupRec, extraRecs[i], taskTier(t.Tier), taskTier(t.Tier), t.Effort, t.Effort, t.ReviewTier, t.ReviewEffort, t.WaitLanded, taskToolGrantsJSON(t.ToolGrants), issueLinesJSON(t.Closes), issueLinesJSON(t.Refs), commitLinesJSON(t.CommitLines), t.Retro, nowStr, nowStr)
		if err != nil {
			return CreatePlanResult{}, fmt.Errorf("create the task: %w", err)
		}
		taskID, err := r.LastInsertId()
		if err != nil {
			return CreatePlanResult{}, fmt.Errorf("create the task: last insert id: %w", err)
		}
		if err := recordTaskSpecTx(tx, project, taskID, t.Spec, now); err != nil {
			return CreatePlanResult{}, err
		}
		if err := recordTaskInstructionsTx(tx, taskID, snaps[i], now); err != nil {
			return CreatePlanResult{}, err
		}
		if t.Retro {
			// The bind moves the cursor now, whatever becomes of the
			// retro (§14.1).
			if err := bindRetroOfferTx(tx, project, taskID, now); err != nil {
				return CreatePlanResult{}, err
			}
		}
		res.Tasks[i] = CreatedTask{TaskID: taskID, Name: t.Name}
	}
	for i, ds := range deps {
		for _, j := range ds {
			if _, err := tx.Exec(`INSERT INTO task_deps (plan_id, task_id, depends_on_task_id, is_base, is_continue) VALUES (?, ?, ?, ?, ?)`,
				planID, res.Tasks[i].TaskID, res.Tasks[j].TaskID, bases[i] == j, continues[i] == j); err != nil {
				return CreatePlanResult{}, fmt.Errorf("record the dependencies: %w", err)
			}
		}
	}
	// The result carries the plan's kept shape as its rows now stand (§6.2
	// "Plan shape"), for every state the plan takes below: the summary the
	// plan_create result answers with, read by the one computation and
	// read by nothing else.
	if res.Shape, err = e.planShapeTx(tx, planID, planShapeKept); err != nil {
		return CreatePlanResult{}, err
	}

	if reviewWanted {
		// One plan_review job, no work (§6.2): the verdict runs the
		// approval rules and readies the first wave, or carries the
		// findings back to the foreman.
		if err := e.planReviewBeginTx(tx, project, planID, nil, now); err != nil {
			return CreatePlanResult{}, err
		}
		return reviewedCreationTx(tx, res, verdict.reasons(settings.Classes, settings.DefaultCheck))
	}
	if verdict.Needed {
		return res, nil
	}

	// The first work job of every ready task (§1.4), the same code the
	// approval and the plan review's verdict ready a held plan's wave
	// with. The first of them answers for the plan.
	first, _, err := e.readyPlanTasksTx(tx, project, planID, now)
	if err != nil {
		return CreatePlanResult{}, err
	}
	byID := make(map[int64]int, len(first))
	for i := range first {
		byID[first[i].TaskID] = i
	}
	for i := range res.Tasks {
		if j, ok := byID[res.Tasks[i].TaskID]; ok {
			res.Tasks[i].JobID = first[j].JobID
		}
	}
	if len(first) > 0 {
		res.Answer, res.TaskID, res.JobID, res.Run = first[0].answer, first[0].TaskID, first[0].JobID, first[0].run
	}
	// The plan is active from its creation: what it was created with is
	// its approved shape (§6.3).
	if err := e.initApprovedShapeTx(tx, planID); err != nil {
		return CreatePlanResult{}, err
	}
	return res, nil
}

// reviewedCreationTx is a reviewed creation's result as the plan stands
// after its review began (§6.2): still reviewing, or — a reviewer that
// cannot be had concludes the review at once — active with its first
// wave queued, or awaiting the user's yes with the rules' reasons.
func reviewedCreationTx(tx *sql.Tx, res CreatePlanResult, reasons []string) (CreatePlanResult, error) {
	if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", res.PlanID).Scan(&res.State); err != nil {
		return CreatePlanResult{}, fmt.Errorf("read plan %d: %w", res.PlanID, err)
	}
	switch res.State {
	case planAwaitingApproval:
		res.Reasons = reasons
	case "active":
		for i := range res.Tasks {
			var job int64
			err := tx.QueryRow("SELECT id FROM jobs WHERE task_id = ? AND kind = ? ORDER BY id LIMIT 1",
				res.Tasks[i].TaskID, KindWork).Scan(&job)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return CreatePlanResult{}, fmt.Errorf("read the work job of task %d: %w", res.Tasks[i].TaskID, err)
			}
			res.Tasks[i].JobID = job
			if res.JobID == 0 {
				// A new task's first job: created, the key's first run.
				res.Answer, res.TaskID, res.JobID, res.Run = AnsCreated, res.Tasks[i].TaskID, job, 1
			}
		}
	}
	return res, nil
}

// queueTaskWorkTx queues a task's first work job on the task's key, its
// prompt composed here (§1.4): only the engine builds prompts, from the
// versioned template plus the spec verbatim. submitTx appends the
// job_created event and the task_spec message, as it does for the debug
// submit. A task that continues one of its deps (§6.1) gets session mode
// on the dep's author instead, resuming its session, where that author
// can be resumed from the new task's directory (continuePlacementTx).
func (e *Engine) queueTaskWorkTx(tx *sql.Tx, project, taskID int64, spec string, now time.Time) (SubmitResult, error) {
	if err := resolveBaseTx(tx, taskID, now); err != nil {
		return SubmitResult{}, err
	}
	// The work leases the land target as its base (§7.1): queue the sync
	// ahead of it when the base is the target, so the first wave waits on
	// one sync. A task stacked on a dependency's branch consumes no target.
	if err := e.maybeQueueSyncForBaseTx(tx, project, taskID, now); err != nil {
		return SubmitResult{}, err
	}
	check, err := taskCheckTx(tx, taskID)
	if err != nil {
		return SubmitResult{}, err
	}
	// The task's recorded snapshot is what the prompt carries (§5.10):
	// the worker text and the worker-audience skills.
	guidance, meta, err := taskWorkerGuidanceTx(tx, taskID)
	if err != nil {
		return SubmitResult{}, err
	}
	params := SubmitParams{
		Key:        fmt.Sprintf("task:%d", taskID),
		ProjectID:  project,
		TaskID:     taskID,
		Kind:       KindWork,
		Mode:       ModeFresh,
		Prompt:     prompt.ComposeWorkerPrompt(spec, check, "", guidance...),
		PromptMeta: meta,
	}
	if cont, err := e.continuePlacementTx(tx, taskID, now); err != nil {
		return SubmitResult{}, err
	} else if cont != nil {
		// The key's session becomes the dep author's (§4.2): the lease
		// reads the resume id from it, and its runner affinity keeps the
		// job on the runner that holds the session (§8), beside the agent
		// pin.
		if err := upsertSessionTx(tx, params.Key, cont.runner, cont.session, now); err != nil {
			return SubmitResult{}, err
		}
		params.Mode = ModeSession
		params.Harness = cont.harness
		params.RequireAgent = cont.agent
		params.Prompt = prompt.ComposeContinuePrompt(spec, check, guidance...)
	}
	return e.submitTx(tx, params, now)
}

// resolveBaseTx writes a task's base_ref when its work is queued (§6.1):
// the final result branch of the dependency it stacks on, as the engine
// recorded it on that task (a restart's -r<n> name included), so the
// worktree starts from the dependency's work and the review's diff
// base…branch shows only the task's own change. The stacked dependency
// is the one named base, else the continued dep (§6.1), else the only
// one; with several and neither named, or with none, the row keeps the
// project's default branch it was created with. A dependency that
// recorded no branch (a task that pushed none) leaves the default branch
// too. Every path that readies a task — creation, release, approval,
// amendment — queues through here.
func resolveBaseTx(tx *sql.Tx, taskID int64, now time.Time) error {
	var branch string
	err := tx.QueryRow(`SELECT COALESCE(x.branch, '') FROM task_deps d JOIN tasks x ON x.id = d.depends_on_task_id
		WHERE d.task_id = ? AND (d.is_base = 1 OR d.is_continue = 1 OR (SELECT COUNT(*) FROM task_deps o WHERE o.task_id = d.task_id) = 1)
		ORDER BY d.is_base DESC, d.is_continue DESC LIMIT 1`, taskID).Scan(&branch)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && branch == "") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the base of task %d: %w", taskID, err)
	}
	if _, err := tx.Exec(`UPDATE tasks SET base_ref = ?, updated_at = ? WHERE id = ?`, branch, fmtTime(now), taskID); err != nil {
		return fmt.Errorf("write the base of task %d: %w", taskID, err)
	}
	return nil
}

// depLandedBarrierTx reports whether an implement dependency dep has its
// work on the project's land target (§6.1), the wait_landed barrier's
// reading of one dependency: depLandedForTx (§7.1) minus both
// waiting-ref allowances — a landing waiting at the push gate or local
// does not count, and neither does a push-approved land job still in
// flight. Only a landing pushed or recorded by the trailer scan releases
// the barrier, so a verification task never starts from work that is not
// yet on the target.
func depLandedBarrierTx(tx *sql.Tx, dep int64) (bool, error) {
	var class string
	if err := tx.QueryRow("SELECT class FROM tasks WHERE id = ?", dep).Scan(&class); err != nil {
		return false, fmt.Errorf("read the class of dependency %d: %w", dep, err)
	}
	if !classOf(class).Lands {
		return true, nil // never lands, so nothing waits on it
	}
	var pushed string
	err := tx.QueryRow("SELECT pushed FROM landings WHERE task_id = ?", dep).Scan(&pushed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the landing of dependency %d: %w", dep, err)
	}
	return pushed == "pushed", nil
}

// waitLandedSatisfiedTx reports whether a wait_landed task's implement
// dependencies have all landed on the target (§6.1): the barrier the
// release rule reads past the dependencies' mere completion. A
// dependency of another class never lands and never blocks; a
// dependency with no landing, or one not yet pushed, holds the task
// pending.
func waitLandedSatisfiedTx(tx *sql.Tx, taskID int64) (bool, error) {
	rows, err := tx.Query(`SELECT d.depends_on_task_id FROM task_deps d JOIN tasks x ON x.id = d.depends_on_task_id
		WHERE d.task_id = ? AND x.class IN (`+landingClassesSQL()+`)`, taskID)
	if err != nil {
		return false, fmt.Errorf("read the implement dependencies of task %d: %w", taskID, err)
	}
	var deps []int64
	for rows.Next() {
		var dep int64
		if err := rows.Scan(&dep); err != nil {
			rows.Close()
			return false, fmt.Errorf("read the implement dependencies of task %d: %w", taskID, err)
		}
		deps = append(deps, dep)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("read the implement dependencies of task %d: %w", taskID, err)
	}
	rows.Close()
	for _, dep := range deps {
		landed, err := depLandedBarrierTx(tx, dep)
		if err != nil {
			return false, err
		}
		if !landed {
			return false, nil
		}
	}
	return true, nil
}

// releaseDependentsTx frees the tasks that waited on a task now done
// (§6.1): each pending dependent whose dependencies are all done turns
// ready and has its first work job queued, in the completion's own
// transaction. A dependent with another dependency still open keeps
// waiting, and so does one whose dependency failed or parked at
// needs_foreman: that dependency never reaches done, and the foreman
// decides the dependent's fate. A wait_landed dependent additionally
// holds until every implement dependency has landed on the target —
// pushed or trailer-recorded, never merely done, waiting, local or in
// flight. A dependent of a plan whose spend passed its budget parks
// instead, at the plan gate (§6.3, planbudget.go); the budget gate
// parks before the barrier reads, so a task held on spend parks even
// when its dependencies are landed.
func (e *Engine) releaseDependentsTx(tx *sql.Tx, project, done int64, now time.Time) error {
	rows, err := tx.Query(`SELECT t.id, t.spec, p.id, t.wait_landed FROM task_deps d JOIN tasks t ON t.id = d.task_id
		JOIN plans p ON p.id = t.plan_id AND p.state = 'active'
		WHERE d.depends_on_task_id = ? AND t.state = ?
		AND NOT EXISTS (SELECT 1 FROM task_deps o JOIN tasks x ON x.id = o.depends_on_task_id
			WHERE o.task_id = t.id AND x.state <> ?)
		ORDER BY t.id`, done, taskPending, taskDone)
	if err != nil {
		return fmt.Errorf("read the dependents of task %d: %w", done, err)
	}
	type freed struct {
		id         int64
		spec       string
		plan       int64
		waitLanded bool
	}
	var free []freed
	for rows.Next() {
		var f freed
		if err := rows.Scan(&f.id, &f.spec, &f.plan, &f.waitLanded); err != nil {
			rows.Close()
			return fmt.Errorf("read the dependents of task %d: %w", done, err)
		}
		free = append(free, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read the dependents of task %d: %w", done, err)
	}
	rows.Close()
	for _, f := range free {
		gate, err := planBudgetGateTx(tx, project, f.plan)
		if err != nil {
			return err
		}
		if held, err := gate.parkTx(e, tx, project, f.id, now); err != nil {
			return err
		} else if held {
			continue
		}
		if f.waitLanded {
			satisfied, err := waitLandedSatisfiedTx(tx, f.id)
			if err != nil {
				return err
			}
			if !satisfied {
				continue
			}
		}
		if _, err := tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`,
			taskReady, fmtTime(now), f.id); err != nil {
			return fmt.Errorf("ready task %d: %w", f.id, err)
		}
		if _, err := e.queueTaskWorkTx(tx, project, f.id, f.spec, now); err != nil {
			return err
		}
	}
	return nil
}

func taskTier(tier string) string {
	if tier == "" {
		return adapter.TierStandard
	}
	return tier
}

func validateTaskTierEffort(t PlanTask) error {
	if err := adapter.ValidateTier(t.Tier); err != nil {
		return err
	}
	if err := adapter.ValidateTaskEffort(t.Effort); err != nil {
		return err
	}
	return validateReviewTierEffort(t.ReviewTier, t.ReviewEffort)
}

// validateReviewTierEffort checks a task's own review tier and review
// effort; unset keeps the engine default.
func validateReviewTierEffort(tier, effort string) error {
	if err := adapter.ValidateTier(tier); err != nil {
		return fmt.Errorf("review %w", err)
	}
	if err := adapter.ValidateTaskEffort(effort); err != nil {
		return fmt.Errorf("review %w", err)
	}
	return nil
}
