package engine

import (
	"database/sql"
	"slices"
	"testing"
	"time"
)

// newCapEnv is an env whose config names the runner's worker caps, as the
// engine's lifecycle fills them: 40 minutes for work and fix, under the
// 45-minute hard caps of the defaults, so the margin is 5 minutes.
func newCapEnv(t *testing.T) *env {
	return newEnvCfg(t, func(c *Config) {
		c.ClassCaps = map[Kind]time.Duration{KindWork: 40 * time.Minute, KindFix: 40 * time.Minute,
			KindReview: 20 * time.Minute, KindPlanReview: 20 * time.Minute, KindForeman: 25 * time.Minute}
	})
}

// beat moves the clock d on in sweep-interval steps, with a tick of the
// sweep and a heartbeat of the runner at each, and fails the test when the
// job is lost on the way.
func (e *env) beat(g *LeaseGrant, d time.Duration) {
	e.t.Helper()
	for step := defaultSweepInterval; d > 0; d -= step {
		step = min(step, d)
		e.elapse(step)
		if ans := e.heartbeat(g); ans != AnsOK {
			e.t.Fatalf("heartbeat = %s with %s still to go: %s", ans, d-step,
				e.str("SELECT result FROM jobs WHERE id = ?", g.JobID))
		}
	}
}

// TestLongWorkerThenLongCheckIsNotHardCapped: a worker that used nearly
// its whole cap and a check that used nearly its whole limit are both in
// their bounds, so neither the sweep nor a heartbeat fails the job.
func TestLongWorkerThenLongCheckIsNotHardCapped(t *testing.T) {
	e := newCapEnv(t)
	e.set(map[string]string{SettingCheckTimeout: "30"})
	e.submit(e.work())
	g := e.leaseAny(e.runner1)
	if g == nil || g.CheckCmd == "" || g.CheckTimeoutMinutes != 30 || g.TimeCap != 40*time.Minute {
		t.Fatalf("grant = %+v, want a check of 30 minutes and a worker cap of 40", g)
	}
	e.beat(g, 39*time.Minute) // the worker
	e.beat(g, 29*time.Minute) // the check
	if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != statusLeased {
		t.Fatalf("status = %q, want leased", got)
	}
	if ans := e.complete(g, done()); ans != AnsOK {
		t.Errorf("complete = %s, want ok", ans)
	}
}

// hasCap answers, for a job, whether sweepDue, statusSweepDueTx and a
// heartbeat that no sweep preceded read it as past its cap now. The
// heartbeat runs in a transaction that is rolled back.
func (e *env) hasCap(g *LeaseGrant) (jobRead, statusRead, heartbeat bool) {
	e.t.Helper()
	now := e.clock.Now()
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		j, err := loadJobTx(tx, g.JobID)
		if err != nil {
			return err
		}
		jobRead = e.eng.sweepDue(j, now)
		statusRead, err = e.eng.statusSweepDueTx(tx, now)
		return err
	}); err != nil {
		e.t.Fatalf("read whether a sweep is due: %v", err)
	}
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		ans, _, err := e.eng.heartbeatTx(tx, g.LeaseOwner, g.JobID, g.LeaseID, Progress{}, SweepReport{}, now)
		if err != nil {
			return err
		}
		heartbeat = ans == AnsLost
		return errRollback
	})
	if err != errRollback {
		e.t.Fatalf("heartbeat job %d: %v", g.JobID, err)
	}
	return jobRead, statusRead, heartbeat
}

type rollback struct{}

func (rollback) Error() string { return "roll the transaction back" }

var errRollback error = rollback{}

// wantCappedAt runs the job's lease, begun now, to the hair before limit,
// to the limit itself and, for the heartbeat's own rule, past it: nothing
// reads the job as capped before the limit, and at it the job read, the
// status read and the sweep all do. The job then is failed with the text.
func (e *env) wantCappedAt(g *LeaseGrant, limit time.Duration, text string) {
	e.t.Helper()
	e.keepLease(g.JobID) // the cap ends the lease, not its expiry
	e.elapse(limit - 10*time.Second)
	e.clock.Advance(10*time.Second - time.Nanosecond)
	if j, s, h := e.hasCap(g); j || s || h {
		e.t.Fatalf("just before %s: capped for the job read %v, the status read %v, the heartbeat %v; want none", limit, j, s, h)
	}
	if rep := e.mustSweep(); len(rep.HardCapped) != 0 {
		e.t.Fatalf("just before %s the sweep capped %v (%s)", limit, rep.HardCapped, e.str("SELECT result FROM jobs WHERE id = ?", g.JobID))
	}
	e.clock.Advance(time.Nanosecond)
	if j, s, h := e.hasCap(g); !j || !s || h {
		e.t.Fatalf("at %s: capped for the job read %v, the status read %v, the heartbeat %v; want the two reads alone", limit, j, s, h)
	}
	e.clock.Advance(time.Nanosecond)
	if _, _, h := e.hasCap(g); !h {
		e.t.Fatalf("just past %s a heartbeat no sweep preceded does not read the job as capped", limit)
	}
	e.clock.Advance(-time.Nanosecond)
	if rep := e.mustSweep(); !slices.Equal(rep.HardCapped, []int64{g.JobID}) {
		e.t.Fatalf("at %s the sweep capped %v, want job %d", limit, rep.HardCapped, g.JobID)
	}
	e.wantCapFailure(g, limit, text)
}

