package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// The plan's shape (§6.2 "Plan shape"): one bounded twelve-field object,
// in two named scopes, for every surface that shows it — the plan
// review's Plan shape: block and the planning tool results over the kept
// scope, the status remaining display over the remaining scope.
// planShapeTx is the one engine function that computes it, so the local
// CLI, MCP and a remote caller read the same facts. The six structural
// fields are facts of the graph and the round caps, computed by
// planShapeOf (planreview.go); the six est_* ranges are the historical
// estimator's (planestimate.go), nil while unknown: absent from the
// JSON and never zero. PlanShapeLine spells the twelve for text, and the
// plan review's Plan shape: block through the same planShapeFields.

// PlanShape is the design's shape object: exactly these twelve fields,
// in this order, under these JSON names — bounded numbers only, never a
// spec or a transcript. Each est_* range is nil while it is unknown.
type PlanShape struct {
	// Tasks counts the tasks in scope; CriticalPath is the longest
	// dependency chain among them.
	Tasks        int `json:"tasks"`
	CriticalPath int `json:"critical_path"`
	// ExpectedWork, ExpectedFix and ExpectedReview are the worker, fix
	// and review invocation counts planShapeOf computes.
	ExpectedWork   int `json:"expected_work"`
	ExpectedFix    int `json:"expected_fix"`
	ExpectedReview int `json:"expected_review"`
	// VerificationRuns counts a task once when its class is review or
	// its wait_landed barrier is set, whatever its class.
	VerificationRuns int `json:"verification_runs"`
	// The estimate ranges: tokens in integers, dollars and seconds as
	// reals, as planActualsTx reads the columns they are estimated from.
	EstTokensLow       *int64   `json:"est_tokens_low,omitempty"`
	EstTokensHigh      *int64   `json:"est_tokens_high,omitempty"`
	EstUSDLow          *float64 `json:"est_usd_low,omitempty"`
	EstUSDHigh         *float64 `json:"est_usd_high,omitempty"`
	EstWallSecondsLow  *float64 `json:"est_wall_seconds_low,omitempty"`
	EstWallSecondsHigh *float64 `json:"est_wall_seconds_high,omitempty"`
}

// insufficientHistory is what the text forms print in place of a range
// the estimator cannot compute (§6.2 "Historical estimate ranges"); the
// JSON forms omit the range's two fields instead, for the shape object is
// closed at twelve fields.
const insufficientHistory = "insufficient_history"

// PlanShapeLine renders a shape as the compact `shape:` line the text
// surfaces print — `brigada status --plan` and the MCP status tool's text
// answer (§6.2 "Plan shape"): the `shape:` label, then the twelve fields
// as planShapeFields spells them.
func PlanShapeLine(s PlanShape) string { return "shape: " + planShapeFields(s) }

// planShapeFields is the one spelling of the twelve fields for text,
// shared by PlanShapeLine and the plan review's `Plan shape:` block
// (§6.2 "Plan shape"), so no two of them drift apart. They come in the
// design's order, each as `name value` and separated by `; `, none left
// out: the six counts as plain integers and, in the place of each low and
// high pair, its range as `low..high` — tokens as integers, dollars to
// the cent in the engine's dollar spelling and wall seconds as whole
// seconds — or insufficient_history where the range is unknown, as one
// set at only one end is. Render-only text: no behavior, gate or hold
// reads it.
func planShapeFields(s PlanShape) string {
	return fmt.Sprintf("tasks %d; critical_path %d; expected_work %d; expected_fix %d; expected_review %d; verification_runs %d; est_tokens %s; est_usd %s; est_wall_seconds %s",
		s.Tasks, s.CriticalPath, s.ExpectedWork, s.ExpectedFix, s.ExpectedReview, s.VerificationRuns,
		shapeIntRange(s.EstTokensLow, s.EstTokensHigh),
		shapeRealRange(s.EstUSDLow, s.EstUSDHigh, shapeUSD),
		shapeRealRange(s.EstWallSecondsLow, s.EstWallSecondsHigh, shapeSeconds))
}

// shapeIntRange is an integer estimate range as the shape line spells it:
// `low..high` when both ends are set, insufficient_history otherwise, for
// an estimate comes whole or not at all, never as one end.
func shapeIntRange(low, high *int64) string {
	if low == nil || high == nil {
		return insufficientHistory
	}
	return strconv.FormatInt(*low, 10) + ".." + strconv.FormatInt(*high, 10)
}

// shapeRealRange is shapeIntRange over a real range, each end as render
// spells it.
func shapeRealRange(low, high *float64, render func(float64) string) string {
	if low == nil || high == nil {
		return insufficientHistory
	}
	return render(*low) + ".." + render(*high)
}

// shapeUSD spells a dollar estimate to the cent, in the engine's dollar
// spelling (budgetUSD), so a float sum prints no artifact.
func shapeUSD(v float64) string { return budgetUSD(math.Round(v*100) / 100) }

