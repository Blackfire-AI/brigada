package engine

import (
	"database/sql"
	"fmt"
	"slices"
)

// The historical estimator (§6.2 "Historical estimate ranges"): the
// six est_* ranges of the plan shape. A deterministic, pure estimator
// over SQL-fetched per-task aggregates — a heuristic historical range,
// never a guarantee or a budget cap. It reads only input_tokens,
// output_tokens, cost_usd and wall_seconds, the four columns
// planActualsTx (planbudget.go) reads, so the estimates and the done
// report's spent: actuals measure the same columns while filtering the
// row set differently; cached_input_tokens, reasoning_tokens and
// session_cost_usd are never read. No process memory and no in-flight
// rows: nothing is kept between calls.

// minEstimateSamples is the minimum cohort size, counted within the
// recency cut: a candidate cohort with fewer qualifying tasks is no
// cohort.
const minEstimateSamples = 5

// estimateRecencyBound is K, the qualifying tasks a candidate cohort is
// cut to: the K with the greatest newest qualifying job id.
const estimateRecencyBound = 100

// The low and the high of a range are the p50 and the p85.
const (
	estimateLowPercent  = 50
	estimateHighPercent = 85
)

// taskAggregate is one task's row of the design's aggregate query: the
// sums over its counted work and fix jobs — done, failed or stalled,
// retry = 0, a positive wall time — on a task that is done, cancelled
// or retired. Tokens and USD are null when no counted job reported
// them: unknown, never zero. USDComplete says every counted job
// reported a cost, so USD is the task's whole spend. WallSeconds is
// positive, every counted job's being.
type taskAggregate struct {
	TaskID      int64
	Class       string
	Tier        string
	Tokens      sql.NullInt64
	WallSeconds float64
	USD         sql.NullFloat64
	USDComplete bool
}

// planEstimateAggSQL is the design's aggregate query, in both of its
// forms: %s takes the narrowed candidate's tier filter and nothing for
// the all-tiers one, and %d takes K. The token expression is
// planActualsTx's: a job that reported one counter alone still counts
// for it, whereas SUM(input_tokens + output_tokens) is null for such a
// job. The recency subquery keeps the K tasks with the greatest newest
// qualifying job id; job ids are unique, so no two tasks tie.
const planEstimateAggSQL = `SELECT j.task_id,
       t.class,
       t.effective_tier,
       SUM(CASE WHEN j.input_tokens IS NOT NULL OR j.output_tokens IS NOT NULL
           THEN COALESCE(j.input_tokens, 0) + COALESCE(j.output_tokens, 0) END) AS tokens,
       SUM(j.wall_seconds) AS wall_seconds,
       SUM(j.cost_usd) AS usd,
       COUNT(j.cost_usd) = COUNT(*) AS usd_complete
FROM jobs j
JOIN tasks t ON t.id = j.task_id
JOIN (
    SELECT j.task_id
    FROM jobs j
    JOIN tasks t ON t.id = j.task_id
    WHERE j.project_id = ?
      AND j.task_id IS NOT NULL
      AND j.kind IN ('work', 'fix')
      AND j.status IN ('done', 'failed', 'stalled')
      AND j.retry = 0
      AND j.wall_seconds IS NOT NULL AND j.wall_seconds > 0
      AND t.state IN ('done', 'cancelled', 'retired')
      AND t.class = ?
      %s
    GROUP BY j.task_id
    ORDER BY MAX(j.id) DESC
    LIMIT %d
) recent ON recent.task_id = j.task_id
WHERE j.kind IN ('work', 'fix')
  AND j.status IN ('done', 'failed', 'stalled')
  AND j.retry = 0
  AND j.wall_seconds IS NOT NULL AND j.wall_seconds > 0
GROUP BY j.task_id, t.class, t.effective_tier
ORDER BY MAX(j.id) DESC`

// planEstimateTierFilter is the narrowed candidate's tier filter, where
// the design's query carries its commented line.
const planEstimateTierFilter = "AND t.effective_tier = ?"