// wantCapFailure checks that the job is failed with the text and that its
// wall time is banked up to the cap.
func (e *env) wantCapFailure(g *LeaseGrant, limit time.Duration, text string) {
	e.t.Helper()
	if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != statusFailed {
		e.t.Fatalf("status = %q, want failed by the cap", got)
	}
	if got := e.str("SELECT json_extract(result, '$.error') FROM jobs WHERE id = ?", g.JobID); got != text {
		e.t.Errorf("error = %q, want %q", got, text)
	}
	if got := e.int("SELECT leased_seconds FROM jobs WHERE id = ?", g.JobID); got != int64(limit/time.Second) {
		e.t.Errorf("leased_seconds = %d, want the cap's %d", got, int64(limit/time.Second))
	}
}

func (e *env) capParts(g *LeaseGrant) string {
	return e.str("SELECT hard_cap_parts FROM jobs WHERE id = ?", g.JobID)
}

// leaseWith leases the fixture task's job of the kind, with the task's
// recorded setup and check and the project's check timeout as given.
func (e *env) leaseWith(kind Kind, setup, check, checkTimeout string) *LeaseGrant {
	e.t.Helper()
	e.exec("UPDATE tasks SET setup = NULLIF(?, ''), check_cmd = NULLIF(?, '') WHERE id = ?", setup, check, e.task)
	e.set(map[string]string{SettingCheckTimeout: checkTimeout})
	p := e.work()
	p.Kind = kind
	e.submit(p)
	g := e.leaseAny(e.runner1)
	if g == nil {
		e.t.Fatal("nothing to lease")
	}
	return g
}

const setup15 = `{"command":"make deps","timeout_minutes":15}`

// TestHardCapCountsWhatTheLeaseCarries: a work or fix job's cap is the
// worker's plus the margin, the check's limit for each of its three
// possible runs and the waits between them when there is a check, and the
// setup's for each run the runner makes: two with a check, one
// without. Every place that applies the cap agrees on both sides of it,
// and the error names the parts.
func TestHardCapCountsWhatTheLeaseCarries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kind         Kind
		noClassCaps  bool
		setup, check string
		limit        time.Duration
		stored       bool
		text         string
	}{
		{name: "setup and check", kind: KindWork, setup: setup15, check: "make check", limit: 171 * time.Minute, stored: true,
			text: "hard cap exceeded: this work job was capped at 2h51m (worker 40m, setup 2 x 15m, check 3 x 30m, check waits 6m, margin 5m)"},
		{name: "fix job", kind: KindFix, setup: setup15, check: "make check", limit: 171 * time.Minute, stored: true,
			text: "hard cap exceeded: this fix job was capped at 2h51m (worker 40m, setup 2 x 15m, check 3 x 30m, check waits 6m, margin 5m)"},
		{name: "setup and no check", kind: KindWork, setup: setup15, limit: 60 * time.Minute, stored: true,
			text: "hard cap exceeded: this work job was capped at 1h0m (worker 40m, setup 15m, margin 5m)"},
		{name: "check and no setup", kind: KindWork, check: "make check", limit: 141 * time.Minute, stored: true,
			text: "hard cap exceeded: this work job was capped at 2h21m (worker 40m, check 3 x 30m, check waits 6m, margin 5m)"},
		{name: "blank setup and check", kind: KindWork, setup: `{"command":"  ","timeout_minutes":15}`, check: "make check",
			limit: 141 * time.Minute, stored: true,
			text: "hard cap exceeded: this work job was capped at 2h21m (worker 40m, check 3 x 30m, check waits 6m, margin 5m)"},
		{name: "neither", kind: KindWork, limit: 45 * time.Minute,
			text: "hard cap exceeded: this work job was capped at 45m (worker 40m, margin 5m)"},
		{name: "neither on a fix job", kind: KindFix, limit: 45 * time.Minute,
			text: "hard cap exceeded: this fix job was capped at 45m (worker 40m, margin 5m)"},
		{name: "a config with no worker cap", kind: KindWork, noClassCaps: true, setup: setup15, check: "make check",
			limit: 171 * time.Minute, stored: true,
			text: "hard cap exceeded: this work job was capped at 2h51m (worker and margin 45m, setup 2 x 15m, check 3 x 30m, check waits 6m)"},
		{name: "a config with no worker cap and neither", kind: KindWork, noClassCaps: true, limit: 45 * time.Minute,
			text: "hard cap exceeded: this work job was capped at 45m (worker and margin 45m)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCapEnv(t)
			if tc.noClassCaps {
				e = newEnv(t)
			}
			g := e.leaseWith(tc.kind, tc.setup, tc.check, "30")
			if got := e.capParts(g); (got != "") != tc.stored {
				t.Errorf("hard_cap_parts = %q, want one stored: %v", got, tc.stored)
			}
			e.wantCappedAt(g, tc.limit, tc.text)
		})
	}
}

