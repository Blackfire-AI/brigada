package engine

import (
	"testing"
	"time"
)

const unwantedConflict = `{"outcome":"conflict","behind":3,"conflict_files":["a.go"]}`

// otherProjectJob queues a work job of a second project.
func (e *env) otherProjectJob() int64 {
	e.t.Helper()
	task := e.otherProjectTask()
	return e.submit(SubmitParams{
		Key: keyOf(task), TaskID: task, Kind: KindWork, Mode: ModeFresh, Prompt: "the composed prompt",
		ProjectID: e.int("SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?", task),
	}).JobID
}

// TestUnwantedSyncDoesNotFailThePoll: a queued sync whose project stopped
// wanting one is cancelled at the lease, and the same poll hands out the
// job queued behind it.
func TestUnwantedSyncDoesNotFailThePoll(t *testing.T) {
	for name, change := range map[string]func(*env){
		"land target cleared":               func(e *env) { e.setLandTarget("") },
		"land target is the default branch": func(e *env) { e.setLandTarget("main") },
		// By SQL: CorrectDefaultBranch cancels the sync itself.
		"default branch is the land target": func(e *env) {
			e.exec("UPDATE projects SET default_branch = ? WHERE id = ?", syncTargetA, e.project)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: unwantedConflict})
			sync := e.int("SELECT id FROM jobs WHERE kind = 'sync' AND status = 'queued'")
			change(e)
			other := e.otherProjectJob()
			e.exec("UPDATE jobs SET not_before = NULL WHERE id = ?", sync)

			if g := e.leaseGit(e.runner1); g == nil || g.JobID != other {
				t.Fatalf("grant = %+v, want job %d of the second project", g, other)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", sync); got != statusCancelled {
				t.Errorf("sync status = %q, want %s", got, statusCancelled)
			}
			if p, ok := e.eventPayloadOf(evJobCancelled); !ok || p.Reason != syncUnwantedReason {
				t.Errorf("job_cancelled = %+v (%t), want reason %q", p, ok, syncUnwantedReason)
			}
			e.wantNoSyncLine()
		})
	}
}

// TestUnwantedSyncPushesNothing: a push phase approved just before the
// change is cancelled at the lease, so no grant carries the push.
func TestUnwantedSyncPushesNothing(t *testing.T) {
	for name, target := range map[string]string{"cleared": "", "the default branch": "main"} {
		t.Run(name, func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
			if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
				t.Fatalf("push approve: %v", err)
			}
			sync := e.int("SELECT id FROM jobs WHERE kind = 'sync' AND status = 'queued' AND json_extract(prompt, '$.push')")
			e.setLandTarget(target)
			other := e.otherProjectJob()

			if g := e.leaseGit(e.runner1); g == nil || g.JobID != other || g.Push || g.LandCommit != "" {
				t.Fatalf("grant = %+v, want job %d of the second project", g, other)
			}
			if g := e.leaseGit(e.runner1); g != nil {
				t.Errorf("second grant = %+v, want none", g)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", sync); got != statusCancelled {
				t.Errorf("sync status = %q, want %s", got, statusCancelled)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evSyncPushed); n != 0 {
				t.Errorf("sync_pushed events = %d, want none", n)
			}
		})
	}
}

