package engine

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// The tests of the outage run (§5.1): it is spent by the delays it has
// waited out, so neither time in the queue nor a sleep of the host counts.

var outage = Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}

// coolAll cools every agent for d, which holds queued work past the queue
// TTL, and steps the clock over that time, the runners still being seen.
func (e *env) coolAll(d time.Duration) {
	e.t.Helper()
	e.exec("UPDATE agents SET cooling_until = ?", fmtTime(e.clock.Now().Add(d)))
	for step := 5 * time.Minute; d > 0; d -= step {
		e.clock.Advance(min(step, d))
		e.exec("UPDATE runners SET last_seen_at = ?", fmtTime(e.clock.Now()))
		e.mustSweep()
	}
}

// wantFirstRetry checks that key has one queued retry, a first delay away.
func (e *env) wantFirstRetry(key string) {
	e.t.Helper()
	want := fmtTime(e.clock.Now().Add(infraDelayFor(1)))
	if got := e.str("SELECT COALESCE(MAX(not_before), '') FROM jobs WHERE key = ? AND status = 'queued'", key); got != want {
		e.t.Errorf("retry of %s not_before = %q, want %s", key, got, want)
	}
}

// queueFix queues a fix round: the work ran and failed its check.
func (e *env) queueFix(author int64) {
	e.t.Helper()
	e.submit(e.work())
	e.runWork(author, doneOnSession("task/1-1", failCheck, "hs-author-1"))
}

// failOnce leases by lease and fails the job on an outage.
func (e *env) failOnce(lease func() *LeaseGrant) string {
	e.t.Helper()
	g := lease()
	if g == nil {
		e.t.Fatal("nothing to lease")
	}
	if ans := e.complete(g, outage); ans != AnsOK {
		e.t.Fatalf("complete = %s", ans)
	}
	return g.Key
}

func TestQueueTimeIsNoOutage(t *testing.T) {
	cases := map[string]func(t *testing.T) (*env, func() *LeaseGrant){
		"work": func(t *testing.T) (*env, func() *LeaseGrant) {
			e := newEnv(t)
			author := e.agented("author", "fam", "implement")
			e.submit(e.work())
			return e, func() *LeaseGrant { return e.leaseAny(author) }
		},
		"fix": func(t *testing.T) (*env, func() *LeaseGrant) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			e.queueFix(author)
			return e, func() *LeaseGrant { return e.authorLease(author) }
		},
		"review": func(t *testing.T) (*env, func() *LeaseGrant) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			lone := e.agented("lone", "google", "implement", "review")
			e.submit(e.work())
			e.runWork(author, doneOn("task/1-1", passCheck))
			return e, func() *LeaseGrant { return e.leaseAny(lone) }
		},
		"plan review": func(t *testing.T) (*env, func() *LeaseGrant) {
			e := newPlanReviewEnv(t)
			e.offerForeman(e.runner1)
			e.offerReviewer()
			e.createPlan(nTasks(2))
			return e, func() *LeaseGrant { return e.lease(e.runner2, nil, nil) }
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			e, lease := build(t)
			e.eng.cfg.SweepInterval = 5 * time.Minute
			e.coolAll(4 * time.Hour)
			e.wantFirstRetry(e.failOnce(lease))
			if n := e.foremanJobs(); n != 0 {
				t.Errorf("foreman turns = %d, want none", n)
			}
			e.noSuspension()
		})
	}
}

func TestQueueTimeStopsNoForeman(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.SweepInterval = 5 * time.Minute })
		e.park("which file?")
		e.offerForeman(e.runner2)
		e.coolAll(4 * time.Hour)
		e.wantFirstRetry(e.failOnce(e.leaseForeman))
		if n := e.countEvents(evForemanOutageSpent); n != 0 {
			t.Errorf("foreman_outage_spent events = %d, want none", n)
		}
		e.noSuspension()
	})
}

// outageRig drives one kind of job through an outage run.
type outageRig struct {
	e *env
	// fail waits out the delay before the n-th failure and fails the job.
	fail    func(n int)
	retried func() bool
	// words is what the stop says, and want the words it must hold.
	words func() string
	want  string
}

