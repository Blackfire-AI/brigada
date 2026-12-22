package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// classPlan is the outcome class of the planner itself (§8):
// each plan's completion counts one attempt on it for the project's
// foreman agent. It is measurement only — no dispatch behavior keys off
// it yet: the lease ranks agents by the class of the task's own jobs, and
// no job carries this class.
const classPlan = "plan"

// PlanRetarget re-points one waiting task's dependencies (§6.1): Deps
// replaces the task's whole dependency set, an empty list drops them all.
// Task and Deps name tasks of the plan by name, or by id as a decimal.
type PlanRetarget struct {
	Task string
	Deps []string
	// Base names the one of Deps the task stacks on, as PlanTask.Base
	// does; '' = the default rule. The task's earlier base goes with
	// its earlier dependencies.
	Base string
	// Continue names the one of Deps whose author's session the task
	// continues, as PlanTask.Continue does; '' = the earlier continued
	// dep goes with the earlier dependencies.
	Continue string
}

// PlanRetier changes a waiting or parked task's tier, effort, review tier,
// review effort, caps or — for a task that has not started — skills.
// Empty fields preserve their current values; Task accepts a plan task's
// name or decimal id.
type PlanRetier struct {
	Task         string
	Tier         string
	Effort       string
	ReviewTier   string
	ReviewEffort string
	// Caps merges key by key into the task's own caps (fix_rounds,
	// review_rounds, restart; 0 to 10); nil changes none.
	Caps map[string]int
	// Skills, in order, replaces the task's recorded skills (§5.10) when
	// the task has not started; nil keeps them. The re-resolution copies
	// the current texts.
	Skills []string
}

// Spec edit modes of a PlanRespec.
const (
	RespecReplace = "replace"
	RespecAppend  = "append"
)

// PlanRespec edits the spec of a pending task, one with no job yet: Mode
// replace (the default) swaps the whole spec for Spec, append adds Spec
// after the current one. Task accepts a plan task's name or decimal id.
// The edit re-resolves the task's role texts and skills (§5.9, §5.10):
// Skills, in order, replaces the recorded skills — nil keeps them — and
// the current texts are copied whatever Skills says.
type PlanRespec struct {
	Task   string
	Spec   string
	Mode   string
	Skills []string
	// ToolGrants replaces the task's tool grants (§6.1) — nil keeps
	// them, a list (even empty) replaces them.
	ToolGrants []string
	// Closes and Refs replace the task's issue numbers (§6.1) — nil keeps
	// each list, a list (even empty) replaces it. The lists are checked
	// together as the task would hold them after the edit.
	Closes []int64
	Refs   []int64
	// CommitLines replaces the task's required commit lines (§6.1) — nil
	// keeps them, a list (even empty) replaces them.
	CommitLines []string
}

// PlanNote sets the pending note of a task (§6.2): the words its next
// worker job carries in its prompt. Task accepts a plan task's name or
// decimal id. Setting replaces the task's pending note; an empty Note
// clears it.
type PlanNote struct {
	Task string
	Note string
}

// PlanCancel names one task an amendment cancels (§6.2): Task accepts a
// plan task's name or decimal id, and Reason, optional, says why. The
// reason is recorded verbatim on the task's task_cancelled_by_amend
// event; a missing or blank one is recorded as noCancelReason.
type PlanCancel struct {
	Task   string
	Reason string
}

// noCancelReason is the reason a cancel event records when the cancel
// gave none: a reason is expected on every cancel, and history shows
// the cancel that lacked one for what it is.
const noCancelReason = "no reason given"

// PlanAmendment is what the foreman changes in a live plan (§12.2): tasks
// to add (their Deps name tasks of the plan, old or added), tasks to
// cancel, waiting tasks whose dependencies are re-pointed, waiting or
// parked tasks whose tier or effort is changed, and pending tasks whose
// spec is edited.
type PlanAmendment struct {
	Add      []PlanTask
	Cancel   []PlanCancel
	Retarget []PlanRetarget
	Retier   []PlanRetier
	Respec   []PlanRespec
	Note     []PlanNote
	// SkipApproved says the user themself approved the cancellations of
	// this amendment: only a user's token can say so, never the foreman's
	// own. Without it a cancelled task is an abandoned one, and the
	// planner's outcome counts it against the plan.
	SkipApproved bool
	// Caller names who asked for the amendment, the foreman or the user,
	// recorded on each task_cancelled_by_amend event it writes.
	Caller string
}

// HeldTask is one task the amendment added or respecified that a plan rule held (§6.3):
// it parks at needs_foreman with Reason — the rule's name — while the
// plan stays active and the rest runs on.
type HeldTask struct {
	TaskID int64
	Name   string
	Reason string
}

