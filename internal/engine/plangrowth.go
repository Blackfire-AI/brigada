package engine

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// The amendment-growth rule (§6.3 "Kept shape and amendment growth"): a
// plan_amend of a plan that has an approved-shape baseline holds the tasks
// it adds when a dimension of the kept shape grows past the allowance
// amendment_growth_max_pct gives. growthHoldEval is the pure rule, over
// the baseline, the current post-amendment kept shape, the amendment's
// added count and the setting; the two application paths — the unreviewed
// amendment's judgeRulesTx and the review's verdict release,
// planReviewAppliedTx — read the inputs through growthHoldOverTx and join
// the hold's reason to the added tasks' others. Only added tasks are
// held: the hold follows the approval_max_tasks amendment hold exactly.
// The same evaluation, growthExceeded, fills the growth summary the
// plan_amend result and the plan review's input carry (§6.3 "Summaries
// and invariants").

// growthHoldPrefix opens every growth hold reason and no other hold's: the
// setting's key and one space. The opening is words for the reader, never
// a classifier: a hold is classified by its kind (approval_stop.go).
const growthHoldPrefix = "amendment_growth_max_pct "

// growthLimit is the deterministic integer limit of one dimension: the
// base plus its percent of allowance, the division flooring and no
// floating point. Base 1 at 50 gives 1, base 4 at 50 gives 6 and base 0
// gives 0, so any added task exceeds a baseline of none.
func growthLimit(base int64, pct int) int64 {
	return base + (base*int64(pct))/100
}

// growthDim is one dimension of the rule over the kept shape: the word the
// reason spells it by, the current value and the limit the baseline's own
// value allows.
type growthDim struct {
	word           string
	current, limit int64
}

// exceeds reports whether the dimension's current value is above its limit.
func (d growthDim) exceeds() bool { return d.current > d.limit }

// growthDimNames spells each dimension's word as the Plan shape field it
// compares, the name the growth summary lists the dimension by (§6.3
// "Summaries and invariants"): tasks, verification_runs, est_tokens_high.
var growthDimNames = map[string]string{"task": "tasks", "run": "verification_runs", "tokens": "est_tokens_high"}

// growthHoldReason words the growth hold (§6.3) over the dimensions a
// baseline exceeded, in the rule's order: the prefix, then one entry per
// dimension, `<word> <current>/<limit>`, joined by one space — for example
// `amendment_growth_max_pct task 6/5 run 4/3 tokens 1200/1000`. It does
// not truncate while building: over signed 64-bit values with all three
// dimensions exceeded it runs to exactly 160 bytes, which the needs-you
// line's render cut (needsYouReasonLimit) leaves whole.
func growthHoldReason(dims ...growthDim) string {
	entries := make([]string, len(dims))
	for i, d := range dims {
		entries[i] = fmt.Sprintf("%s %d/%d", d.word, d.current, d.limit)
	}
	return growthHoldPrefix + strings.Join(entries, " ")
}

// growthExceeded is the rule's one evaluation (§6.3 "The growth rule"):
// over a plan's approved-shape baseline, the current post-amendment kept
// shape, the amendment's added count and the project's
// amendment_growth_max_pct, the dimensions whose current value is above
// the limit its own baseline value allows, in the rule's order — tasks,
// verification_runs, then est_tokens_high — and none when the rule does
// not apply: without a baseline or with the setting off. tasks and
// verification_runs are compared whenever it applies; est_tokens_high only
// when the amendment adds a task and both estimates are known, for an
// unknown estimate is never zero. growthHoldEval holds by what it returns
// and growthSummaryOf summarizes it, so a hold and a summary never
// disagree.
func growthExceeded(base *approvedShape, current PlanShape, added, pct int) []growthDim {
	if base == nil || pct <= 0 {
		return nil
	}
	var exceeded []growthDim
	for _, d := range []growthDim{
		{"task", int64(current.Tasks), growthLimit(int64(base.Tasks), pct)},
		{"run", int64(current.VerificationRuns), growthLimit(int64(base.VerificationRuns), pct)},
	} {
		if d.exceeds() {
			exceeded = append(exceeded, d)
		}
	}
	if added > 0 && base.EstTokensHigh != nil && current.EstTokensHigh != nil {
		if tokens := (growthDim{"tokens", *current.EstTokensHigh, growthLimit(*base.EstTokensHigh, pct)}); tokens.exceeds() {
			exceeded = append(exceeded, tokens)
		}
	}
	return exceeded
}

