package engine

import (
	"fmt"
	"testing"
	"time"
)

// The start-up queue-clock restart (§13): after a crash, a reboot or a
// stop without a drain, the engine's first sweep has no earlier tick to
// measure the downtime from, so the suspension rule cannot see it; the
// queue clocks of waiting jobs begin again from the start instead. These
// tests play the downtime as one jump of the injected clock and start a
// new engine over the same store, as brigada start does.

// restartAtStartup starts a new engine over the env's store and runs
// its start-up sweep — the trailer-landing repair pass the lifecycle
// calls before the API answers (§7.1).
func (e *env) restartAtStartup() {
	e.t.Helper()
	eng := New(e.st, e.eng.cfg)
	e.t.Cleanup(eng.StopReleaseCI)
	e.eng = eng
	if _, err := eng.RepairFalseTrailerLandings(e.ctx); err != nil {
		e.t.Fatalf("the start-up repair pass: %v", err)
	}
}

// registerAfterRestart registers the named runner with one agent, as a
// runner coming back after the engine's downtime does; the seeded
// runner's id is kept.
func (e *env) registerAfterRestart(name, adapter, harness, model, account string, classes []string) int64 {
	e.t.Helper()
	id, err := e.eng.Register(e.ctx, name, 0, []AgentAdvert{{
		Adapter: adapter, Harness: harness, Model: model, Family: adapter, Account: account, Classes: classes,
	}})
	if err != nil {
		e.t.Fatalf("register %s: %v", name, err)
	}
	return id
}

// TestStartupSweepKeepsWaitingJobs: a job that waited 2 minutes before
// an hour of downtime is still queued after the start-up sweep, and a
// runner registering a minute later takes it — for every kind that
// waits in the queue, a cap-held work job included.
func TestStartupSweepKeepsWaitingJobs(t *testing.T) {
	cases := []struct {
		name  string
		start func(t *testing.T) (*env, int64)
		take  func(t *testing.T, e *env) *LeaseGrant
	}{
		{
			name: "work job",
			start: func(t *testing.T) (*env, int64) {
				e := newEnv(t)
				return e, e.submit(e.work()).JobID
			},
			take: func(t *testing.T, e *env) *LeaseGrant {
				e.registerAfterRestart("runner-1", "claude", "claude", "sonnet", "work", []string{"implement", "review", "answer"})
				return e.leaseAny(e.runner1)
			},
		},
		{
			name: "foreman turn",
			start: func(t *testing.T) (*env, int64) {
				e := newEnv(t)
				return e, e.submit(e.foremanTurn()).JobID
			},
			take: func(t *testing.T, e *env) *LeaseGrant {
				e.registerAfterRestart("runner-1", "claude", "claude", "sonnet", "work", []string{"answer"})
				return e.leaseClaude(e.runner1)
			},
		},
		{
			name: "plan review",
			start: func(t *testing.T) (*env, int64) {
				e := newPlanReviewEnv(t)
				e.offerForeman(e.runner1)
				e.offerReviewer()
				e.createPlan(nTasks(2))
				return e, e.int("SELECT id FROM jobs WHERE kind = 'plan_review'")
			},
			take: func(t *testing.T, e *env) *LeaseGrant {
				e.registerAfterRestart("runner-2", "codex", "codex", "gpt-5", "codex", []string{"review"})
				return e.lease(e.runner2, nil, nil)
			},
		},
		{
			name: "work job held by a full account cap",
			start: func(t *testing.T) (*env, int64) {
				e := newEnvCfg(t, func(c *Config) { c.Caps.Account = map[string]int{"work": 1} })
				e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
				e.submit(e.work())
				task2 := e.addTask("{}")
				p := e.work()
				p.TaskID, p.Key = task2, fmt.Sprintf("task:%d", task2)
				held := e.submit(p).JobID
				g := e.leaseAny(e.runner1)
				if g == nil {
					t.Fatal("the first job was not leased")
				}
				if g2 := e.leaseAny(e.runner1); g2 != nil {
					t.Fatalf("the full account cap leased a second job: %+v", g2)
				}
				if e.str("SELECT COALESCE(cap_held_at, '') FROM jobs WHERE id = ?", held) == "" {
					t.Fatal("the waiting job carries no cap hold stamp")
				}
				// The cap frees, but the hold stamp stays until a poll
				// reads it: the downtime meets an old clock.
				e.complete(g, done())
				return e, held
			},
			take: func(t *testing.T, e *env) *LeaseGrant {
				e.registerAfterRestart("runner-1", "claude", "claude", "sonnet", "work", []string{"implement", "review", "answer"})
				return e.leaseAny(e.runner1)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, job := tc.start(t)
			e.elapse(2 * time.Minute)  // the job waits 2 minutes
			e.clock.Advance(time.Hour) // the engine is down for an hour
			start := e.clock.Now()
			e.restartAtStartup()
			if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
				t.Fatalf("status after start-up = %q, want queued: the downtime is not queue wait", status)
			}
			if got := e.queuedAt(job); got != fmtTime(start) {
				t.Errorf("queued_at after start-up = %s, want restarted at the start %s", got, fmtTime(start))
			}
			e.elapse(time.Minute) // a runner registers a minute later
			if g := tc.take(t, e); g == nil || g.JobID != job {
				t.Fatalf("the poll after the register = %+v, want job %d", g, job)
			}
		})
	}
}