// AmendPlanResult is what AmendPlan did: the plan's state after it, the
// added tasks, the ids cancelled, re-pointed or retiered, every task the
// amendment started (a work job queued), added or not, and the kept shape
// the amendment leaves with its growth against the plan's baseline.
// Reasons says why the plan waits for approval, when it does; Held names
// the added or respecified tasks a plan rule held. Respecced lists the
// tasks whose spec was edited.
type AmendPlanResult struct {
	PlanID     int64
	State      string
	Added      []CreatedTask
	Cancelled  []int64
	Retargeted []int64
	Retiered   []int64
	Respecced  []int64
	Noted      []int64
	Started    []CreatedTask
	Held       []HeldTask
	Reasons    []string
	// Shape is the kept shape the amendment leaves (§6.2 "Plan shape"):
	// the projected post-amendment plan, done, failed and retired tasks
	// kept and cancelled ones out. Growth is the compact growth summary
	// (§6.3 "Summaries and invariants"): the plan's approved-shape
	// baseline against that shape, and the dimensions over their limits.
	// Both are filled from the evaluation the growth hold holds by, so a
	// hold and the summaries never disagree; no gate or hold reads them.
	Shape  PlanShape     `json:"shape"`
	Growth GrowthSummary `json:"growth"`
}

// ErrPlanNotLive refuses an amendment of a plan that is done or cancelled.
var ErrPlanNotLive = errors.New("plan is not live")

// AmendPlan is the foreman's plan_amend (§12.2): add tasks, cancel tasks
// re-point dependencies, change waiting or parked tasks' tier or effort, and
// replace or append to a pending task's spec, validated whole — names
// unique, deps in the plan and live, no cycle — before anything is
// written. Cancelling a task stops its live jobs. In the same transaction
// the waiting state re-evaluates as creation does (a pending task whose
// dependencies are all done turns ready and queues its work job), the
// approval limit is evaluated again for the amended plan, and a plan the
// amendment closed is finished. One plan_amended event names the change,
// and each task the amendment newly cancels records one
// task_cancelled_by_amend event with its reason, verbatim, and the
// caller; a task already cancelled records nothing.
// project scopes the plan to one project; 0 names any. With the plan's
// project's require_issue on, each added implement task and each respec
// that replaces refs, closes or commit_lines names an issue first (§6.1):
// issueCheckedUpdate runs the write twice around the forge check.
func (e *Engine) AmendPlan(ctx context.Context, project, plan int64, am PlanAmendment) (AmendPlanResult, error) {
	var res AmendPlanResult
	// The setting is the plan's own project's, read under the scope the
	// write applies: a plan out of scope leaves proj 0, which reads as
	// off, so the write refuses it as it does with the setting off.
	var proj int64
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRow("SELECT project_id FROM plans WHERE id = ?1 AND (?2 = 0 OR project_id = ?2)", plan, project).Scan(&proj)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return AmendPlanResult{}, fmt.Errorf("amend plan %d: read the plan: %w", plan, err)
	}
	var seen []respecRow // the respecced tasks as the first pass read them
	passes := 0
	err = e.issueCheckedUpdate(ctx, issueCall{project: proj, caller: issueCallerPlanAmend, plan: plan,
		write: func(tx *sql.Tx, collect bool) ([]issueCheckTask, error) {
			now := e.cfg.Now()
			if _, err := e.sweepTx(tx, now); err != nil {
				return nil, err
			}
			var rows []respecRow
			if collect {
				// Compared before the write, whose own refusal of a task
				// that moved since pass 1 would hide the change.
				var err error
				if rows, err = respecRowsTx(tx, plan, am.Respec); err != nil {
					return nil, err
				}
				if passes++; passes == 1 {
					seen = rows
				} else if label, same := sameRespecRows(seen, rows); !same {
					return nil, &IssueRefusal{Text: issueCallAgainText, Label: label}
				}
			}
			r, err := e.amendPlanTx(tx, project, plan, am, now)
			if err != nil {
				return nil, err
			}
			res = r
			if !collect {
				return nil, nil
			}
			tasks, err := issueTasksTx(tx, proj, r.Added)
			if err != nil {
				return nil, err
			}
			respecced, err := respecIssueTasksTx(tx, proj, am.Respec, rows)
			return append(tasks, respecced...), err
		}})
	var refused *IssueRefusal
	if errors.As(err, &refused) {
		return AmendPlanResult{}, refused
	}
	if err != nil {
		return AmendPlanResult{}, fmt.Errorf("amend plan %d: %w", plan, err)
	}
	return res, nil
}