// growthHoldEval is the pure growth rule (§6.3 "The growth rule"): over a
// plan's approved-shape baseline, the current post-amendment kept shape,
// the amendment's added count and the project's amendment_growth_max_pct.
// It applies only to a plan that has a baseline with the setting on; a
// missing baseline or a percent that is not positive holds nothing. Each
// dimension compares its current value with the limit its own baseline
// value allows: tasks and verification_runs always, est_tokens_high only
// when the amendment adds a task and both estimates are known, for an
// unknown estimate is never zero. A dimension exceeds when its current
// value is above its limit. ok is true when one does: ask is then exactly
// holdAsk{kind: holdAmendGrowth} and reason growthHoldReason's output.
func growthHoldEval(base *approvedShape, current PlanShape, added, pct int) (ask holdAsk, reason string, ok bool) {
	exceeded := growthExceeded(base, current, added, pct)
	if len(exceeded) == 0 {
		return holdAsk{}, "", false
	}
	return holdAsk{kind: holdAmendGrowth}, growthHoldReason(exceeded...), true
}

// GrowthSummary is the compact growth object (§6.3 "Summaries and
// invariants") of an amendment: the plan_amend result's growth, and the
// growth fields the plan review's input carries for the amendment's round.
// Exactly three fields.
type GrowthSummary struct {
	// Baseline is the plan's approved shape, the kept shape it was
	// activated with, and null when the plan has none — one that was never
	// active. An estimate the baseline never knew is left out, as stored.
	Baseline *approvedShape `json:"baseline"`
	// Current is the projected post-amendment kept shape's five fields,
	// filled with or without a baseline.
	Current approvedShape `json:"current"`
	// Exceeded names, in the rule's order, the dimensions over their
	// limits: tasks, verification_runs, est_tokens_high. An empty list —
	// never null — with no baseline, whenever the setting is off, for an
	// amendment that adds no task and when no evaluated dimension exceeds.
	Exceeded []string `json:"exceeded"`
}

// growthSummaryOf is the growth summary of one evaluation of the rule, the
// one growthHoldEval holds by: the plan's baseline, the current kept shape
// — projected or as the rows stand — the amendment's added count and the
// setting. exceeded lists what growthExceeded finds, by the Plan shape
// field each dimension compares, so a hold and the summary never disagree;
// as growthHoldOverTx holds nothing without a baseline, with the setting
// off or for an amendment adding no task, the summary then lists nothing.
func growthSummaryOf(base *approvedShape, current PlanShape, added, pct int) GrowthSummary {
	g := GrowthSummary{Current: approvedShapeOf(current), Exceeded: []string{}}
	if base == nil {
		return g
	}
	stored := *base
	g.Baseline = &stored
	if pct <= 0 || added == 0 {
		return g
	}
	for _, d := range growthExceeded(base, current, added, pct) {
		g.Exceeded = append(g.Exceeded, growthDimNames[d.word])
	}
	return g
}