// shapeSeconds spells a wall-time estimate in whole seconds.
func shapeSeconds(v float64) string { return strconv.FormatInt(int64(math.Round(v)), 10) }

// planShapeScope is one of the shape's two named scopes (§6.2).
type planShapeScope string

const (
	// planShapeKept is the set of tasks approval_max_tasks counts, the
	// whole proposed plan: done, failed and retired tasks stay in, so
	// completion never masks growth. The envelope compares it, and the
	// plan review and approval show it.
	planShapeKept planShapeScope = "kept"
	// planShapeRemaining is the tasks whose state is not done, cancelled
	// or retired: the status remaining-work display alone, never an
	// envelope comparison.
	planShapeRemaining planShapeScope = "remaining"
)

// planKeptTasksWhere selects a plan's kept tasks (§6.2, §6.3): the rows
// approval_max_tasks counts — nothing cancelled, so a done, failed or
// retired task stays in. planTaskCountTx counts these rows and
// planShapeTx reads them through the one predicate, so the count and the
// kept shape cannot drift apart.
const planKeptTasksWhere = "plan_id = ? AND state <> ?"

// planRemainingTasksWhere selects a plan's remaining tasks (§6.2): every
// state but done, cancelled and retired.
const planRemainingTasksWhere = "plan_id = ? AND state NOT IN (?, ?, ?)"

// where is the scope's filter over tasks, with its arguments for a plan.
// A scope outside the two names is an error, never a silent default.
func (s planShapeScope) where(plan int64) (string, []any, error) {
	switch s {
	case planShapeKept:
		return planKeptTasksWhere, []any{plan, taskCancelled}, nil
	case planShapeRemaining:
		return planRemainingTasksWhere, []any{plan, taskDone, taskCancelled, taskRetired}, nil
	}
	return "", nil, fmt.Errorf("unknown plan shape scope %q", string(s))
}

// planShapeTask is one task row the shape reads: what planShapeOf reads
// — the id, the class, the dependencies by id and the caps override —
// and, beside them, the effective tier, the wait_landed barrier and the
// state, which the estimate and growth computations read over the same
// rows.
type planShapeTask struct {
	ID     int64
	Class  string
	DepIDs []int64
	Caps   map[string]int
	// EffectiveTier is the tier the task runs at after any escalation
	// (tasks.effective_tier).
	EffectiveTier string
	WaitLanded    bool
	State         string
}

// planShapeTasksTx reads a plan's task rows once, in a scope, in id
// order, with the plan's edges: a task's DepIDs are its dependencies as
// stored, a dependency outside the scope's rows included — planShapeOf
// lets such a one not lengthen the critical path. A read: it writes
// nothing.
func planShapeTasksTx(tx *sql.Tx, plan int64, scope planShapeScope) ([]planShapeTask, error) {
	where, args, err := scope.where(plan)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT id, class, COALESCE(caps, ''), effective_tier, wait_landed, state FROM tasks WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, fmt.Errorf("read the %s tasks of plan %d: %w", scope, plan, err)
	}
	var tasks []planShapeTask
	idx := map[int64]int{}
	for rows.Next() {
		var t planShapeTask
		var rawCaps string
		if err := rows.Scan(&t.ID, &t.Class, &rawCaps, &t.EffectiveTier, &t.WaitLanded, &t.State); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the %s tasks of plan %d: %w", scope, plan, err)
		}
		t.Caps = parseTaskCaps(rawCaps)
		idx[t.ID] = len(tasks)
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read the %s tasks of plan %d: %w", scope, plan, err)
	}
	rows.Close()
	edges, err := tx.Query("SELECT task_id, depends_on_task_id FROM task_deps WHERE plan_id = ? ORDER BY task_id, depends_on_task_id", plan)
	if err != nil {
		return nil, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
	}
	defer edges.Close()
	for edges.Next() {
		var owner, dep int64
		if err := edges.Scan(&owner, &dep); err != nil {
			return nil, fmt.Errorf("read the dependencies of plan %d: %w", plan, err)
		}
		if i, ok := idx[owner]; ok {
			tasks[i].DepIDs = append(tasks[i].DepIDs, dep)
		}
	}
	return tasks, edges.Err()
}

// planShapeTx computes a plan's shape in a scope (§6.2 "Plan shape"),
// for every surface that shows one: the scope's task rows and edges read
// once, then planShapeOfTasks over them. A dependency outside the scope's
// rows does not lengthen the critical path. It writes no row and never
// stops, starts, restarts or refuses anything.
func (e *Engine) planShapeTx(tx *sql.Tx, plan int64, scope planShapeScope) (PlanShape, error) {
	tasks, err := planShapeTasksTx(tx, plan, scope)
	if err != nil {
		return PlanShape{}, err
	}
	return e.planShapeOfTasks(tx, plan, tasks)
}

