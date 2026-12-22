package lifecycle_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// steppedClock is an engine clock that moves only when the test steps
// it, so no idle time passes while the test sets its scene.
type steppedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *steppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *steppedClock) step(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

// TestOpenLeaseRequestKeepsTheEngineUpForAForemansReset runs the engine
// role in-process (§13): with no live job and an event held by the
// foreman's usage limit, the lease request an idle runner holds open
// keeps the engine up past the idle time, so the reset (§4.4) finds it
// running and the held event gets its turn.
func TestOpenLeaseRequestKeepsTheEngineUpForAForemansReset(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	p := lifecycle.PathsOf(state)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, p.Store)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	defer st.Close()
	const idle = 10 * time.Minute
	clock := &steppedClock{now: time.Date(2026, 10, 13, 1, 0, 0, 0, time.UTC)}
	reset := clock.Now().Add(time.Hour)
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		const ts = "2026-10-13T00:00:00.000000000Z"
		until := reset.Format("2006-01-02T15:04:05.000000000Z07:00")
		for _, q := range []string{
			`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, foreman_limited, created_at, updated_at)
				VALUES (1, 'https://example.invalid/r.git', 'main', '{}', 'claude', 'sonnet', ?2, ?1, ?1)`,
			`INSERT INTO jobs (id, project_id, kind, key, mode, prompt, status, error_kind, created_at, updated_at)
				VALUES (1, 1, 'foreman', 'foreman:1', 'session', 'wake', 'failed', 'limit', ?1, ?1)`,
			`INSERT INTO events (id, kind, project_id, job_id, payload, created_at)
				VALUES (1, 'foreman_limited', 1, 1, json_object('until', ?2), ?1)`,
			`INSERT INTO events (id, kind, project_id, payload, created_at)
				VALUES (2, 'task_failed', 1, '{"status":"needs_foreman","reason":"exit 1"}', ?1)`,
			`INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (2, 1, 'pending')`,
		} {
			if _, err := tx.Exec(q, ts, until); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the limited foreman: %v", err)
	}

	exited := make(chan error, 1)
	go func() {
		exited <- lifecycle.Run(ctx, lifecycle.Config{
			StateDir: state, Notify: "none", Now: clock.Now,
			Idle: idle, IdleTick: 10 * time.Millisecond,
		})
	}()
	// wait polls cond between steps of the engine's clock; the engine
	// leaving in the meantime is the failure this test is about.
	wait := func(what string, step time.Duration, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); !cond(); time.Sleep(20 * time.Millisecond) {
			select {
			case err := <-exited:
				t.Fatalf("the engine exited (%v) at %s while waiting for %s", err, clock.Now(), what)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s at %s", what, clock.Now())
			}
			clock.step(step)
		}
	}
	read := func(query string) (v string) {
		t.Helper()
		if err := st.View(ctx, func(tx *sql.Tx) error { return tx.QueryRow(query).Scan(&v) }); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read %q: %v", query, err)
		}
		return v
	}

	wait("the engine to answer", 0, func() bool { return api.NewClient(p.Socket, "").Health(ctx) == nil })
	_, secret, err := lifecycle.TokenForRole(p.Tokens, "runner")
	if err != nil {
		t.Fatalf("read the runner token: %v", err)
	}
	runner := api.NewClient(p.Socket, secret)
	if err := runner.Register(ctx, nil, 1); err != nil {
		t.Fatalf("register the runner: %v", err)
	}
	// The runner's loop: one lease request open at a time, none granted,
	// since the runner offers no agent.
	seen := read("SELECT last_seen_at FROM runners")
	clock.step(time.Second)
	leases := make(chan struct{})
	go func() {
		defer close(leases)
		for ctx.Err() == nil {
			if _, err := runner.Lease(ctx, 30*time.Second, []string{"claude"}, nil); err != nil {
				return
			}
		}
	}()
	defer func() { cancel(); <-leases }()
	wait("the lease request to open", 0, func() bool { return read("SELECT last_seen_at FROM runners") != seen })

	past := clock.Now().Add(3 * idle)
	wait("the idle time to pass", time.Minute, func() bool { return clock.Now().After(past) })
	if got := read("SELECT COUNT(*) FROM jobs"); got != "1" {
		t.Fatalf("jobs before the reset = %s, want only the limited turn", got)
	}
	wait("the reset to queue the held event's turn", time.Minute, func() bool {
		return read("SELECT COUNT(*) FROM jobs WHERE kind = 'foreman' AND status = 'queued'") == "1"
	})
	if now := clock.Now(); now.Before(reset) {
		t.Errorf("the turn was queued at %s, before the reset %s", now, reset)
	}
	cancel()
	if err := <-exited; err != nil {
		t.Errorf("stop the engine: %v", err)
	}
}