// planGrowthSummaryTx is the growth summary of a plan as its rows stand,
// for the plan review's input over an amendment's round (§6.3 "Summaries
// and invariants"): the stored baseline against the kept shape, over the
// tasks the plan's standing round marks as added — the inputs the
// verdict's release evaluates its hold over (planReviewAppliedTx), so the
// input and that hold never disagree.
func (e *Engine) planGrowthSummaryTx(tx *sql.Tx, plan int64, settings approvalSettings) (GrowthSummary, error) {
	base, err := readApprovedShapeTx(tx, plan)
	if err != nil {
		return GrowthSummary{}, err
	}
	current, err := e.planShapeTx(tx, plan, planShapeKept)
	if err != nil {
		return GrowthSummary{}, err
	}
	added, err := amendAddedCountTx(tx, plan)
	if err != nil {
		return GrowthSummary{}, err
	}
	return growthSummaryOf(base, current, added, settings.AmendmentGrowthMaxPct), nil
}

// growthHoldOverTx runs growthHoldEval with the current kept shape read by
// shape, in the transaction. The rule cannot apply without a baseline,
// with the setting off, or to an amendment that added no task — which has
// nothing the growth hold can hold — and then nothing is read: reason is
// "" and ok false.
func growthHoldOverTx(base *approvedShape, added, pct int, shape func() (PlanShape, error)) (reason string, ok bool, err error) {
	if base == nil || pct <= 0 || added == 0 {
		return "", false, nil
	}
	current, err := shape()
	if err != nil {
		return "", false, err
	}
	_, reason, ok = growthHoldEval(base, current, added, pct)
	return reason, ok, nil
}

// growthHoldTx is the rule where the unreviewed amendment is judged (§6.3
// "The two application paths"): the plan's stored baseline against the
// kept shape the amendment leaves, which the rules read off the node list
// before anything is written, over the amendment's own additions.
func (s *amendPlanState) growthHoldTx() (reason string, ok bool, err error) {
	base, err := readApprovedShapeTx(s.tx, s.plan)
	if err != nil {
		return "", false, err
	}
	return growthHoldOverTx(base, len(s.am.Add), s.settings.AmendmentGrowthMaxPct, s.keptShapeTx)
}

// keptShapeTx computes the kept shape the amendment leaves (§6.3), as
// planShapeTx reads it from the rows once they are written: the plan's
// tasks the amendment keeps — as they stand, or as the amendment retiers
// them, their caps merged and their effective tier changed as writeTasksTx
// stores both — and the ones it adds, with the edges the amendment leaves.
// A dependency on a task the amendment cancels is outside the kept set and
// does not lengthen the critical path, as in planShapeOf.
func (s *amendPlanState) keptShapeTx() (PlanShape, error) {
	// A node's id in the projection is its index plus one: unique over the
	// kept and the cancelled alike, so an edge to an added task, which has
	// no row id yet, is the graph's edge.
	tasks := make([]planShapeTask, 0, len(s.nodes))
	for i, n := range s.nodes {
		if n.state == taskCancelled {
			continue
		}
		t := planShapeTask{ID: int64(i + 1), Class: n.class, Caps: parseTaskCaps(n.capsJSON), EffectiveTier: n.effectiveTier, WaitLanded: n.waitLanded, State: n.state}
		t.DepIDs = make([]int64, len(n.deps))
		for k, d := range n.deps {
			t.DepIDs[k] = int64(d + 1)
		}
		if i >= s.existing {
			// An added task carries what the amendment gives it, its tier
			// its effective one from the start.
			add := s.am.Add[i-s.existing]
			t.Caps, t.EffectiveTier, t.WaitLanded = add.Caps, taskTier(add.Tier), add.WaitLanded
		} else if k := slices.Index(s.retiered, i); k >= 0 {
			// A retier leaves a kept task its new effective tier when it
			// names one, and its override merged key by key over the
			// recorded caps when it names any.
			rt := s.am.Retier[k]
			if rt.Tier != "" {
				t.EffectiveTier = rt.Tier
			}
			if len(rt.Caps) > 0 {
				t.Caps = parseTaskCaps(mergeTaskCaps(n.capsJSON, rt.Caps))
			}
		}
		tasks = append(tasks, t)
	}
	return s.e.planShapeOfTasks(s.tx, s.plan, tasks)
}