// amendNode is one task of the plan as the amendment sees it: id 0 for a
// task the amendment adds.
type amendNode struct {
	id                      int64
	name, state             string
	spec, check, class      string
	title                   string
	deps                    []int // indexes into the node list
	base                    int   // the named base, an index into the node list; -1 = none named
	cont                    int   // the named continued dep, an index into the node list; -1 = none named
	cancelNow, retargetedBy bool
	skipApproved            bool // a cancelled task whose skip the user approved
	waitLanded              bool // the dependent's release waits for landing (§6.1)
	// extra is the list the task itself named (§5.8), nil when it inherits
	// the project default; extraRec is the record an added task carries.
	extra    []ExtraRepo
	extraRec string
	// grants are the task's tool grants (§6.1), which the approval rules
	// judge (§6.3).
	grants []string
	// retro marks a retro task, which approval_retro holds (§14.3).
	retro bool
	// effectiveTier and capsJSON are what the kept shape reads of a task
	// (§6.2): the tier it runs at after any escalation
	// (tasks.effective_tier) and its round-caps column as stored, '' or
	// '{}' for the engine's defaults.
	effectiveTier string
	capsJSON      string
	// closes and refs are the task's issue numbers (§6.1).
	closes, refs []int64
}

func (n amendNode) label() string {
	switch {
	case n.name != "" && n.id != 0:
		return fmt.Sprintf("task %d %s", n.id, n.name)
	case n.name != "":
		return n.name
	case n.id != 0:
		return fmt.Sprintf("task %d", n.id)
	}
	return "an added task"
}