// TestLeaseCapPartsReadsTheSetupAsTheRunnerDoes: a setup whose command is
// blank is one the runner never runs, so it adds nothing.
func TestLeaseCapPartsReadsTheSetupAsTheRunnerDoes(t *testing.T) {
	e := newCapEnv(t)
	for _, tc := range []struct {
		name, setup, check string
		want               any
	}{
		{"blank setup, no check", " \t\n", "", nil},
		{"blank setup and check", "  ", "make check", `{"worker":2400,"margin":300,"check":1800,"check_runs":3,"check_waits":360}`},
		{"setup, no check", "make deps", "", `{"worker":2400,"margin":300,"setup":900,"setup_runs":1}`},
		{"setup and check", "make deps", "make check", `{"worker":2400,"margin":300,"setup":900,"setup_runs":2,"check":1800,"check_runs":3,"check_waits":360}`},
	} {
		got, err := e.eng.leaseCapParts(KindWork, e.eng.classCap(KindWork), &SetupSpec{Command: tc.setup, TimeoutMinutes: 15}, tc.check, 30)
		if err != nil || got != tc.want {
			t.Errorf("%s: parts = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

// TestLongSetupsWorkerAndCheckAreNotHardCapped: both setup runs, the
// worker and the check at nearly their full length each.
func TestLongSetupsWorkerAndCheckAreNotHardCapped(t *testing.T) {
	e := newCapEnv(t)
	g := e.leaseWith(KindWork, setup15, "make check", "30")
	for _, part := range []time.Duration{14, 39, 14, 29} {
		e.beat(g, part*time.Minute)
	}
	if ans := e.complete(g, done()); ans != AnsOK {
		t.Errorf("complete = %s, want ok", ans)
	}
}

// TestHeartbeatsDoNotOutliveTheHardCap: a runner that beats and never
// finishes loses the job at the new total, to the sweep's tick or to the
// very heartbeat that comes first, and the task goes to the foreman.
func TestHeartbeatsDoNotOutliveTheHardCap(t *testing.T) {
	const limit = 171 * time.Minute
	const text = "hard cap exceeded: this work job was capped at 2h51m (worker 40m, setup 2 x 15m, check 3 x 30m, check waits 6m, margin 5m)"
	for _, tc := range []struct {
		name  string
		atCap func(e *env, g *LeaseGrant)
	}{
		{"sweep", func(e *env, g *LeaseGrant) {
			if rep := e.mustSweep(); !slices.Equal(rep.HardCapped, []int64{g.JobID}) {
				e.t.Fatalf("the sweep capped %v, want job %d", rep.HardCapped, g.JobID)
			}
		}},
		{"heartbeat", func(e *env, g *LeaseGrant) {
			if ans := e.heartbeat(g); ans != AnsLost {
				e.t.Fatalf("heartbeat = %s, want lost", ans)
			}
		}},
		{"heartbeat no sweep preceded", func(e *env, g *LeaseGrant) {
			e.clock.Advance(time.Second)
			if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
				ans, _, err := e.eng.heartbeatTx(tx, g.LeaseOwner, g.JobID, g.LeaseID, Progress{}, SweepReport{}, e.clock.Now())
				if err == nil && ans != AnsLost {
					e.t.Errorf("heartbeat = %s, want lost", ans)
				}
				return err
			}); err != nil {
				e.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCapEnv(t)
			g := e.leaseWith(KindWork, setup15, "make check", "30")
			e.beat(g, limit-defaultSweepInterval)
			e.clock.Advance(defaultSweepInterval)
			tc.atCap(e, g)
			e.wantCapFailure(g, limit, text)
			if got := e.countEvents(evJobHardCapped); got != 1 {
				t.Errorf("hard-cap events = %d, want 1", got)
			}
		})
	}
}

// TestHardCapIsFixedAtTheLease: a change of check_timeout_minutes leaves
// the running job's cap alone, also through a lapse its holder revives;
// the next lease takes the new value, and one that carries neither a setup
// nor a check clears it.
func TestHardCapIsFixedAtTheLease(t *testing.T) {
	e := newCapEnv(t)
	g := e.leaseWith(KindWork, "", "make check", "30")
	first := e.capParts(g)
	e.set(map[string]string{SettingCheckTimeout: "10"})
	e.beat(g, 60*time.Minute) // past the 55 minutes of the new setting
	if got := e.capParts(g); got != first {
		t.Errorf("hard_cap_parts = %q after the setting changed, want %q kept", got, first)
	}

	e.expireLease()
	if ans := e.heartbeat(g); ans != AnsOK {
		t.Fatalf("heartbeat = %s, want the lapsed lease revived", ans)
	}
	if got := e.capParts(g); got != first {
		t.Errorf("hard_cap_parts = %q after the revival, want %q kept", got, first)
	}

	e.expireLease()
	g2 := e.leaseAny(e.runner2)
	if g2 == nil || g2.JobID != g.JobID {
		t.Fatalf("lease = %+v, want job %d again", g2, g.JobID)
	}
	if got, want := e.capParts(g2), `{"worker":2400,"margin":300,"check":600,"check_runs":3,"check_waits":360}`; got != want {
		t.Errorf("hard_cap_parts = %q on the next lease, want %q", got, want)
	}

	e.exec("UPDATE tasks SET check_cmd = NULL WHERE id = ?", e.task)
	e.expireLease()
	g3 := e.leaseAny(e.runner1)
	if g3 == nil || g3.JobID != g.JobID {
		t.Fatalf("lease = %+v, want job %d again", g3, g.JobID)
	}
	if got := e.int("SELECT hard_cap_parts IS NULL FROM jobs WHERE id = ?", g.JobID); got != 1 {
		t.Errorf("hard_cap_parts = %q on a lease with neither part, want NULL", e.capParts(g3))
	}
	e.exec("UPDATE jobs SET leased_seconds = 0 WHERE id = ?", g.JobID) // this lease's alone
	e.wantCappedAt(g3, 45*time.Minute, "hard cap exceeded: this work job was capped at 45m (worker 40m, margin 5m)")
}

// TestNextLeaseTakesTheNewCheckTimeout: the cap of the lease after the
// change is applied, not only stored.
func TestNextLeaseTakesTheNewCheckTimeout(t *testing.T) {
	e := newCapEnv(t)
	e.leaseWith(KindWork, "", "make check", "30")
	e.set(map[string]string{SettingCheckTimeout: "10"})
	e.expireLease()
	g := e.leaseAny(e.runner2)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	e.exec("UPDATE jobs SET leased_seconds = 0 WHERE id = ?", g.JobID) // this lease's alone
	e.wantCappedAt(g, 81*time.Minute, "hard cap exceeded: this work job was capped at 1h21m (worker 40m, check 3 x 10m, check waits 6m, margin 5m)")
}

// TestJobWithNoStoredPartsKeepsItsKindsCap: a job leased before the
// hard_cap_parts column has NULL there and keeps its kind's cap whatever
// its grant carried; so does one whose value does not parse.
func TestJobWithNoStoredPartsKeepsItsKindsCap(t *testing.T) {
	for _, stored := range []any{nil, "not json", "{}"} {
		e := newCapEnv(t)
		g := e.leaseWith(KindWork, setup15, "make check", "30")
		e.exec("UPDATE jobs SET hard_cap_parts = ? WHERE id = ?", stored, g.JobID)
		e.wantCappedAt(g, 45*time.Minute, "hard cap exceeded: this work job was capped at 45m (worker 40m, margin 5m)")
	}
}

// TestPartsOfAnOlderEngineAreOneCheckRun: parts stored before the check's
// reruns were counted name neither runs nor waits, and are read as one run
// of the check with none.
func TestPartsOfAnOlderEngineAreOneCheckRun(t *testing.T) {
	e := newCapEnv(t)
	g := e.leaseWith(KindWork, setup15, "make check", "30")
	e.exec("UPDATE jobs SET hard_cap_parts = ? WHERE id = ?",
		`{"worker":2400,"margin":300,"setup":900,"setup_runs":2,"check":1800}`, g.JobID)
	e.wantCappedAt(g, 105*time.Minute,
		"hard cap exceeded: this work job was capped at 1h45m (worker 40m, setup 2 x 15m, check 30m, margin 5m)")
}

// TestThreeLongChecksAreNotHardCapped: a check that could not run twice
// and then used its whole limit again, with the waits between, is in its
// bounds.
func TestThreeLongChecksAreNotHardCapped(t *testing.T) {
	e := newCapEnv(t)
	g := e.leaseWith(KindWork, setup15, "make check", "30")
	for _, part := range []time.Duration{14, 39, 14, 29, 1, 29, 5, 29} {
		e.beat(g, part*time.Minute)
	}
	if ans := e.complete(g, done()); ans != AnsOK {
		t.Errorf("complete = %s, want ok", ans)
	}
}

// TestOtherKindsKeepTheirHardCap: a project with a setup and a check
// changes no cap but a work or fix job's.
func TestOtherKindsKeepTheirHardCap(t *testing.T) {
	configure := func(e *env) {
		e.exec(`UPDATE projects SET settings = '{"setup":"make deps","setup_timeout_minutes":20,"default_check":"make check","check_timeout_minutes":30}'`)
	}
	for _, tc := range []struct {
		kind  Kind
		limit time.Duration
		text  string
		lease func(t *testing.T) (*env, *LeaseGrant)
	}{
		{KindReview, 25 * time.Minute, "hard cap exceeded: review jobs are capped at 25m", func(t *testing.T) (*env, *LeaseGrant) {
			e := newCapEnv(t)
			configure(e)
			g := e.leaseWith(KindReview, setup15, "make check", "30")
			if g.Setup == nil {
				t.Fatal("the review's grant carries no setup")
			}
			return e, g
		}},
		{KindPlanReview, 25 * time.Minute, "hard cap exceeded: plan_review jobs are capped at 25m", func(t *testing.T) (*env, *LeaseGrant) {
			e := newPlanReviewEnv(t)
			configure(e)
			e.offerForeman(e.runner1)
			e.offerReviewer()
			e.createPlan(nTasks(2))
			return e, e.leaseAny(e.runner2)
		}},
		{KindForeman, 30 * time.Minute, "hard cap exceeded: foreman jobs are capped at 30m", func(t *testing.T) (*env, *LeaseGrant) {
			e := newCapEnv(t)
			configure(e)
			e.seedAgent(e.runner1, "claude", "claude", "sonnet", "claude")
			e.submit(e.foremanTurn())
			return e, e.leaseClaude(e.runner1)
		}},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			e, g := tc.lease(t)
			if g == nil || g.Kind != tc.kind {
				t.Fatalf("lease = %+v, want a %s job", g, tc.kind)
			}
			if got := e.int("SELECT hard_cap_parts IS NULL FROM jobs WHERE id = ?", g.JobID); got != 1 {
				t.Errorf("hard_cap_parts = %q, want NULL", e.capParts(g))
			}
			// The agents' runner is seen throughout: a stale runner is a
			// due sweep of its own.
			e.exec("UPDATE runners SET last_seen_at = ?", fmtTime(e.clock.Now().Add(time.Hour)))
			e.mustSweep()
			e.exec("UPDATE jobs SET last_leased = ? WHERE id = ?", fmtTime(e.clock.Now()), g.JobID)
			e.wantCappedAt(g, tc.limit, tc.text)
		})
	}
}

// TestHostSleepKeepsTheStoredHardCap: the sleep shifts the cap's clock and
// leaves its parts alone, so the job runs its whole cap awake, and no more.
func TestHostSleepKeepsTheStoredHardCap(t *testing.T) {
	e := newCapEnv(t)
	g := e.leaseWith(KindWork, setup15, "make check", "30")
	parts := e.capParts(g)
	e.beat(g, 10*time.Minute)
	e.clock.Advance(3 * time.Hour)
	if ans := e.heartbeat(g); ans != AnsOK {
		t.Fatalf("heartbeat = %s after the sleep, want ok", ans)
	}
	if got := e.capParts(g); got != parts {
		t.Errorf("hard_cap_parts = %q after the sleep, want %q", got, parts)
	}
	e.beat(g, 161*time.Minute-defaultSweepInterval)
	e.clock.Advance(defaultSweepInterval)
	if ans := e.heartbeat(g); ans != AnsLost {
		t.Errorf("heartbeat = %s at the whole cap awake, want lost", ans)
	}
}
