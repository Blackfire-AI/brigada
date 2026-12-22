package main

import (
	"bytes"
	"context"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The abandoned drain end to end (§8.3 "What shows it"): a private
// engine served in the test process, in a throwaway state directory, over
// an injected clock. Nothing here sleeps the 5 minutes, and the constant
// has no setting: the clock moves. The engine and runner locks are held
// by helper processes of this test binary (startStopHelper), as the other
// drain tests do, so no real engine or runner ever starts.

// drainClock is the engine's injected clock.
type drainClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *drainClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *drainClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// abandonedDrainFixture is the engine, its store, the client the tests
// read with and the clock.
type abandonedDrainFixture struct {
	state  string
	st     *store.Store
	eng    *engine.Engine
	client *api.Client
	clock  *drainClock
	job    int64
}

// newAbandonedDrainFixture serves a private engine on a throwaway state
// directory: one project, one leased job whose lease outlasts the test,
// and the helpers that hold the runner and engine locks.
func newAbandonedDrainFixture(t *testing.T) *abandonedDrainFixture {
	t.Helper()
	ctx := context.Background()
	f := &abandonedDrainFixture{
		state: testsupport.ShortStateDir(t),
		clock: &drainClock{now: time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)},
	}
	paths := lifecycle.PathsOf(f.state)
	f.st = openFreshStore(t, paths.Store)
	t.Cleanup(func() { f.st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	now := f.clock.Now().Format(engine.TimeLayout)
	far := f.clock.Now().Add(24 * time.Hour).Format(engine.TimeLayout)
	err := f.st.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/one.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, now, now); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO jobs (project_id, kind, key, mode, prompt, status, last_leased, lease_expires_at, created_at, updated_at)
			VALUES (1, 'review', 'review:1', 'fresh', 'look at it', 'leased', ?, ?, ?, ?)`, now, far, now, now)
		if err != nil {
			return err
		}
		f.job, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed the store: %v", err)
	}
	f.eng = engine.New(f.st, engine.Config{Now: f.clock.Now})
	if err := f.eng.RecordInstance(ctx, 4242, f.clock.Now()); err != nil {
		t.Fatalf("record the engine instance: %v", err)
	}
	srv, err := api.New(ctx, f.st, f.eng, nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatalf("listen on the test socket: %v", err)
	}
	server := httptest.NewUnstartedServer(http.Handler(srv.Handler()))
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	startStopHelper(t, "runner", f.state)
	startStopHelper(t, "engine", f.state)
	f.client = api.NewClient(paths.Socket, clientToken(t, f.state))
	return f
}

// advanceTo moves the clock to at in steps of 30 seconds, sweeping at
// each, as the engine's periodic sweep would.
func (f *abandonedDrainFixture) advanceTo(t *testing.T, at time.Time) {
	t.Helper()
	for f.clock.Now().Before(at) {
		next := f.clock.Now().Add(30 * time.Second)
		if next.After(at) {
			next = at
		}
		f.clock.set(next)
		if _, err := f.eng.Sweep(context.Background()); err != nil {
			t.Fatalf("sweep: %v", err)
		}
	}
}

// endJob ends the leased job by the expiry of its lease, 7 seconds from
// now, and returns the moment it ended.
func (f *abandonedDrainFixture) endJob(t *testing.T) time.Time {
	t.Helper()
	ended := f.clock.Now().Add(7 * time.Second)
	err := f.st.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE jobs SET lease_expires_at = ? WHERE id = ?", ended.Format(engine.TimeLayout), f.job)
		return err
	})
	if err != nil {
		t.Fatalf("expire the lease: %v", err)
	}
	f.advanceTo(t, ended.Add(time.Second))
	return ended
}

// entries is the engine's entries of the unscoped status and the engine
// pause's abandoned mark.
func (f *abandonedDrainFixture) entries(t *testing.T) (items []engine.NeedsYouItem, abandoned bool) {
	t.Helper()
	st, err := f.client.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, n := range st.NeedsYou {
		if n.Kind == "engine" {
			items = append(items, n)
		}
	}
	for _, p := range st.Pauses {
		if p.ProjectID == 0 {
			abandoned = p.Abandoned
		}
	}
	return items, abandoned
}

// TestAbandonedDrainStopClientChild is the stop client of the killed
// drain: a child of the test binary that runs `brigada stop --engine
// --drain` against the state directory the parent names.
func TestAbandonedDrainStopClientChild(t *testing.T) {
	state := os.Getenv("BRIGADA_ABANDONED_DRAIN_STATE")
	if state == "" {
		return
	}
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	os.Exit(code)
}

// TestKilledDrainStopRaisesTheEntryFiveMinutesAfterTheDrain (acceptance
// 13): a `stop --engine --drain` killed with SIGKILL while it waits leaves
// the pause; with a leased job holding the drain there is no entry however
// long it lasts, and the entry appears 5 minutes after the job ends.
func TestKilledDrainStopRaisesTheEntryFiveMinutesAfterTheDrain(t *testing.T) {
	f := newAbandonedDrainFixture(t)
	home := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self, "-test.run=^TestAbandonedDrainStopClientChild$")
	child.Env = append(os.Environ(), "BRIGADA_ABANDONED_DRAIN_STATE="+f.state,
		"HOME="+home, "XDG_CONFIG_HOME="+home, "XDG_STATE_HOME="+home)
	var childOut bytes.Buffer
	child.Stdout, child.Stderr = &childOut, &childOut
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { child.Wait(); close(exited) }()
	t.Cleanup(func() { child.Process.Kill(); <-exited })

	// The client has paused the engine and waits on the leased job.
	deadline := time.Now().Add(120 * time.Second)
	for drainPause(t, f.st) != engine.PauseOriginDrain {
		select {
		case <-exited:
			t.Fatalf("the stop client exited before it paused the engine: %s", childOut.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stop client never paused the engine: %s", childOut.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(60 * time.Second):
		t.Fatal("the killed stop client did not exit")
	}
	if origin := drainPause(t, f.st); origin != engine.PauseOriginDrain {
		t.Fatalf("after the kill the engine pause has origin %q, want the drain's left standing", origin)
	}
	if lifecycle.EnginePid(lifecycle.PathsOf(f.state).Lock) == 0 {
		t.Fatal("the killed client stopped the engine")
	}

	// 10 minutes with the job leased: the drain is not abandoned.
	f.advanceTo(t, f.clock.Now().Add(10*time.Minute))
	if items, abandoned := f.entries(t); len(items) != 0 || abandoned {
		t.Fatalf("with the job still leased: entries %+v, abandoned %v", items, abandoned)
	}

	ended := f.endJob(t)
	f.advanceTo(t, ended.Add(5*time.Minute-time.Second))
	if items, abandoned := f.entries(t); len(items) != 0 || abandoned {
		t.Fatalf("4m59s after the drain: entries %+v, abandoned %v", items, abandoned)
	}
	f.advanceTo(t, ended.Add(5*time.Minute))
	items, abandoned := f.entries(t)
	if len(items) != 1 || !abandoned {
		t.Fatalf("5m after the drain: entries %+v, abandoned %v, want the one entry and the mark", items, abandoned)
	}
	if n := items[0]; n.State != "abandoned_drain" || !strings.Contains(n.Reason, "never stopped it; 1 queued job held: `brigada start` or `brigada resume`") {
		t.Errorf("the entry = %+v", n)
	}

	// The surfaces show it from the same status.
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"status", "--no-start", "--state-dir", f.state}, &out, &errb); code != 0 {
		t.Fatalf("status: code %d, err %q", code, errb.String())
	}
	for _, want := range []string{"(drain, abandoned)", "engine abandoned_drain: a drain paused the engine at "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status = %q, lacks %q", out.String(), want)
		}
	}
	out.Reset()
	if code := run(context.Background(), []string{"status", "--json", "--no-start", "--state-dir", f.state}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"abandoned": true`) {
		t.Errorf("status --json: code %d, out %q, want abandoned true", code, out.String())
	}
}

// TestNormalDrainThenStartShowsNoEntry (acceptance 14): a `stop --engine
// --drain` that finishes, followed by a start, leaves no entry, also after
// the clock moves past 5 minutes.
func TestNormalDrainThenStartShowsNoEntry(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f := newAbandonedDrainFixture(t)
	f.endJob(t)
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", f.state}, &out, &errb)
	if code != 0 || errb.String() != "" || !strings.Contains(out.String(), "engine drained") || !strings.Contains(out.String(), "engine stopped") {
		t.Fatalf("stop: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if origin := drainPause(t, f.st); origin != engine.PauseOriginDrain {
		t.Fatalf("after the stop the pause has origin %q, want the drain's", origin)
	}
	// The next start: the helpers stand for the runner and engine it
	// brings up, and `start` lifts the drain pause.
	startStopHelper(t, "runner", f.state)
	startStopHelper(t, "engine", f.state)
	startCode, startOut, startErrs := startDo("--state-dir", f.state)
	if startCode != 0 || !strings.Contains(startOut, "engine resumed: the drain pause is lifted") || startErrs != "" {
		t.Fatalf("start: code=%d out=%q err=%q", startCode, startOut, startErrs)
	}
	if origin := drainPause(t, f.st); origin != "" {
		t.Fatalf("the pause still stands with origin %q after the start", origin)
	}
	f.advanceTo(t, f.clock.Now().Add(10*time.Minute))
	if items, abandoned := f.entries(t); len(items) != 0 || abandoned {
		t.Fatalf("after the start and 10 minutes: entries %+v, abandoned %v", items, abandoned)
	}
}