// planShapeOfTasks is the one computation of the shape (§6.2 "Plan
// shape") over a scope's task rows: the six structural fields from
// planShapeOf — the engine's round caps under a task's own — and the six
// estimate ranges from the historical estimator over the same rows (§6.2
// "Historical estimate ranges"), each nil while unknown. Stored rows and
// an amendment's projected rows (plangrowth.go) take the same path.
func (e *Engine) planShapeOfTasks(tx *sql.Tx, plan int64, tasks []planShapeTask) (PlanShape, error) {
	// planShapeOf (§6.2) reads the rows as the review's own view carries
	// them — the shape's fields alone — under the engine's round caps.
	view := planReviewPlanView{ID: plan, RoundCaps: e.cfg.RoundCaps}
	for _, t := range tasks {
		view.Tasks = append(view.Tasks, planReviewTaskView{ID: t.ID, Class: t.Class, DepIDs: t.DepIDs, Caps: t.Caps, WaitLanded: t.WaitLanded})
	}
	s := planShapeOf(view)
	est, err := planEstimateTx(tx, plan, tasks)
	if err != nil {
		return PlanShape{}, err
	}
	return PlanShape{
		Tasks:              s.tasks,
		CriticalPath:       s.critical,
		ExpectedWork:       s.worker,
		ExpectedFix:        s.fix,
		ExpectedReview:     s.review,
		VerificationRuns:   s.verify,
		EstTokensLow:       est.tokensLow,
		EstTokensHigh:      est.tokensHigh,
		EstUSDLow:          est.usdLow,
		EstUSDHigh:         est.usdHigh,
		EstWallSecondsLow:  est.wallLow,
		EstWallSecondsHigh: est.wallHigh,
	}, nil
}

// approvedShape is a plan's approved-shape baseline (§6.3 "Kept shape and
// amendment growth"), stored as JSON in plans.approved_shape_json: five
// fields of a kept shape under their PlanShape names. An estimate that is
// unknown is nil, so absent from the JSON and never zero. The baseline is
// store-only: the plan file never carries it.
type approvedShape struct {
	Tasks              int      `json:"tasks"`
	VerificationRuns   int      `json:"verification_runs"`
	EstTokensHigh      *int64   `json:"est_tokens_high,omitempty"`
	EstUSDHigh         *float64 `json:"est_usd_high,omitempty"`
	EstWallSecondsHigh *float64 `json:"est_wall_seconds_high,omitempty"`
}

// approvedShapeOf takes the baseline's five fields from a shape.
func approvedShapeOf(s PlanShape) approvedShape {
	return approvedShape{
		Tasks:              s.Tasks,
		VerificationRuns:   s.VerificationRuns,
		EstTokensHigh:      s.EstTokensHigh,
		EstUSDHigh:         s.EstUSDHigh,
		EstWallSecondsHigh: s.EstWallSecondsHigh,
	}
}

// readApprovedShapeTx reads a plan's stored baseline, nil when the plan
// has none: a missing baseline is never a zero one.
func readApprovedShapeTx(tx *sql.Tx, plan int64) (*approvedShape, error) {
	var raw sql.NullString
	if err := tx.QueryRow("SELECT approved_shape_json FROM plans WHERE id = ?", plan).Scan(&raw); err != nil {
		return nil, fmt.Errorf("read the approved shape of plan %d: %w", plan, err)
	}
	if !raw.Valid {
		return nil, nil
	}
	var s approvedShape
	if err := json.Unmarshal([]byte(raw.String), &s); err != nil {
		return nil, fmt.Errorf("parse the approved shape of plan %d: %w", plan, err)
	}
	return &s, nil
}

// writeApprovedShapeTx stores the plan's current kept shape as its
// baseline, over any it has. Called directly it is the one reset, the
// user's release of rule-held tasks (releasePlanHoldsTx); every other
// writer goes through initApprovedShapeTx.
func (e *Engine) writeApprovedShapeTx(tx *sql.Tx, plan int64) error {
	kept, err := e.planShapeTx(tx, plan, planShapeKept)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(approvedShapeOf(kept))
	if err != nil {
		return fmt.Errorf("render the approved shape of plan %d: %w", plan, err)
	}
	if _, err := tx.Exec("UPDATE plans SET approved_shape_json = ? WHERE id = ?", string(raw), plan); err != nil {
		return fmt.Errorf("store the approved shape of plan %d: %w", plan, err)
	}
	return nil
}

// initApprovedShapeTx stores the plan's current kept shape as its baseline
// only while the plan is active and has none; otherwise it writes nothing.
func (e *Engine) initApprovedShapeTx(tx *sql.Tx, plan int64) error {
	var state string
	if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", plan).Scan(&state); err != nil {
		return fmt.Errorf("read the state of plan %d: %w", plan, err)
	}
	if state != "active" {
		return nil
	}
	stored, err := readApprovedShapeTx(tx, plan)
	if err != nil || stored != nil {
		return err
	}
	return e.writeApprovedShapeTx(tx, plan)
}