// TestUnwantedSyncCompletionQueuesNothing: a sync that runs when its
// project stops wanting one completes without an error and queues no
// further attempt, whatever its outcome.
func TestUnwantedSyncCompletionQueuesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unnamed bool // leased by an earlier version: no branch names
		c       Completion
	}{
		{"current", false, Completion{Result: `{"outcome":"current"}`}},
		{"pushed", false, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`}},
		{"waiting", false, Completion{Result: waitingM1}},
		{"conflict", false, Completion{Result: unwantedConflict}},
		{"behind stack", false, Completion{Result: `{"outcome":"behind stack","behind":1}`}},
		{"an error", false, unreachable},
		{"current, no names", true, Completion{Result: `{"outcome":"current"}`}},
		{"waiting, no names", true, Completion{Result: waitingM1}},
		{"conflict, no names", true, Completion{Result: unwantedConflict}},
		{"behind stack, no names", true, Completion{Result: `{"outcome":"behind stack","behind":1}`}},
	} {
		for where, target := range map[string]string{"cleared": "", "the default branch": "main"} {
			t.Run(tc.name+", "+where, func(t *testing.T) {
				e := syncTargetEnv(t)
				g := e.leaseSync()
				if tc.unnamed {
					e.exec("UPDATE jobs SET prompt = '' WHERE id = ?", g.JobID)
				}
				e.setLandTarget(target)
				other := e.otherProjectJob()
				e.completeSync(g, tc.c)

				if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status IN ('queued','leased','running')"); n != 0 {
					t.Errorf("live syncs = %d, want none", n)
				}
				e.wantNoSyncLine()
				if got := e.leaseGit(e.runner1); got == nil || got.JobID != other {
					t.Errorf("grant = %+v, want job %d of the second project", got, other)
				}
				work := e.submit(e.work())
				if got := e.leaseGit(e.runner1); got == nil || got.JobID != work.JobID {
					t.Errorf("grant = %+v, want the project's work job %d", got, work.JobID)
				}
			})
		}
	}
}

// TestUnwantedSyncGivenBackIsCancelled: a running sync that its runner
// gives back, or whose lease lapses, is queued again and cancelled at the
// next poll.
func TestUnwantedSyncGivenBackIsCancelled(t *testing.T) {
	for name, giveBack := range map[string]func(*env, *LeaseGrant){
		"released": func(e *env, g *LeaseGrant) { e.release(g.LeaseOwner, g, "cannot run it") },
		"lapsed":   func(e *env, _ *LeaseGrant) { e.expireLease() },
	} {
		t.Run(name, func(t *testing.T) {
			e := syncTargetEnv(t)
			g := e.leaseSync()
			e.setLandTarget("")
			giveBack(e, g)
			e.exec("UPDATE jobs SET not_before = NULL WHERE id = ?", g.JobID)
			if got := e.leaseGit(e.runner2); got != nil {
				t.Fatalf("grant = %+v, want none", got)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != statusCancelled {
				t.Errorf("sync status = %q, want %s", got, statusCancelled)
			}
		})
	}
}

// TestSyncStartsAfreshAfterUnwantedOne: a land target set again after a
// cancelled sync queues a new one, and it leases.
func TestSyncStartsAfreshAfterUnwantedOne(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: unwantedConflict})
	e.setLandTarget("")
	e.exec("UPDATE jobs SET not_before = NULL WHERE kind = 'sync' AND status = 'queued'")
	other := e.otherProjectJob()
	if g := e.leaseGit(e.runner1); g == nil || g.JobID != other {
		t.Fatalf("grant = %+v, want job %d of the second project", g, other)
	}

	e.setLandTarget(syncTargetA)
	if _, err := e.eng.CreatePlan(e.ctx, e.project, "after the sync", []PlanTask{
		{Name: "root", Spec: "the work", Class: "answer"},
	}); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if g := e.leaseGit(e.runner1); g == nil || g.Kind != KindSync || g.LandTarget != syncTargetA {
		t.Errorf("grant = %+v, want a new sync of %s", g, syncTargetA)
	}
}

// TestUnwantedSyncKeepsCapHeldJob: a job held by a full account cap
// behind an unwanted sync keeps its hold renewed, stays queued past the
// queue TTL, and is handed out once the account has room.
func TestUnwantedSyncKeepsCapHeldJob(t *testing.T) {
	// The filling lease outlives the whole window.
	e := newEnvCfg(t, func(c *Config) {
		c.Caps.Account = map[string]int{"work": 1}
		c.LeaseTTL = time.Hour
	})
	e.set(map[string]string{SettingLandTarget: syncTargetA, SettingGatePush: GateAsk})
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
	e.seedAgent(e.runner2, "claude", "claude", "sonnet", "work")
	e.completeSync(e.leaseSync(), Completion{Result: unwantedConflict})
	e.submit(e.work())
	filler := e.leaseGit(e.runner1)
	if filler == nil || filler.Kind != KindWork {
		t.Fatalf("filler grant = %+v", filler)
	}
	held := e.otherProjectJob()
	// Runner 2 has a free slot; the hold is the account's.
	if g := e.leaseGit(e.runner2); g != nil {
		t.Fatalf("grant = %+v, want the job held at the account cap", g)
	}
	e.setLandTarget("")

	due, err := time.Parse(time.RFC3339Nano, e.queuedSyncNotBefore())
	if err != nil {
		t.Fatalf("parse not-before: %v", err)
	}
	for e.clock.Now().Before(due.Add(e.eng.cfg.QueueTTL + 2*time.Minute)) {
		e.elapse(time.Minute)
		if g := e.leaseGit(e.runner2); g != nil {
			t.Fatalf("grant = %+v, want none while the account is full", g)
		}
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", held); got != statusQueued {
		t.Fatalf("held job status = %q, want %s", got, statusQueued)
	}
	e.completeSync(filler, Completion{Result: "done"})
	if g := e.leaseGit(e.runner2); g == nil || g.JobID != held {
		t.Errorf("grant = %+v, want the held job %d", g, held)
	}
}