func taskRig(e *env, lease func() *LeaseGrant, words func() string) outageRig {
	var key string
	return outageRig{
		e: e,
		fail: func(n int) {
			e.t.Helper()
			if n > 1 {
				e.waitOutInfraRetry(key)
			}
			key = e.failOnce(lease)
		},
		retried: func() bool {
			return e.int("SELECT COUNT(*) FROM jobs WHERE key = ? AND status = 'queued'", key) == 1
		},
		words: words,
		want:  "the network outage outlasted the " + capText(infraRetryWindow) + " infra retry window",
	}
}

func (e *env) reasonOf(kind string) string {
	p, _ := e.eventPayloadOf(kind)
	return p.Reason
}

func releaseRig(ie *issueEnv, release int64, phase string, first *LeaseGrant) outageRig {
	ie.eng.cfg.QueueTTL = 1000 * time.Hour
	return outageRig{
		e: ie.env,
		fail: func(n int) {
			ie.t.Helper()
			g := first
			if n > 1 {
				ie.elapse(infraDelayFor(n - 1))
				g = nil
			}
			if g == nil {
				g = ie.leaseRelease(release)
			}
			if ans := ie.complete(g, outage); ans != AnsOK {
				ie.t.Fatalf("complete = %s", ans)
			}
		},
		retried: func() bool { return ie.liveReleaseJobs() == 1 },
		words:   func() string { return ie.settled(release).Reason },
		want:    "the " + phase + " phase kept failing past its " + capText(infraRetryWindow) + " retry window",
	}
}

var outageRigs = map[string]func(t *testing.T) outageRig{
	"work": func(t *testing.T) outageRig {
		e := newEnv(t)
		author := e.agented("author", "fam", "implement")
		e.submit(e.work())
		return taskRig(e, func() *LeaseGrant { return e.leaseAny(author) },
			func() string { return e.reasonOf(evTaskFailed) })
	},
	"fix": func(t *testing.T) outageRig {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		e.queueFix(author)
		return taskRig(e, func() *LeaseGrant { return e.authorLease(author) },
			func() string { return e.reasonOf(evTaskFailed) })
	},
	"review": func(t *testing.T) outageRig {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		lone := e.agented("lone", "google", "implement", "review")
		e.submit(e.work())
		e.runWork(author, doneOn("task/1-1", passCheck))
		return taskRig(e, func() *LeaseGrant { return e.leaseAny(lone) },
			func() string { return e.reasonOf(evReviewNoVerdict) })
	},
	"plan review": func(t *testing.T) outageRig {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		e.offerReviewer()
		e.createPlan(nTasks(2))
		return taskRig(e, func() *LeaseGrant { return e.lease(e.runner2, nil, nil) },
			func() string { return e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1") })
	},
	"foreman": func(t *testing.T) outageRig {
		e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 100 })
		e.park("which file?")
		r := taskRig(e, e.leaseForemanRaw, func() string { return e.reasonOf(evForemanOutageSpent) })
		r.retried = func() bool { return e.liveForeman() != 0 }
		return r
	},
	"release merge": func(t *testing.T) outageRig {
		ie := newReleaseJobEnv(t)
		return releaseRig(ie, ie.mustRequest(), ReleasePhaseMerge, nil)
	},
	"release push": func(t *testing.T) outageRig {
		e := newCIEnv(t)
		g := e.greenPush()
		return releaseRig(e.issueEnv, e.id, ReleasePhasePush, g)
	},
}

func TestOutageRunIsNotSpentByASleep(t *testing.T) {
	for name, build := range outageRigs {
		for _, before := range []int{2, 5} {
			t.Run(name+" after "+string(rune('0'+before)), func(t *testing.T) {
				r := build(t)
				for n := 1; n <= before; n++ {
					r.fail(n)
				}
				r.e.clock.Advance(8 * time.Hour)
				r.e.mustSweep()
				r.fail(before + 1)
				if !r.retried() {
					t.Errorf("failure %d after a sleep is not retried", before+1)
				}
			})
		}
	}
}

func TestFifteenOutageFailuresAreRetriedAndTheSixteenthIsNot(t *testing.T) {
	for name, build := range outageRigs {
		t.Run(name, func(t *testing.T) {
			r := build(t)
			r.e.eng.cfg.SweepInterval = 5 * time.Minute
			for n := 1; n <= 16; n++ {
				r.fail(n)
				if got := r.retried(); got != (n < 16) {
					t.Fatalf("failure %d: retried %t", n, got)
				}
			}
			if got := r.words(); !strings.Contains(got, r.want) {
				t.Errorf("words = %q, want %q", got, r.want)
			}
			r.e.noSuspension()
		})
	}
}