// planEstimateAggregatesTx runs the aggregate query for one candidate
// cohort of a project: the qualifying tasks of one class, newest first,
// cut to the K most recent — narrowed to tier's tasks when tier is set,
// over all tiers otherwise. A task with no counted job has no row. A
// read: it writes nothing.
func planEstimateAggregatesTx(tx *sql.Tx, project int64, class string, tier *string) ([]taskAggregate, error) {
	cut, filter, args := fmt.Sprintf("class %s over all tiers", class), "", []any{project, class}
	if tier != nil {
		cut, filter, args = fmt.Sprintf("class %s at tier %s", class, *tier), planEstimateTierFilter, []any{project, class, *tier}
	}
	rows, err := tx.Query(fmt.Sprintf(planEstimateAggSQL, filter, estimateRecencyBound), args...)
	if err != nil {
		return nil, fmt.Errorf("read the estimate aggregates of %s: %w", cut, err)
	}
	defer rows.Close()
	var aggs []taskAggregate
	for rows.Next() {
		var a taskAggregate
		var complete int
		if err := rows.Scan(&a.TaskID, &a.Class, &a.Tier, &a.Tokens, &a.WallSeconds, &a.USD, &complete); err != nil {
			return nil, fmt.Errorf("read the estimate aggregates of %s: %w", cut, err)
		}
		a.USDComplete = complete == 1
		aggs = append(aggs, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the estimate aggregates of %s: %w", cut, err)
	}
	return aggs, nil
}

// planEstimate is a cohort's ranges, and a scope's sums: the low and
// the high of each metric, each nil where it is unknown — left out of
// the shape's JSON, never zero.
type planEstimate struct {
	tokensLow, tokensHigh *int64
	usdLow, usdHigh       *float64
	wallLow, wallHigh     *float64
}

// percentile is a sorted sample's value at a whole percent by nearest
// rank: the 1-indexed rank ceil(p*N), in integers, so no floating point
// rounds a rank.
func percentile[T int64 | float64](sorted []T, percent int) T {
	return sorted[(percent*len(sorted)+99)/100-1]
}

// rangeOf is a sorted sample's low and high: its values at the low and
// the high percent.
func rangeOf[T int64 | float64](sorted []T) (*T, *T) {
	low, high := percentile(sorted, estimateLowPercent), percentile(sorted, estimateHighPercent)
	return &low, &high
}

// estimateRanges is the pure estimator over one candidate cohort's
// aggregates, in whatever order: no cohort, and false, under
// minEstimateSamples qualifying tasks; else its ranges. The wall range
// is over every qualifying task; the token range over the tasks whose
// token sum is non-null, however many — an all-null task is never a
// zero and never a sample — and nil when there is none; the USD range
// only when at least minEstimateSamples tasks have every cost
// reported, for a null cost is never $0. The same aggregates always
// give the same ranges: it reads no clock, no process state and no
// in-flight row.
func estimateRanges(aggs []taskAggregate) (planEstimate, bool) {
	if len(aggs) < minEstimateSamples {
		return planEstimate{}, false
	}
	wall := make([]float64, 0, len(aggs))
	tokens := make([]int64, 0, len(aggs))
	usd := make([]float64, 0, len(aggs))
	for _, a := range aggs {
		wall = append(wall, a.WallSeconds)
		if a.Tokens.Valid {
			tokens = append(tokens, a.Tokens.Int64)
		}
		if a.USDComplete {
			usd = append(usd, a.USD.Float64)
		}
	}
	var e planEstimate
	slices.Sort(wall)
	e.wallLow, e.wallHigh = rangeOf(wall)
	if len(tokens) > 0 {
		slices.Sort(tokens)
		e.tokensLow, e.tokensHigh = rangeOf(tokens)
	}
	if len(usd) >= minEstimateSamples {
		slices.Sort(usd)
		e.usdLow, e.usdHigh = rangeOf(usd)
	}
	return e, true
}

// estimateCohortKey is a task's cohort key (§6.2 "Cohort narrowing"):
// its class at its own stored effective tier, the tier its narrowed
// candidate filters on.
type estimateCohortKey struct {
	class string
	tier  string
}

// estimateCandidate is one candidate cut's outcome: its ranges, and
// whether it is a cohort at all.
type estimateCandidate struct {
	ranges planEstimate
	ok     bool
}

// planEstimateTx sums the six est_* ranges over a scope's tasks (§6.2
// "Combining with the plan"), for planShapeTx's kept and remaining
// scopes alike. A task takes the range of its own cohort: the narrowed
// candidate's ranges when its cut holds minEstimateSamples qualifying
// tasks, else its class's all-tiers ones when that cut holds them, else
// no cohort. One narrowed query per distinct cohort, and one all-tiers
// query per class at most, run only once one of its cohorts needs it;
// nothing is cached across calls. The sums take each task's p50 and p85
// directly, never multiplied by an invocation count, and a done task is
// estimated like any other, never from its own actual. Whole-or-nothing:
// a task without a cohort leaves the four token and wall fields nil, a
// cohort without a token range the two token fields nil alone, a cohort
// without a USD range the two USD fields nil alone — and a task without
// a cohort has no USD range either. A scope with no task has every
// field at 0, the known sum of no tasks. A read: it writes nothing, and
// a query error is returned, never turned into an unknown.
func planEstimateTx(tx *sql.Tx, plan int64, tasks []planShapeTask) (planEstimate, error) {
	cohorts := map[estimateCohortKey]planEstimate{}
	if len(tasks) > 0 {
		project, err := PlanProjectIDTx(tx, plan)
		if err != nil {
			return planEstimate{}, fmt.Errorf("read the project of plan %d: %w", plan, err)
		}
		// The all-tiers candidates read so far, a class at a time.
		allTiers := map[string]*estimateCandidate{}
		for _, t := range tasks {
			key := estimateCohortKey{t.Class, t.EffectiveTier}
			if _, done := cohorts[key]; done {
				continue
			}
			tier := t.EffectiveTier
			narrowed, err := planEstimateAggregatesTx(tx, project, t.Class, &tier)
			if err != nil {
				return planEstimate{}, err
			}
			if r, ok := estimateRanges(narrowed); ok {
				cohorts[key] = r
				continue
			}
			over := allTiers[t.Class]
			if over == nil {
				aggs, err := planEstimateAggregatesTx(tx, project, t.Class, nil)
				if err != nil {
					return planEstimate{}, err
				}
				r, ok := estimateRanges(aggs)
				over = &estimateCandidate{ranges: r, ok: ok}
				allTiers[t.Class] = over
			}
			if over.ok {
				cohorts[key] = over.ranges
			}
		}
	}
	return sumEstimates(tasks, cohorts), nil
}

// sumEstimates sums each task's cohort ranges over a scope's tasks,
// whole-or-nothing: a task whose cohort key is missing from cohorts has
// no cohort, so no range for any metric.
func sumEstimates(tasks []planShapeTask, cohorts map[estimateCohortKey]planEstimate) planEstimate {
	var (
		tokensLow, tokensHigh int64
		usdLow, usdHigh       float64
		wallLow, wallHigh     float64
		cohorted              = true
		tokensKnown, usdKnown = true, true
	)
	for _, t := range tasks {
		c, ok := cohorts[estimateCohortKey{t.Class, t.EffectiveTier}]
		if !ok {
			cohorted, tokensKnown, usdKnown = false, false, false
			continue
		}
		wallLow, wallHigh = wallLow+*c.wallLow, wallHigh+*c.wallHigh
		if c.tokensLow == nil {
			tokensKnown = false
		} else {
			tokensLow, tokensHigh = tokensLow+*c.tokensLow, tokensHigh+*c.tokensHigh
		}
		if c.usdLow == nil {
			usdKnown = false
		} else {
			usdLow, usdHigh = usdLow+*c.usdLow, usdHigh+*c.usdHigh
		}
	}
	var e planEstimate
	if !cohorted {
		return e
	}
	e.wallLow, e.wallHigh = &wallLow, &wallHigh
	if tokensKnown {
		e.tokensLow, e.tokensHigh = &tokensLow, &tokensHigh
	}
	if usdKnown {
		e.usdLow, e.usdHigh = &usdLow, &usdHigh
	}
	return e
}