// TestStartupQueueTTLStillFails: with no runner coming, the job fails a
// full queue TTL after the start, as today.
func TestStartupQueueTTLStillFails(t *testing.T) {
	e := newEnv(t)
	job := e.submit(e.work()).JobID
	e.elapse(2 * time.Minute)
	e.clock.Advance(time.Hour)
	e.restartAtStartup()
	ttl := e.eng.cfg.QueueTTL
	e.elapse(ttl - time.Second)
	if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
		t.Fatalf("status a second short of the TTL after the start = %q, want queued", status)
	}
	e.elapse(2 * time.Second)
	if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusFailed {
		t.Fatalf("status a TTL after the start = %q, want failed by the queue TTL", status)
	}
}

// TestStartupAfterDrainLeasesAgain: a drain gave the leases back before
// the engine stopped; the restarted engine leases the queued job to the
// runner that polls, as today.
func TestStartupAfterDrainLeasesAgain(t *testing.T) {
	e := newEnv(t)
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
	job := e.submit(e.work()).JobID
	g := e.leaseAny(e.runner1)
	if g == nil || g.JobID != job {
		t.Fatalf("lease = %+v, want job %d", g, job)
	}
	ans, err := e.eng.ReleaseCut(e.ctx, e.runner1, g.JobID, g.LeaseID, "drain")
	if err != nil || ans != AnsOK {
		t.Fatalf("give the lease back: %s, %v", ans, err)
	}
	e.clock.Advance(time.Minute) // the engine stops, then starts again
	e.restartAtStartup()
	if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
		t.Fatalf("status after start-up = %q, want queued", status)
	}
	e.registerAfterRestart("runner-1", "claude", "claude", "sonnet", "work", []string{"implement", "review", "answer"})
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job {
		t.Fatalf("the poll after the register = %+v, want job %d", g, job)
	}
}

// TestStartupRequeuesAnExpiredLease: a lease that ran out while the
// engine was down is requeued at the start-up sweep, keeping its lease
// id, as today — the start restarts queue clocks, not leases.
func TestStartupRequeuesAnExpiredLease(t *testing.T) {
	e := newEnv(t)
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
	job := e.submit(e.work()).JobID
	g := e.leaseAny(e.runner1)
	if g == nil || g.JobID != job {
		t.Fatalf("lease = %+v, want job %d", g, job)
	}
	e.clock.Advance(time.Hour)
	start := e.clock.Now()
	e.restartAtStartup()
	if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
		t.Fatalf("status after start-up = %q, want queued: the expired lease is requeued", status)
	}
	if lease := e.str("SELECT COALESCE(lease_id, '') FROM jobs WHERE id = ?", job); lease != g.LeaseID {
		t.Errorf("lease_id after the requeue = %q, want the kept %q", lease, g.LeaseID)
	}
	if got := e.queuedAt(job); got != fmtTime(start) {
		t.Errorf("queued_at after the requeue = %s, want the start %s", got, fmtTime(start))
	}
}

// TestStartupPauseLiftGivesTheFullTTL: a drain's or a user's pause
// stands while the engine starts; after the lift the job has the full
// queue TTL from the lift and no more — the lift counts from the later
// of the pause's start and the restarted queued_at (§8.3).
func TestStartupPauseLiftGivesTheFullTTL(t *testing.T) {
	for _, origin := range []string{PauseOriginUser, PauseOriginDrain} {
		t.Run(origin, func(t *testing.T) {
			e := newEnv(t)
			job := e.submit(e.work()).JobID
			e.elapse(2 * time.Minute)
			e.pauseEngine(origin, "cli")
			e.elapse(time.Minute)
			e.clock.Advance(time.Hour)
			e.restartAtStartup()
			if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
				t.Fatalf("status after start-up under the pause = %q, want queued", status)
			}
			e.elapse(2 * time.Minute)
			lift := e.clock.Now()
			if origin == PauseOriginDrain {
				res, err := e.eng.ResumeDrain(e.ctx, "start")
				if err != nil || !res.Resumed {
					t.Fatalf("the drain's lift = %+v, %v; want the stored pause lifted", res, err)
				}
			} else if res := e.resumeEngine("cli"); !res.Resumed {
				t.Fatalf("the user's lift = %+v, want the stored pause lifted", res)
			}
			if got := e.queuedAt(job); got != fmtTime(lift) {
				t.Errorf("queued_at after the lift = %s, want the lift %s (the full TTL from the lift)", got, fmtTime(lift))
			}
			ttl := e.eng.cfg.QueueTTL
			e.elapse(ttl - time.Second)
			if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusQueued {
				t.Fatalf("status a second short of the TTL after the lift = %q, want queued", status)
			}
			e.elapse(2 * time.Second)
			if status := e.str("SELECT status FROM jobs WHERE id = ?", job); status != statusFailed {
				t.Fatalf("status a TTL after the lift = %q, want failed by the queue TTL", status)
			}
		})
	}
}
