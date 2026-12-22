package engine

import (
	"testing"
	"time"
)

// syncAttempt leases the project's queued sync and completes it with c,
// returning the re-queued job's delay from now (§7.1), zero when none is
// queued or it is leasable at once.
func (e *env) syncAttempt(c Completion) time.Duration {
	e.t.Helper()
	g := e.leaseGit(e.runner1)
	if g == nil || g.Kind != KindSync {
		e.t.Fatalf("sync grant = %+v", g)
	}
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete the sync: %s", ans)
	}
	if e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status = 'queued'") == 0 {
		return 0
	}
	nb := e.queuedSyncNotBefore()
	if nb == "" {
		return 0
	}
	at, err := time.Parse(time.RFC3339Nano, nb)
	if err != nil {
		e.t.Fatalf("parse not-before %q: %v", nb, err)
	}
	return at.Sub(e.clock.Now())
}

// waitOutSync advances past the backoff, checking the sync is held until
// then.
func (e *env) waitOutSync(d time.Duration) {
	e.t.Helper()
	if g := e.leaseGit(e.runner1); g != nil {
		e.t.Fatalf("leased before the backoff passed: %+v", g)
	}
	e.clock.Advance(d + time.Second)
}

func syncBackoffEnv(t *testing.T) *env {
	t.Helper()
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	if _, err := e.eng.CreatePlan(e.ctx, e.project, "sync backoff", []PlanTask{
		{Name: "root", Spec: "the work", Class: "answer"},
	}); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return e
}

var unreachable = Completion{Error: "fetch: Network is unreachable"}

// TestSyncErrorRequeuesWithoutDelay: consecutive error completions grow
// the re-queued sync's not-before along infraRetryDelays (§7.1).
func TestSyncErrorRequeuesWithoutDelay(t *testing.T) {
	e := syncBackoffEnv(t)
	last := len(infraRetryDelays) - 1
	for i := 0; i < len(infraRetryDelays)+2; i++ {
		want := infraRetryDelays[min(i, last)]
		if got := e.syncAttempt(unreachable); got != want {
			t.Fatalf("error %d: delay = %s, want %s", i+1, got, want)
		}
		e.waitOutSync(want)
	}
}

// TestSyncRejectedRecordRequeuesWithoutDelay: a record the engine
// refuses is an error completion too (§7.1), whatever its outcome says.
func TestSyncRejectedRecordRequeuesWithoutDelay(t *testing.T) {
	for name, record := range map[string]string{
		"unreadable":      `nonsense`,
		"unknown outcome": `{"outcome":"odd"}`,
		"no merge commit": `{"outcome":"merged","pushed":"waiting"}`,
		"bad push state":  `{"outcome":"merged","merge_commit":"m1","pushed":"odd"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := syncBackoffEnv(t)
			for i := range 3 {
				want := infraRetryDelays[i]
				if got := e.syncAttempt(Completion{Result: record}); got != want {
					t.Fatalf("error %d: delay = %s, want %s", i+1, got, want)
				}
				e.waitOutSync(want)
			}
		})
	}
}

// TestSyncErrorBackoffResets: a sync that ends current, or merged and
// pushed, starts the error backoff over (§7.1).
func TestSyncErrorBackoffResets(t *testing.T) {
	for name, record := range map[string]string{
		"current":           `{"outcome":"current"}`,
		"merged and pushed": `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := syncBackoffEnv(t)
			for range 2 {
				e.waitOutSync(e.syncAttempt(unreachable))
			}
			if got := e.syncAttempt(Completion{Result: record}); got != 0 || e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status = 'queued'") != 0 {
				t.Fatalf("a settled sync re-queued, delay %s", got)
			}
			// The next moment the target is consumed queues a new sync.
			if _, err := e.eng.CreatePlan(e.ctx, e.project, "again", []PlanTask{
				{Name: "next", Spec: "more work", Class: "answer"},
			}); err != nil {
				t.Fatalf("create plan: %v", err)
			}
			if got := e.syncAttempt(unreachable); got != infraRetryDelays[0] {
				t.Errorf("delay after a settled sync = %s, want %s", got, infraRetryDelays[0])
			}
		})
	}
}

// TestSyncMixedRunBackoff: waiting, conflicting and behind-stack attempts
// keep the seconds-scale backoff, counted over their own unbroken run,
// and neither count toward nor reset the error backoff (§7.1).
func TestSyncMixedRunBackoff(t *testing.T) {
	for name, record := range map[string]string{
		"waiting":      `{"outcome":"merged","behind":1,"merge_commit":"m1","pushed":"waiting"}`,
		"conflict":     `{"outcome":"conflict","behind":1,"conflict_files":["a"]}`,
		"behind stack": `{"outcome":"behind stack","behind":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := syncBackoffEnv(t)
			steps := []struct {
				c    Completion
				want time.Duration
			}{
				{unreachable, infraRetryDelays[0]},
				{Completion{Result: record}, retryDelayFor(1)},
				{Completion{Result: record}, retryDelayFor(2)},
				{unreachable, infraRetryDelays[1]},
				{Completion{Result: record}, retryDelayFor(1)},
				{unreachable, infraRetryDelays[2]},
			}
			for i, s := range steps {
				got := e.syncAttempt(s.c)
				if got != s.want {
					t.Fatalf("step %d: delay = %s, want %s", i, got, s.want)
				}
				e.waitOutSync(got)
			}
		})
	}
}