// amendPlanTx is the plan_amend write, in three phases over one
// amendPlanState. Prepare and validate reads the plan and refuses what
// it cannot amend. The graph and rule phases then decide, over the
// whole amended plan, whether the amendment stands: nothing of the
// amendment is written before the last of them admits it. The write
// phases write it and record it in the one order the result and the
// events keep. The caller owns the transaction's commit and rollback.
func (e *Engine) amendPlanTx(tx *sql.Tx, project, plan int64, am PlanAmendment, now time.Time) (AmendPlanResult, error) {
	s := &amendPlanState{
		e: e, tx: tx, project: project, plan: plan, am: am,
		now: now, nowStr: fmtTime(now),
		// The three task-state statements stay as literals in this
		// function: taskparkscan_test.go finds them by AST and names
		// amendPlanTx as their site.
		cancelSQL:        `UPDATE tasks SET state = ?, skip_approved = ?, updated_at = ?, settled_at = ? WHERE id = ?`,
		respecPendingSQL: `UPDATE tasks SET spec = ?, state = ?, updated_at = ? WHERE id = ?`,
		insertSQL: `INSERT INTO tasks (plan_id, name, title, spec, check_cmd, class, state, base_ref, caps, setup, extra_repos, tier, effective_tier, effort, effective_effort, review_tier, review_effort, wait_landed, tool_grants, closes, refs, commit_lines, created_at, updated_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	}

	// a. Prepare and validate.
	if err := s.prepareTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.prepareAddedTasksTx(); err != nil {
		return AmendPlanResult{}, err
	}

	// b. The amendment's graph and rules, over the whole amended plan.
	// Each step refuses the whole amendment, in the order the refusals
	// take precedence: what the amendment does to each task it names,
	// then the dependencies, then the cycle and a cancel's dependents;
	// the approval rules come last, holding rather than refusing.
	if err := s.planCancels(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.planRetargetsTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.planRetiers(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.planRespecs(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.planNotes(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.repointDepsTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.checkCycle(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.checkCancelledDependents(); err != nil {
		return AmendPlanResult{}, err
	}
	// An active plan from before the approved-shape baseline gets it here,
	// from its shape before this amendment (§6.3): ahead of the rules and
	// of the amendment's own writes, and undone with them on a refusal.
	if err := e.initApprovedShapeTx(tx, plan); err != nil {
		return AmendPlanResult{}, err
	}
	// The result's summaries (§6.3 "Summaries and invariants") — the kept
	// shape the amendment leaves and its growth against the baseline the
	// step above made sure of — are taken before the rules, from the same
	// projection and baseline they hold by.
	if err := s.summarizeTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.judgeRulesTx(); err != nil {
		return AmendPlanResult{}, err
	}

	// c. Write and event: nothing of the amendment is written before this
	// point, and the order below is the one the result's slices and the
	// events keep.
	if err := s.writeTasksTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.writeDepsTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.writePlanStateTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.reviewRoundTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.readyWaitingTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.recordAmendTx(); err != nil {
		return AmendPlanResult{}, err
	}
	if err := s.finishPlanTx(); err != nil {
		return AmendPlanResult{}, err
	}
	return s.res, nil
}

func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("task %d", id)
	}
	return strings.Join(parts, ", ")
}

// loadAmendNodesTx reads a plan's tasks, by id, with their dependencies
// as indexes into the same list.
func loadAmendNodesTx(tx *sql.Tx, plan int64) ([]amendNode, error) {
	rows, err := tx.Query(`SELECT id, name, state, title, spec, COALESCE(check_cmd, ''), class, skip_approved, COALESCE(extra_repos, ''), wait_landed, tool_grants, closes, refs, retro,
		effective_tier, COALESCE(caps, '')
		FROM tasks WHERE plan_id = ? ORDER BY id`, plan)
	if err != nil {
		return nil, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
	}
	var nodes []amendNode
	for rows.Next() {
		n := amendNode{base: -1, cont: -1}
		var extraRec, grants, closes, refs string
		if err := rows.Scan(&n.id, &n.name, &n.state, &n.title, &n.spec, &n.check, &n.class, &n.skipApproved, &extraRec, &n.waitLanded, &grants, &closes, &refs, &n.retro,
			&n.effectiveTier, &n.capsJSON); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
		}
		// Only a list the task named is the plan's to re-check (§5.8); an
		// inherited default never needed approval.
		if spec := parseExtraReposRecord(extraRec); spec != nil && spec.Source == ExtraSourceTask {
			n.extra = spec.Repos
		}
		n.grants = parseTaskToolGrants(grants)
		n.closes, n.refs = parseIssueLines(closes), parseIssueLines(refs)
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read the tasks of plan %d: %w", plan, err)
	}
	rows.Close()
	idx := map[int64]int{}
	for i, n := range nodes {
		idx[n.id] = i
	}
	edges, err := tx.Query(`SELECT task_id, depends_on_task_id, is_base, is_continue FROM task_deps WHERE plan_id = ? ORDER BY task_id, depends_on_task_id`, plan)
	if err != nil {
		return nil, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
	}
	defer edges.Close()
	for edges.Next() {
		var a, b int64
		var isBase, isContinue bool
		if err := edges.Scan(&a, &b, &isBase, &isContinue); err != nil {
			return nil, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
		}
		i, ok1 := idx[a]
		j, ok2 := idx[b]
		if ok1 && ok2 {
			nodes[i].deps = append(nodes[i].deps, j)
			if isBase {
				nodes[i].base = j
			}
			if isContinue {
				nodes[i].cont = j
			}
		}
	}
	return nodes, edges.Err()
}

// cancelTaskJobsTx stops every live job of a task, so a cancelled or
// retired task leaves no worker running or queued. reason names who
// asked, recorded on each job_cancelled event.
func (e *Engine) cancelTaskJobsTx(tx *sql.Tx, task int64, reason string, now time.Time) error {
	// A cancelled or retired task restarts nothing: its pending
	// stop-running restart (§5.6) goes with its jobs.
	if err := clearStopPendingTx(tx, task, now); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id FROM jobs WHERE task_id = ? ORDER BY id`, task)
	if err != nil {
		return fmt.Errorf("read the jobs of task %d: %w", task, err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read the jobs of task %d: %w", task, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read the jobs of task %d: %w", task, err)
	}
	rows.Close()
	for _, id := range ids {
		job, err := loadJobTx(tx, id)
		if err != nil {
			return err
		}
		if job == nil || isTerminal(job.Status) {
			continue
		}
		if _, err := e.cancelTx(tx, job, reason, now); err != nil {
			return err
		}
	}
	// Cancelling a member's task stops the batch that reserves it (§7.1),
	// as it stops the task's own live jobs; the sweep releases the other
	// members, and they land in the next batch.
	if b, err := reservedBatchTx(tx, task); err != nil {
		return err
	} else if b != nil {
		if _, err := e.cancelTx(tx, b, reason, now); err != nil {
			return err
		}
	}
	return nil
}

