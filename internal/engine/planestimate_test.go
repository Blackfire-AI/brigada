package engine

import (
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

// The historical estimator (§6.2 "Historical estimate ranges"): the
// aggregate query's counted rows and recency cut, and the pure
// estimator's ranges. The plan's sums under it are in planshape_test.go.

// cohortFixture is seeded history for the estimator's tests: one done
// plan of the fixture's project, never worked, holding finished tasks
// and their jobs, seeded row by row as the cohort query reads them.
type cohortFixture struct {
	e    *env
	plan int64
	jobs int
}

func newCohortFixture(e *env) *cohortFixture {
	e.t.Helper()
	return &cohortFixture{e: e, plan: e.int(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
		VALUES (?, 'history', 'done', ?, ?) RETURNING id`, e.project, seedTS, seedTS)}
}

// task seeds one task of a class at an effective tier, in a state.
func (f *cohortFixture) task(class, tier, state string) int64 {
	f.e.t.Helper()
	return f.e.int(`INSERT INTO tasks (plan_id, title, spec, class, state, base_ref, caps, effective_tier, created_at, updated_at)
		VALUES (?, 'history', 'the spec', ?, ?, 'main', '{}', ?, ?, ?) RETURNING id`, f.plan, class, state, tier, seedTS, seedTS)
}

// jobUsage is one seeded job's usage; a nil counter is NULL.
type jobUsage struct {
	in, out   *int64
	usd, wall *float64
}

// job seeds one job of a task, of a kind, in a status and with the
// retry mark named — what the cohort query filters — carrying usage.
func (f *cohortFixture) job(task int64, kind Kind, status string, retry int, u jobUsage) int64 {
	f.e.t.Helper()
	f.jobs++
	return f.e.int(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, retry, input_tokens, output_tokens, cost_usd, wall_seconds, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'fresh', 'the prompt', ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		f.e.project, task, kind, fmt.Sprintf("history:%d:%d", task, f.jobs), status, retry, u.in, u.out, u.usd, u.wall, seedTS, seedTS)
}

// finished seeds a done task with one counted work job — done, retry 0,
// a positive wall time — carrying usage.
func (f *cohortFixture) finished(class, tier string, u jobUsage) int64 {
	f.e.t.Helper()
	id := f.task(class, tier, taskDone)
	f.job(id, KindWork, statusDone, 0, u)
	return id
}

// cohort seeds n finished tasks of a class at a tier, one counted job
// each, the i-th's usage from usage(i), oldest first.
func (f *cohortFixture) cohort(class, tier string, n int, usage func(i int) jobUsage) []int64 {
	f.e.t.Helper()
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = f.finished(class, tier, usage(i))
	}
	return ids
}

// ladderUsage is the usage of the i-th task of a ladder cohort, the
// (i+1)-fold of a step: tokens, wall seconds and dollars each rising by
// their step, so a cohort's p50 and p85 read off its size. The dollars
// are multiples of 0.25, exact in binary, so sums render plainly.
func ladderUsage(tokens, seconds int64, dollars float64) func(i int) jobUsage {
	return func(i int) jobUsage {
		n := i + 1
		return jobUsage{in: int64Ptr(tokens * int64(n)), wall: float64Ptr(float64(seconds * int64(n))), usd: float64Ptr(dollars * float64(n))}
	}
}

// ladderRanges is what the design's rule gives for a ladder cohort of n
// tasks seeded with usage: each metric's value at the 1-indexed rank
// ceil(p*N), the rank found as the least one whose hundredth passes
// p*N — the rule restated, apart from the code's formula.
func ladderRanges(n int, usage func(int) jobUsage) planEstimate {
	at := func(p int) int {
		r := 1
		for 100*r < p*n {
			r++
		}
		return r
	}
	low, high := usage(at(50)-1), usage(at(85)-1)
	return planEstimate{
		tokensLow: low.in, tokensHigh: high.in,
		wallLow: low.wall, wallHigh: high.wall,
		usdLow: low.usd, usdHigh: high.usd,
	}
}

// theLadder is the default ladder cohort's usage: 100 tokens, 60 wall
// seconds and 0.25 dollars apart.
func theLadder(i int) jobUsage { return ladderUsage(100, 60, 0.25)(i) }

// nullInt64 and nullFloat64 are reported values.
func nullInt64(v int64) sql.NullInt64       { return sql.NullInt64{Int64: v, Valid: true} }
func nullFloat64(v float64) sql.NullFloat64 { return sql.NullFloat64{Float64: v, Valid: true} }

// aggregatesOf reads a project's candidate cohort, the class's
// qualifying tasks over all tiers or narrowed to tier's.
func aggregatesOf(t *testing.T, e *env, class string, tier *string) []taskAggregate {
	t.Helper()
	var got []taskAggregate
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		got, err = planEstimateAggregatesTx(tx, e.project, class, tier)
		return err
	}); err != nil {
		t.Fatalf("read the aggregates of class %s: %v", class, err)
	}
	return got
}

// TestPlanEstimateNearestRank (§6.2 "Recency, sample bound and
// percentiles"): the low and the high are the p50 and the p85 by nearest
// rank, the 1-indexed rank ceil(p*N) — for N of 5 the third and the
// fifth value, for N of 6 the third and the sixth — over odd and even
// sizes alike, for the integer and the real sample; and the integer rank
// is ceil(p*N) for every N up to thrice K.
func TestPlanEstimateNearestRank(t *testing.T) {
	for _, c := range []struct{ n, low, high int }{
		{1, 1, 1}, {2, 1, 2}, {4, 2, 4}, {5, 3, 5}, {6, 3, 6}, {7, 4, 6}, {8, 4, 7},
		{20, 10, 17}, {100, 50, 85}, {101, 51, 86},
	} {
		ints := make([]int64, c.n)
		reals := make([]float64, c.n)
		for i := range ints {
			ints[i], reals[i] = int64(i+1), float64(i+1)
		}
		if got := percentile(ints, estimateLowPercent); got != int64(c.low) {
			t.Errorf("p50 of %d values = %d, want the value at index %d", c.n, got, c.low)
		}
		if got := percentile(ints, estimateHighPercent); got != int64(c.high) {
			t.Errorf("p85 of %d values = %d, want the value at index %d", c.n, got, c.high)
		}
		if got := percentile(reals, estimateLowPercent); got != float64(c.low) {
			t.Errorf("p50 of %d real values = %v, want the value at index %d", c.n, got, c.low)
		}
		if got := percentile(reals, estimateHighPercent); got != float64(c.high) {
			t.Errorf("p85 of %d real values = %v, want the value at index %d", c.n, got, c.high)
		}
	}
	for n := 1; n <= 3*estimateRecencyBound; n++ {
		sorted := make([]int64, n)
		for i := range sorted {
			sorted[i] = int64(i + 1)
		}
		for _, p := range []int{estimateLowPercent, estimateHighPercent} {
			rank := 1
			for 100*rank < p*n {
				rank++
			}
			if got := percentile(sorted, p); got != int64(rank) {
				t.Fatalf("the rank of p%d over %d values = %d, want ceil(%d*%d/100) = %d", p, n, got, p, n, rank)
			}
		}
	}
}

// ladderAggregates is a ladder cohort of n tasks as the query yields
// their aggregates, every task reporting all three counters.
func ladderAggregates(n int) []taskAggregate {
	aggs := make([]taskAggregate, n)
	for i := range aggs {
		u := theLadder(i)
		aggs[i] = taskAggregate{
			TaskID: int64(i + 1), Tokens: nullInt64(*u.in), WallSeconds: *u.wall,
			USD: nullFloat64(*u.usd), USDComplete: true,
		}
	}
	return aggs
}

// TestPlanEstimateRanges (§6.2 "Recency, sample bound and percentiles"
// and the USD paragraph): the pure estimator over one cohort's
// aggregates — the wall range over every qualifying task, the token
// range over the tasks with a token sum however many, the USD range only
// over five complete tasks — and no cohort under five; the same
// aggregates give the same ranges.
func TestPlanEstimateRanges(t *testing.T) {
	five := planEstimate{
		tokensLow: int64Ptr(300), tokensHigh: int64Ptr(500),
		wallLow: float64Ptr(180), wallHigh: float64Ptr(300),
		usdLow: float64Ptr(0.75), usdHigh: float64Ptr(1.25),
	}
	t.Run("a cohort of five and of six", func(t *testing.T) {
		if got, ok := estimateRanges(ladderAggregates(5)); !ok || !reflect.DeepEqual(got, five) {
			t.Errorf("ranges of five = %+v (%t), want %+v", got, ok, five)
		}
		six := planEstimate{
			tokensLow: int64Ptr(300), tokensHigh: int64Ptr(600),
			wallLow: float64Ptr(180), wallHigh: float64Ptr(360),
			usdLow: float64Ptr(0.75), usdHigh: float64Ptr(1.5),
		}
		if got, ok := estimateRanges(ladderAggregates(6)); !ok || !reflect.DeepEqual(got, six) {
			t.Errorf("ranges of six = %+v (%t), want %+v", got, ok, six)
		}
	})
	t.Run("under five is no cohort", func(t *testing.T) {
		for n := 0; n < minEstimateSamples; n++ {
			if got, ok := estimateRanges(ladderAggregates(n)); ok || got != (planEstimate{}) {
				t.Errorf("ranges of %d = %+v (%t), want no cohort", n, got, ok)
			}
		}
	})
	t.Run("the token sample is the tasks with a token sum", func(t *testing.T) {
		// One task of five reports tokens: both ends are its sum.
		aggs := ladderAggregates(5)
		for i := range aggs {
			if i != 2 {
				aggs[i].Tokens = sql.NullInt64{}
			} else {
				aggs[i].Tokens = nullInt64(999)
			}
		}
		want := five
		want.tokensLow, want.tokensHigh = int64Ptr(999), int64Ptr(999)
		if got, ok := estimateRanges(aggs); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("ranges with one token task = %+v (%t), want %+v", got, ok, want)
		}
		// No task reports a token: an all-null task is never a zero and
		// never a sample, so the token range is unknown while the wall
		// time and the dollars stay.
		for i := range aggs {
			aggs[i].Tokens = sql.NullInt64{}
		}
		want = five
		want.tokensLow, want.tokensHigh = nil, nil
		if got, ok := estimateRanges(aggs); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("ranges with no token task = %+v (%t), want %+v", got, ok, want)
		}
	})
	t.Run("dollars need five complete tasks", func(t *testing.T) {
		// Four of five report a cost: no USD range, while tokens and
		// wall time still appear.
		aggs := ladderAggregates(5)
		aggs[1].USD, aggs[1].USDComplete = sql.NullFloat64{}, false
		want := five
		want.usdLow, want.usdHigh = nil, nil
		if got, ok := estimateRanges(aggs); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("ranges with four USD tasks = %+v (%t), want %+v", got, ok, want)
		}
		// A reported cost of 0 is a zero in the sample; a null one is
		// never $0, for it leaves the sample instead.
		aggs = ladderAggregates(5)
		aggs[4].USD = nullFloat64(0)
		want = five
		want.usdLow, want.usdHigh = float64Ptr(0.5), float64Ptr(1)
		if got, ok := estimateRanges(aggs); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("ranges with a reported $0 = %+v (%t), want %+v", got, ok, want)
		}
	})
	t.Run("the same aggregates give the same ranges", func(t *testing.T) {
		aggs := ladderAggregates(8)
		want, ok := estimateRanges(aggs)
		if !ok {
			t.Fatal("eight tasks are no cohort")
		}
		reversed := slices.Clone(aggs)
		slices.Reverse(reversed)
		// The aggregates with their first three rows moved to the end.
		rotated := slices.Concat(aggs[3:], aggs[:3])
		for _, c := range []struct {
			name string
			in   []taskAggregate
		}{{"again", aggs}, {"reversed", reversed}, {"rotated", rotated}} {
			if got, ok := estimateRanges(c.in); !ok || !reflect.DeepEqual(got, want) {
				t.Errorf("ranges of the %s aggregates = %+v (%t), want %+v", c.name, got, ok, want)
			}
		}
	})
}

// TestPlanEstimateAggregates (§6.2 "Worker cohorts"): the aggregate
// query counts a task's work and fix jobs that are done, failed or
// stalled with retry 0 and a positive wall time, on a task that is done,
// cancelled or retired, and nothing else — a review job, a job in a live
// status or cancelled, a retry 1 job, a job with a null or a non-positive
// wall time and a task in any other state contribute nothing. A job that
// reported one token counter alone counts for it; a task whose jobs are
// all left out has no row; the rows come newest first; another class and
// another tier stay out of their cuts.
func TestPlanEstimateAggregates(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	big := jobUsage{in: int64Ptr(999), out: int64Ptr(999), wall: float64Ptr(999), usd: float64Ptr(9.75)}

	mixed := f.task(classImplement, "standard", taskDone)
	f.job(mixed, KindWork, statusDone, 0, jobUsage{in: int64Ptr(100), wall: float64Ptr(10), usd: float64Ptr(1.5)})
	f.job(mixed, KindFix, statusFailed, 0, jobUsage{out: int64Ptr(50), wall: float64Ptr(20), usd: float64Ptr(0.5)})
	f.job(mixed, KindWork, statusStalled, 0, jobUsage{wall: float64Ptr(5)})
	// Left out, each carrying big usage were it counted.
	f.job(mixed, KindReview, statusDone, 0, big)
	f.job(mixed, KindWork, statusDone, 1, big)
	for _, status := range []string{statusQueued, statusLeased, statusRunning, statusCancelled} {
		f.job(mixed, KindWork, status, 0, big)
	}
	f.job(mixed, KindWork, statusDone, 0, jobUsage{in: big.in, out: big.out, usd: big.usd})
	f.job(mixed, KindWork, statusDone, 0, jobUsage{in: big.in, out: big.out, wall: float64Ptr(0), usd: big.usd})
	f.job(mixed, KindWork, statusDone, 0, jobUsage{in: big.in, out: big.out, wall: float64Ptr(-5), usd: big.usd})

	// A task whose every job is left out has no row.
	uncounted := f.task(classImplement, "standard", taskDone)
	f.job(uncounted, KindWork, statusRunning, 0, big)
	f.job(uncounted, KindWork, statusDone, 1, big)
	// A task in any state but the three admitted contributes nothing,
	// whatever jobs it finished.
	for _, state := range []string{taskPending, taskReady, taskRunning, taskChecking, taskReviewing, taskNeedsForeman, taskNeedsUser, taskFailed} {
		f.job(f.task(classImplement, "standard", state), KindWork, statusDone, 0, big)
	}
	// A cancelled and a retired task contribute the jobs they finished.
	cancelled := f.task(classImplement, "standard", taskCancelled)
	f.job(cancelled, KindWork, statusDone, 0, big)
	retired := f.task(classImplement, "standard", taskRetired)
	f.job(retired, KindFix, statusDone, 0, big)
	// Another tier of the class, and another class.
	heavy := f.task(classImplement, "heavy", taskDone)
	f.job(heavy, KindWork, statusDone, 0, big)
	f.job(f.task(classAnswer, "standard", taskDone), KindWork, statusDone, 0, big)

	theirs := func(id int64) taskAggregate {
		return taskAggregate{
			TaskID: id, Class: classImplement, Tier: "standard",
			Tokens: nullInt64(1998), WallSeconds: 999, USD: nullFloat64(9.75), USDComplete: true,
		}
	}
	narrowed := []taskAggregate{theirs(retired), theirs(cancelled), {
		TaskID: mixed, Class: classImplement, Tier: "standard",
		Tokens: nullInt64(150), WallSeconds: 35, USD: nullFloat64(2), USDComplete: false,
	}}
	standard := "standard"
	if got := aggregatesOf(t, e, classImplement, &standard); !reflect.DeepEqual(got, narrowed) {
		t.Errorf("the standard cut = %+v, want %+v newest first", got, narrowed)
	}
	overAll := slices.Clone(narrowed)
	heavyRow := theirs(heavy)
	heavyRow.Tier = "heavy"
	overAll = append([]taskAggregate{heavyRow}, overAll...)
	if got := aggregatesOf(t, e, classImplement, nil); !reflect.DeepEqual(got, overAll) {
		t.Errorf("the all-tiers cut = %+v, want %+v newest first", got, overAll)
	}
	if got := aggregatesOf(t, e, classAnswer, nil); len(got) != 1 || got[0].Class != classAnswer {
		t.Errorf("the answer cut = %+v, want the answer task alone", got)
	}
}

// TestPlanEstimateRecencyCut (§6.2 "Recency, sample bound and
// percentiles"): a candidate cohort is cut to the K tasks with the
// greatest newest qualifying job id — by job id, not by task id — and,
// job ids being unique, no two tasks tie: the rows come newest first, a
// later job that does not count makes an old task no more recent, and
// the ranges are over the hundred kept.
func TestPlanEstimateRecencyCut(t *testing.T) {
	e := newEnv(t)
	f := newCohortFixture(e)
	kept := estimateRecencyBound
	n := kept + 5
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = f.task(classImplement, "standard", taskDone)
	}
	// The five newest tasks get the five oldest jobs, with by far the
	// longest wall times; the hundred older tasks get the newer jobs, a
	// ladder of wall times.
	for k := 0; k < 5; k++ {
		f.job(ids[kept+k], KindWork, statusDone, 0, jobUsage{wall: float64Ptr(900000 + float64(k))})
	}
	for i := 0; i < kept; i++ {
		f.job(ids[i], KindWork, statusDone, 0, jobUsage{wall: float64Ptr(float64(60 * (i + 1)))})
	}
	// A later retry of the newest task does not count, so it lifts the
	// task into no cut.
	f.job(ids[n-1], KindWork, statusDone, 1, jobUsage{wall: float64Ptr(1)})

	got := aggregatesOf(t, e, classImplement, nil)
	if len(got) != kept {
		t.Fatalf("the cut holds %d tasks, want %d", len(got), kept)
	}
	for i, a := range got {
		if a.TaskID != ids[kept-1-i] {
			t.Fatalf("row %d is task %d, want task %d: the hundred with the greatest newest qualifying job id, newest first", i, a.TaskID, ids[kept-1-i])
		}
	}
	// Over the kept ladder of wall times the ends are its 50th and its
	// 85th values; had the five long ones stayed in, its 53rd and its
	// 90th would be the ends instead. No job reported a token or a cost.
	want := planEstimate{wallLow: float64Ptr(3000), wallHigh: float64Ptr(5100)}
	if ranges, ok := estimateRanges(got); !ok || !reflect.DeepEqual(ranges, want) {
		t.Errorf("ranges over the cut = %+v (%t), want %+v", ranges, ok, want)
	}
}