func TestRestartStartsTheOutageRunAnew(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.SweepInterval = 5 * time.Minute })
	author := e.agented("author", "fam", "implement")
	e.submit(e.work())
	r := taskRig(e, func() *LeaseGrant { return e.leaseAny(author) }, nil)
	for n := 1; n <= 16; n++ {
		r.fail(n)
	}
	if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "again"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	e.wantFirstRetry(e.failOnce(func() *LeaseGrant { return e.leaseAny(author) }))
	e.noSuspension()
}

func TestOutageSpentUnderAPauseIsNamedAtTheResume(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 100; c.SweepInterval = 5 * time.Minute })
	e.park("which file?")
	for n := 1; n < 16; n++ {
		e.complete(e.leaseForemanRaw(), outage)
		e.waitOutInfraRetry(e.foremanTurn().Key)
	}
	g := e.leaseForemanRaw()
	e.pauseProject(PauseOriginUser, "cli")
	e.complete(g, outage)
	e.elapse(time.Hour)
	e.wantForemanStates("paused", "wake_stalled")
	e.resumeProject("cli")
	e.wantForemanStates("resumed", "outage")
	if n := e.countEvents(evForemanOutageSpent); n != 1 {
		t.Errorf("foreman_outage_spent events = %d, want 1", n)
	}
	if n := e.foremanJobs(); n != 16 || e.liveForeman() != 0 {
		t.Errorf("foreman turns = %d, live %d, want 16 and none", n, e.liveForeman())
	}
	e.noSuspension()
}

// restartEngine is a new engine over the same store with a wake budget of
// 100, recovering the foreman wakes as the engine's start does.
func (e *env) restartEngine() {
	e.t.Helper()
	cfg := e.eng.cfg
	cfg.ForemanWakeBudget = 100
	e.eng = New(e.st, cfg)
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		e.t.Fatalf("recover the foreman wakes: %v", err)
	}
}

// The update from the rule that measured the window by the clock: three
// failures over three hours old had stopped the foreman.
func TestUpdateStartsAForemanTheOldRuleStopped(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 3; c.SweepInterval = 5 * time.Minute })
	e.park("which file?")
	e.failForemanTurns(ErrorKindInfra)
	if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending' AND attempts = 3"); got == 0 ||
		got != e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'") || e.foremanJobs() != 3 {
		t.Fatalf("rows at 3 attempts = %d, turns = %d", got, e.foremanJobs())
	}
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		_, err := appendEventTx(tx, evForemanOutageSpent, e.project, 0, 0, eventPayload{Reason: "outage"}, e.clock.Now())
		return err
	}); err != nil {
		t.Fatalf("append the outage event: %v", err)
	}
	e.elapse(infraRetryWindow + time.Minute)
	if e.liveForeman() != 0 {
		t.Fatal("a turn is live before the start")
	}
	e.noSuspension()
	e.restartEngine()
	e.wantCarried("at the start", 4)
	if got, want := e.str("SELECT COALESCE(not_before, '') FROM jobs WHERE kind = 'foreman' AND status = 'queued'"), fmtTime(e.clock.Now().Add(infraDelayFor(3))); got != want {
		t.Errorf("not_before = %q, want %s", got, want)
	}
	if n := e.countEvents(evForemanOutageSpent); n != 1 {
		t.Errorf("foreman_outage_spent events = %d, want the one", n)
	}
}

func TestUpdateLeavesASpentForemanStopped(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 100; c.SweepInterval = 5 * time.Minute })
	e.park("which file?")
	e.failForemanTurns(ErrorKindInfra)
	if n := e.foremanJobs(); n != 16 {
		t.Fatalf("foreman turns = %d, want 16", n)
	}
	e.noSuspension()
	e.restartEngine()
	if n := e.foremanJobs(); n != 16 || e.liveForeman() != 0 {
		t.Errorf("foreman turns = %d, live %d, want 16 and none", n, e.liveForeman())
	}
	if n := e.countEvents(evForemanOutageSpent); n != 1 {
		t.Errorf("foreman_outage_spent events = %d, want 1", n)
	}
}