// startedWorkTx lists the work jobs of the plan's tasks queued at now:
// those this transaction's review conclusion started, which readied the
// tasks before the caller could see them.
func startedWorkTx(tx *sql.Tx, plan int64, now time.Time) ([]CreatedTask, error) {
	rows, err := tx.Query(`SELECT t.id, t.name, j.id FROM jobs j JOIN tasks t ON t.id = j.task_id
		WHERE t.plan_id = ? AND j.kind = ? AND j.created_at = ? ORDER BY j.id`, plan, KindWork, fmtTime(now))
	if err != nil {
		return nil, fmt.Errorf("read the started work of plan %d: %w", plan, err)
	}
	defer rows.Close()
	var out []CreatedTask
	for rows.Next() {
		var c CreatedTask
		if err := rows.Scan(&c.TaskID, &c.Name, &c.JobID); err != nil {
			return nil, fmt.Errorf("read the started work of plan %d: %w", plan, err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// readyPlanTasksTx starts every pending task of an active plan whose
// dependencies are all done — none counts — turning it ready with its
// first work job queued, as creation and approval do. A wait_landed task
// also waits for every implement dependency's landing (§6.1). A task of
// a plan whose spend passed its budget parks instead, at the plan gate
// (§6.3, planbudget.go), and is returned among the held.
func (e *Engine) readyPlanTasksTx(tx *sql.Tx, project, plan int64, now time.Time) ([]CreatedTask, []HeldTask, error) {
	rows, err := tx.Query(`SELECT t.id, t.name, t.spec, t.wait_landed FROM tasks t
		WHERE t.plan_id = ? AND t.state = ?
		AND NOT EXISTS (SELECT 1 FROM task_deps o JOIN tasks x ON x.id = o.depends_on_task_id
			WHERE o.task_id = t.id AND x.state <> ?)
		ORDER BY t.id`, plan, taskPending, taskDone)
	if err != nil {
		return nil, nil, fmt.Errorf("read the ready tasks of plan %d: %w", plan, err)
	}
	type wave struct {
		id         int64
		name, spec string
		waitLanded bool
	}
	var first []wave
	for rows.Next() {
		var w wave
		if err := rows.Scan(&w.id, &w.name, &w.spec, &w.waitLanded); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("read the ready tasks of plan %d: %w", plan, err)
		}
		first = append(first, w)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("read the ready tasks of plan %d: %w", plan, err)
	}
	rows.Close()
	gate, err := planBudgetGateTx(tx, project, plan)
	if err != nil {
		return nil, nil, err
	}
	var out []CreatedTask
	var held []HeldTask
	for _, w := range first {
		if h, err := gate.parkTx(e, tx, project, w.id, now); err != nil {
			return nil, nil, err
		} else if h {
			held = append(held, HeldTask{TaskID: w.id, Name: w.name, Reason: gate.heldReason})
			continue
		}
		if w.waitLanded {
			satisfied, err := waitLandedSatisfiedTx(tx, w.id)
			if err != nil {
				return nil, nil, err
			}
			if !satisfied {
				continue
			}
		}
		if _, err := tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`,
			taskReady, fmtTime(now), w.id); err != nil {
			return nil, nil, fmt.Errorf("ready task %d: %w", w.id, err)
		}
		sr, err := e.queueTaskWorkTx(tx, project, w.id, w.spec, now)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, CreatedTask{TaskID: w.id, Name: w.name, JobID: sr.JobID, answer: sr.Answer, run: sr.Run})
	}
	return out, held, nil
}

// planLiveWorkTx reads, from a plan's nodes alone, whether live work
// remains (§6.2, #133) and which task ids hold it — no writes, no events,
// no wake. Live work is: a task not done, cancelled, failed, retired or
// permanently-waiting pending (a pending task behind a dead dependency
// is named, never live); a wait_landed pending task still waiting on the
// landing barrier (§6.1); a done task whose land job is queued or
// running (§7.1: the plan closes when the landing has an outcome, so a
// failed landing counts against it); a done task with no landing record
// held at the land gate (its landing waits on the user's release); and a
// done task with no landing record the land rule would land — done,
// implement, approved (§7.1) — with no rejected hold declining it: most
// often a dependency of its own has not landed, so no land job exists. A
// hold the user rejected is that decline (§6.3), not live work, and a
// hold on a landing already recorded is the push phase's (§7.1), beside
// a waiting push — neither holds a plan open. A retired task is settled
// (§6.2): it never lands and never waits, so it is not live work
// either. The plan-close rule (finishPlanIfClosedTx) and the start-up
// reopen pass (ReopenStrandedPlans, #137) both read it here, so a plan
// the one would keep open the other reopens.
func planLiveWorkTx(tx *sql.Tx, nodes []amendNode) ([]int64, error) {
	var live []int64
	for _, n := range nodes {
		switch n.state {
		case taskDone:
			// A done task whose land job is queued or running is still
			// live work (§7.1): the plan closes when the landing has an
			// outcome, so the done report names it and a failed landing
			// counts against the plan. So is one the land rule would
			// land whose landing has not happened and not been declined
			// (#133): no landing record yet — most often a dependency
			// of its own has not landed, so no land job exists, or the
			// task is held at the land gate, its landing waiting on the
			// user's release — the landing, or its failure, is still to
			// come, and the plan must not close done over it. A hold
			// the user rejected is that decline (§6.3): the landing
			// will never happen, so it is not live work and the report
			// names it declined. A hold on a landing already recorded
			// is a different hold (§6.3, §7.1): the push phase's,
			// beside a waiting push — the plan may close, the report
			// naming the task under "waits to push" — and the one live
			// land job such a hold may carry is the engine's re-check
			// of that push (issue #142), which waits like the push it
			// re-checks, so it is not live work either.
			l, err := landingTx(tx, n.id)
			if err != nil {
				return nil, err
			}
			recheck := false
			if l != nil && l.Pushed == "waiting" {
				if reason, held, err := heldLandHoldTx(tx, n.id); err != nil {
					return nil, err
				} else if held && landReadyHold(reason) {
					recheck = true
				}
			}
			if !recheck {
				if liveJob, err := liveLandJobTx(tx, n.id); err != nil {
					return nil, err
				} else if liveJob {
					live = append(live, n.id)
					continue
				}
			}
			if l != nil {
				continue
			}
			if _, held, err := heldLandHoldTx(tx, n.id); err != nil {
				return nil, err
			} else if held {
				// The land gate holds a landing still to come
				// (#133): the plan waits for the user's release
				// and the landing it queues.
				live = append(live, n.id)
				continue
			}
			if landable, err := landableDoneTx(tx, n.id); err != nil {
				return nil, err
			} else if landable {
				if rejected, err := rejectedLandHoldTx(tx, n.id); err != nil {
					return nil, err
				} else if !rejected {
					live = append(live, n.id)
					continue
				}
			}
		case taskPending:
			// A pending task usually waits on a dependency that will
			// never be done, and the close names it. The exception is a
			// wait_landed task whose dependencies are all done and none
			// of whose implement dependencies' landings was declined
			// (§6.1): it is held only by the landing barrier, so it is
			// live work that keeps the plan open until the landing
			// settles and the task runs.
			if n.waitLanded {
				still, err := waitLandedLiveTx(tx, nodes, n.deps)
				if err != nil {
					return nil, err
				}
				if still {
					live = append(live, n.id)
				}
			}
		case taskCancelled, taskFailed, taskRetired:
			// The close names these — the failed, the abandoned or
			// approved skip, the retired — and so does the pass not
			// reopen over them: a retired one is settled for good (§6.2).
		default:
			live = append(live, n.id) // live work remains
		}
	}
	return live, nil
}

// waitLandedLiveTx reports whether a pending wait_landed task is still
// live work (§6.1): every dependency done, and no implement dependency's
// landing declined, so the landing barrier alone holds it and will
// settle. A dependency still open, or a declined landing, leaves it to
// the close's "never run" report.
func waitLandedLiveTx(tx *sql.Tx, nodes []amendNode, deps []int) (bool, error) {
	for _, j := range deps {
		if nodes[j].state != taskDone {
			return false, nil // a dep still open: not this task's turn
		}
		if !classOf(nodes[j].class).Lands {
			continue // a dep of a class that never lands never declines
		}
		rejected, err := rejectedLandHoldTx(tx, nodes[j].id)
		if err != nil {
			return false, err
		}
		if rejected {
			return false, nil // the landing will never happen
		}
	}
	return true, nil
}

// finishPlanIfClosedTx finishes an active plan with no live work left
// (§6.2): every task is done, failed, cancelled, retired or pending
// behind one that will never be done. Those permanently waiting tasks
// are the plan's open end, and the plan_done event — the foreman's done
// report — names them, with any failed task and each retired one with
// its reason, so the user sees what never ran and what was set aside. A blocked
// plan never reaches that: done work that can never land (§6.2, a
// cancelled or failed dependency under it) keeps the plan active, one
// wake per blockage telling the foreman. So does a done task whose
// landing is still to come (§7.1, #133): one the land rule would land,
// with no landing record yet — most often a dependency of its own has
// not landed, or it is held at the land gate, its landing waiting on
// the user's release — is live work, and a landing
// that later fails parks its task under a plan that is still active and
// the foreman can still act on. A landing the user declined — a
// rejected land hold (§6.3) — is not live work: it will never happen,
// and the report names it declined. The report also carries the plan's
// actuals (§6.2): the tokens and dollars, wall time, restarts, and
// fix/review rounds spent, summed from the jobs' records, with a counter
// no harness reported left unknown, never zero. The close then lapses an
// unanswered retro offer and may make one (§14.1, retroOfferTx). The plan also counts one
// attempt on the "plan" class for the foreman's agent: a success when
// every task ended done, was cancelled with the user's approval
// (skip_approved) or was retired, a failure when a task failed out,
// was cancelled without that approval, or never ran. It reports whether
// it finished the plan.
func (e *Engine) finishPlanIfClosedTx(tx *sql.Tx, project, plan, task, job int64, now time.Time) (bool, error) {
	var state string
	if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", plan).Scan(&state); err != nil {
		return false, fmt.Errorf("read plan %d: %w", plan, err)
	}
	if state != "active" {
		return false, nil
	}
	nodes, err := loadAmendNodesTx(tx, plan)
	if err != nil {
		return false, err
	}
	blocked, err := e.evalPlanBlockageTx(tx, project, plan, nodes, now)
	if err != nil {
		return false, err
	}
	if blocked {
		return false, nil
	}
	// The live-work test is the helper's, shared with the start-up
	// reopen pass (#137), so the two can never drift apart.
	if live, err := planLiveWorkTx(tx, nodes); err != nil {
		return false, err
	} else if len(live) > 0 {
		return false, nil
	}
	var failed, waiting, cancelled, retired []string
	for _, n := range nodes {
		switch n.state {
		case taskDone:
			// Live work the helper above already ruled on: a done task
			// that reached the close is settled (§7.1, #133) — its
			// landing recorded, declined by a rejected hold, or of a
			// class that never lands — and the report below names it.
		case taskCancelled:
			// Only a skip the user approved is a skip: the foreman's own
			// cancellation is an abandoned task, whatever state it was in
			// (a restarted failure is ready, too). The report says each
			// as it counts: an abandonment among the failures, an
			// approved skip as cancelled.
			if !n.skipApproved {
				failed = append(failed, fmt.Sprintf("%s (cancelled without the user's approval)", n.label()))
			} else {
				cancelled = append(cancelled, n.label())
			}
		case taskFailed:
			failed = append(failed, n.label())
		case taskRetired:
			// A retirement is a deliberate settle (§6.2): the report
			// names the task retired with the reason it was retired for,
			// verbatim, and it counts neither as a failure nor as a
			// success of the plan.
			why, err := taskRetireReasonTx(tx, n.id)
			if err != nil {
				return false, err
			}
			if why == "" {
				why = "retired"
			}
			retired = append(retired, fmt.Sprintf("%s (%s)", n.label(), why))
		case taskPending:
			why := make([]string, 0, len(nodes))
			for _, j := range n.deps {
				if nodes[j].state != taskDone {
					why = append(why, fmt.Sprintf("%s %s", nodes[j].label(), nodes[j].state))
				}
			}
			waiting = append(waiting, fmt.Sprintf("%s (waits on %s)", n.label(), strings.Join(why, ", ")))
		default:
			return false, nil // live work remains
		}
	}
	if _, err := tx.Exec(`UPDATE plans SET state = ?, updated_at = ? WHERE id = ?`,
		planDone, fmtTime(now), plan); err != nil {
		return false, fmt.Errorf("finish plan %d: %w", plan, err)
	}
	if err := recordPlanOutcomeTx(tx, project, len(failed) == 0 && len(waiting) == 0, now); err != nil {
		return false, err
	}
	// What landed, and what waits (§7.1): a done task with a landing
	// record landed — or waits at the push gate when its landing is
	// recorded waiting, a hold on that push beside it — and one whose
	// hold the user rejected is named declined, its landing cancelled.
	// A done task that kept the plan open above — landable with no
	// record, or held at the land gate — never reaches this close, and
	// a class the land rule's own eligibility (§7.1) skips never lands,
	// so neither is named here: the close waits for the first and the
	// report never speaks of the second. The done report names all of
	// it, beside what was cancelled with the user's approval, what
	// failed and what never ran.
	var landed, gated, declined []string
	for _, n := range nodes {
		if n.state != taskDone {
			continue
		}
		if l, err := landingTx(tx, n.id); err != nil {
			return false, err
		} else if l != nil {
			if l.Pushed == "waiting" {
				gated = append(gated, fmt.Sprintf("%s (waits to push)", n.label()))
			} else {
				landed = append(landed, fmt.Sprintf("%s (%s@%s)", n.label(), l.TargetBranch, l.Commit))
			}
			continue
		}
		if rejected, err := rejectedLandHoldTx(tx, n.id); err != nil {
			return false, err
		} else if rejected {
			declined = append(declined, n.label())
		}
	}
	// A done task of a class that never lands whose done result changed
	// files (§6.2): the report names each, with its class, the branch and
	// the number of paths. The 7-day end is the needs-you line's alone:
	// the report names the task however long before the close it ended.
	var changed []string
	for _, n := range nodes {
		if n.state != taskDone {
			continue
		}
		warned, err := changedNeverLandsTx(tx, project, n.id, time.Time{})
		if err != nil {
			return false, err
		}
		for _, w := range warned {
			changed = append(changed, w.text())
		}
	}
	var report []string
	if len(failed) == 0 && len(waiting) == 0 && len(gated) == 0 && len(cancelled) == 0 && len(declined) == 0 && len(retired) == 0 && len(changed) == 0 && len(landed) > 0 {
		report = append(report, "all tasks landed")
	} else {
		if len(landed) > 0 {
			report = append(report, "landed: "+strings.Join(landed, ", "))
		}
		if len(gated) > 0 {
			report = append(report, "waits at a gate: "+strings.Join(gated, "; "))
		}
		if len(declined) > 0 {
			report = append(report, "landing declined: "+strings.Join(declined, ", "))
		}
		if len(failed) > 0 {
			report = append(report, "failed: "+strings.Join(failed, ", "))
		}
		if len(cancelled) > 0 {
			report = append(report, "cancelled: "+strings.Join(cancelled, ", ")+" (with the user's approval)")
		}
		if len(retired) > 0 {
			report = append(report, "retired: "+strings.Join(retired, ", "))
		}
		if len(waiting) > 0 {
			report = append(report, "never ran: "+strings.Join(waiting, "; "))
		}
		if len(changed) > 0 {
			report = append(report, "changed files but never lands: "+strings.Join(changed, ", "))
		}
	}
	// The plan's actuals (§6.2): what the jobs' harnesses reported and
	// the rounds they spent, beside the task names above. Unknown
	// counters stay unknown, never zero.
	actuals, err := planActualsTx(tx, plan)
	if err != nil {
		return false, err
	}
	report = append(report, "spent: "+planActualText(actuals))
	// A retro plan's done report and its notification name the texts the
	// retro changed (§14.5, §10).
	retro, retroChanged, err := retroPlanTextsTx(tx, plan)
	if err != nil {
		return false, err
	}
	if retro {
		report = append(report, RetroChangedText(retroChanged))
	}
	// Its outside findings ride the event too, for the wake line and the
	// notification (§14.5).
	outside, outsideDropped, notReviewed, err := retroPlanOutsideTx(tx, plan)
	if err != nil {
		return false, err
	}
	if err := inboxEventTx(tx, evPlanDone, project, task, job,
		eventPayload{Status: planDone, Plan: plan, Reason: strings.Join(report, "; "),
			Retro: retro, RetroChanged: retroChanged,
			Outside: outside, Count: outsideDropped, NotReviewed: notReviewed}, now); err != nil {
		return false, err
	}
	// The retro offer (§14.1): the close lapses an unanswered offer and
	// counts the flagged tasks; an offer it makes rides the same wake.
	if err := e.retroOfferTx(tx, project, plan, now); err != nil {
		return false, err
	}
	return true, e.wakeForemanTx(tx, project, now)
}

// heldLandHoldTx reads the reason of the task's held land-gate hold
// (§6.3, §7.1): a land_holds row in state held — a gate or rule that
// waits for the user, with no job. held is false when the task has no
// such row.
func heldLandHoldTx(tx *sql.Tx, taskID int64) (reason string, held bool, err error) {
	err = tx.QueryRow(`SELECT reason FROM land_holds WHERE task_id = ? AND state = 'held'`, taskID).
		Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the land hold of task %d: %w", taskID, err)
	}
	return reason, true, nil
}

// rejectedLandHoldTx reports whether the task's land-gate hold was
// rejected by the user (§6.3): a land_holds row in state rejected, the
// landing cancelled, never to happen. The plan-closing rule (§7.1,
// #133) counts such a task declined, not live work.
func rejectedLandHoldTx(tx *sql.Tx, taskID int64) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM land_holds WHERE task_id = ? AND state = 'rejected'`, taskID).
		Scan(&n); err != nil {
		return false, fmt.Errorf("read the rejected land hold of task %d: %w", taskID, err)
	}
	return n > 0, nil
}

// recordPlanOutcomeTx counts one finished plan on the outcome record's
// plan class (§8) for the project's foreman: the agent a runner
// advertises for the project's foreman harness and model. A project with
// no foreman chosen, or whose foreman no runner advertises, has nobody
// to score and records nothing. Measurement only: no dispatch behavior
// keys off the plan class yet.
func recordPlanOutcomeTx(tx *sql.Tx, project int64, success bool, now time.Time) error {
	var harness, model string
	if err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", project).
		Scan(&harness, &model); err != nil {
		return fmt.Errorf("read the foreman of project %d: %w", project, err)
	}
	if harness == "" || model == "" {
		return nil
	}
	var agent int64
	err := tx.QueryRow("SELECT id FROM agents WHERE harness = ? AND model = ? ORDER BY id LIMIT 1", harness, model).Scan(&agent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the foreman's agent: %w", err)
	}
	successes := 0
	if success {
		successes = 1
	}
	if _, err := tx.Exec(`INSERT INTO outcomes (project_id, agent_id, class, attempts, successes, updated_at)
		VALUES (?, ?, ?, 1, ?, ?)
		ON CONFLICT(project_id, agent_id, class, skills) DO UPDATE SET
			attempts = attempts + 1, successes = successes + excluded.successes, updated_at = excluded.updated_at`,
		project, agent, classPlan, successes, fmtTime(now)); err != nil {
		return fmt.Errorf("record the outcome of the plan: %w", err)
	}
	return nil
}
