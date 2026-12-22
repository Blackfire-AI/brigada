package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestStopHelperProcess re-execs the test binary as a lock-owning child: a
// runner (BRIGADA_STOP_HELPER=runner) or an engine (=engine) that holds its
// lock until SIGTERM, without needing a real engine or vendor CLI.
func TestStopHelperProcess(t *testing.T) {
	role := os.Getenv("BRIGADA_STOP_HELPER")
	if role == "" {
		return
	}
	state := os.Getenv("BRIGADA_STOP_STATE")
	switch role {
	case "runner":
		// The parent probes this lock with runnerstate.Running while it
		// waits for us, and the probe's non-blocking flock refuses a
		// single attempt for an instant, as the engine's does below.
		// Retry past it, and say why on failure.
		var release func()
		var err error
		for stop := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if release, err = runnerstate.Acquire(filepath.Join(state, "runner")); err == nil || !time.Now().Before(stop) {
				break
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "runner helper:", err)
			os.Exit(11)
		}
		defer release()
		if err := runnerstate.Publish(filepath.Join(state, "runner"), nil); err != nil {
			os.Exit(12)
		}
	case "engine":
		// The parent probes this lock with EnginePid while it waits for
		// us, and the probe's shared flock refuses a single attempt for
		// an instant; a loaded host stretches that instant. Retry past
		// it, and say why on failure: the parent shows our output.
		var lock *lifecycle.Lock
		var err error
		for stop := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if lock, err = lifecycle.AcquireLock(lifecycle.PathsOf(state).Lock); err == nil || !time.Now().Before(stop) {
				break
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "engine helper:", err)
			os.Exit(13)
		}
		defer lock.Release()
	}
	for {
		time.Sleep(time.Hour)
	}
}

// startStopHelper runs a helper holding the lock of role and returns its pid
// once the lock is observable. The child is reaped in the background.
func startStopHelper(t *testing.T, role, state string) int {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestStopHelperProcess$")
	cmd.Env = append(os.Environ(), "BRIGADA_STOP_HELPER="+role, "BRIGADA_STOP_STATE="+state)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-exited
	})

	// 60s holds on a loaded race runner; a test deadline caps it, minus a
	// small margin so this loop can still observe the helper exiting.
	bound := 60 * time.Second
	if d, ok := t.Deadline(); ok {
		const margin = time.Second
		if rem := time.Until(d); rem < bound {
			bound = rem - margin
		}
	}
	if bound < 0 {
		bound = 0
	}
	stopAt := time.Now().Add(bound)

	start := time.Now()
	poll := 10 * time.Millisecond
	for {
		// A helper that dies before taking its lock fails at once.
		select {
		case <-exited:
			t.Fatalf("%s helper exited before taking its lock: %v; output:\n%s", role, cmd.ProcessState, out.String())
		default:
		}
		switch role {
		case "runner":
			if rec, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running && rec.PID == cmd.Process.Pid && fileExists(filepath.Join(state, "runner", "runner.json")) {
				return cmd.Process.Pid
			}
		case "engine":
			if lifecycle.EnginePid(lifecycle.PathsOf(state).Lock) == cmd.Process.Pid {
				return cmd.Process.Pid
			}
		}
		if !time.Now().Before(stopAt) {
			// Kill and reap first: the buffer is only safe to read
			// after exited closes.
			cmd.Process.Kill()
			<-exited
			t.Fatalf("%s helper did not take its lock within %v; output:\n%s", role, time.Since(start), out.String())
		}
		time.Sleep(poll)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func stopDo(t *testing.T, state string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), append([]string{"stop", "--state-dir", state}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func TestStopRunningRunner(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	pid := startStopHelper(t, "runner", state)
	code, out, errs := stopDo(t, state)
	if code != 0 || strings.TrimSpace(out) != "runner stopped (pid "+strconv.Itoa(pid)+")" || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if _, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running {
		t.Fatal("runner still holds its lock")
	}
	code, out, _ = stopDo(t, state)
	if code != 0 || !strings.Contains(out, "no runner running") {
		t.Fatalf("second stop: code=%d out=%q", code, out)
	}
}

func TestStopNoRunner(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	code, out, errs := stopDo(t, state)
	if code != 0 || strings.TrimSpace(out) != "no runner running" || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	code, out, _ = stopDo(t, state, "--engine")
	if code != 0 || !strings.Contains(out, "no engine running") {
		t.Fatalf("--engine with none: code=%d out=%q", code, out)
	}
}

// A record left by a dead runner names a pid that may now belong to any
// process: it is cleared and reported, and that process is left alone.
func TestStopStaleRecordSignalsNobody(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { other.Wait(); close(exited) }()
	t.Cleanup(func() {
		other.Process.Kill()
		<-exited
	})
	dir := filepath.Join(state, "runner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pid := strconv.Itoa(other.Process.Pid)
	if err := os.WriteFile(filepath.Join(dir, "runner.lock"), []byte(pid+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runner.json"), []byte(`{"pid":`+pid+`,"agents":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := stopDo(t, state)
	if code != 0 || !strings.Contains(out, "stale runner record (pid "+pid+")") || !strings.Contains(out, "no runner running") || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if fileExists(filepath.Join(dir, "runner.json")) {
		t.Error("stale runner.json kept")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "runner.lock")); strings.TrimSpace(string(data)) != "" {
		t.Errorf("stale pid kept in runner.lock: %q", data)
	}
	time.Sleep(100 * time.Millisecond)
	if !processAlive(other.Process.Pid) {
		t.Fatal("the unrelated process was signalled")
	}
	select {
	case <-exited:
		t.Fatal("the unrelated process exited")
	default:
	}
	if code, out, _ = stopDo(t, state); code != 0 || strings.TrimSpace(out) != "no runner running" {
		t.Fatalf("after cleanup: code=%d out=%q", code, out)
	}
}

// TestTerminateRecycledPidSignalsNobody pins the recycled-pid guard: when
// holds reports the lock free, the pid may now belong to any process, so
// terminate signals nobody and reports it sent nothing — even while a live
// process sits on that pid.
func TestTerminateRecycledPidSignalsNobody(t *testing.T) {
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { other.Wait(); close(exited) }()
	t.Cleanup(func() {
		other.Process.Kill()
		<-exited
	})
	stopped, err := terminate(context.Background(), other.Process.Pid, func() bool { return false })
	if stopped || err != nil {
		t.Fatalf("terminate = (%v, %v), want (false, nil): the lock is not held", stopped, err)
	}
	if !processAlive(other.Process.Pid) {
		t.Fatal("the unrelated process was signalled")
	}
	select {
	case <-exited:
		t.Fatal("the unrelated process exited")
	default:
	}
}

// TestTerminateHeldLockDeadPidReportsNotRunning pins the lock-held,
// record-dead case: holds reports the lock held but the pid names no live
// process, so the SIGTERM finds ESRCH and terminate reports it sent
// nothing, without error.
func TestTerminateHeldLockDeadPidReportsNotRunning(t *testing.T) {
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	pid := other.Process.Pid
	if err := other.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	other.Wait() // reap, so the pid names no live process
	stopped, err := terminate(context.Background(), pid, func() bool { return true })
	if stopped || err != nil {
		t.Fatalf("terminate = (%v, %v), want (false, nil): the pid is dead (ESRCH)", stopped, err)
	}
}

func TestStopEngine(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	runnerPid := startStopHelper(t, "runner", state)
	enginePid := startStopHelper(t, "engine", state)

	// Without --engine the engine is left alone.
	code, out, errs := stopDo(t, state)
	if code != 0 || !strings.Contains(out, "runner stopped (pid "+strconv.Itoa(runnerPid)+")") || strings.Contains(out, "engine") || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if lifecycle.EnginePid(lifecycle.PathsOf(state).Lock) != enginePid {
		t.Fatal("engine stopped without --engine")
	}
	code, out, errs = stopDo(t, state, "--engine")
	if code != 0 || !strings.Contains(out, "no runner running") || !strings.Contains(out, "engine stopped (pid "+strconv.Itoa(enginePid)+")") || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if pid := lifecycle.EnginePid(lifecycle.PathsOf(state).Lock); pid != 0 {
		t.Fatalf("engine pid %d still holds the lock", pid)
	}
}

func TestStopRejectsArguments(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"stop", "now"}, &out, &errb); code != 2 {
		t.Fatalf("code=%d err=%q", code, errb.String())
	}
}

// TestStopDrainNeedsEngine: --drain without --engine is refused with a
// clear error (§8.3).
func TestStopDrainNeedsEngine(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"stop", "--drain"}, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "--drain pauses the engine and waits out its jobs") {
		t.Fatalf("code=%d err=%q, want the --engine requirement", code, errb.String())
	}
}

// drainTestEnv is the `stop --engine --drain` fixture: an in-process
// API served on the state directory's own socket over a store holding
// one project and one running foreman job, a runner helper holding the
// runner lock and an engine helper holding the engine lock. The API
// server stands in for the engine's client surface; the helpers stand
// in for its processes.
func drainTestEnv(t *testing.T) (state string, st *store.Store, jobID int64) {
	t.Helper()
	state = testsupport.ShortStateDir(t)
	st, jobID = drainTestEnvAt(t, state, func(h http.Handler) http.Handler { return h })
	return state, st, jobID
}

// drainTestEnvAt builds drainTestEnv's fixture in the existing state
// directory state, with the API's handler passed through wrap.
func drainTestEnvAt(t *testing.T, state string, wrap func(http.Handler) http.Handler) (st *store.Store, jobID int64) {
	t.Helper()
	ctx := context.Background()
	paths := lifecycle.PathsOf(state)
	st = openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	err := st.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/one.git', 'main', '{}', 'claude', 'sonnet', '2026-11-09T00:00:00Z', '2026-11-09T00:00:00Z')`); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO jobs (project_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (1, 'foreman', 'foreman:1', 'session', 'wake up', 'running', '2026-11-09T00:00:00Z', '2026-11-09T00:00:00Z')`)
		if err != nil {
			return err
		}
		jobID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed the store: %v", err)
	}
	srv, err := api.New(ctx, st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatalf("listen on the test socket: %v", err)
	}
	server := httptest.NewUnstartedServer(wrap(srv.Handler()))
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	startStopHelper(t, "runner", state)
	startStopHelper(t, "engine", state)
	return st, jobID
}

// drainPause reads the engine's standing pause, if one stands: its
// origin, else the empty string.
func drainPause(t *testing.T, st *store.Store) string {
	t.Helper()
	var origin string
	err := st.View(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT origin FROM pauses WHERE ended_at IS NULL AND project_id IS NULL`).Scan(&origin)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read the engine's pause: %v", err)
	}
	return origin
}

// TestStopEngineDrain: the drain pauses the engine, waits while the
// running job holds it — naming the job — and stops the runner and the
// engine once the job ends (§8.3).
func TestStopEngineDrain(t *testing.T) {
	state, st, job := drainTestEnv(t)
	finish := time.AfterFunc(3*drainPollInterval, func() {
		if err := st.Update(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE jobs SET status = 'done', updated_at = '2026-11-09T00:01:00Z' WHERE id = ?`, job)
			return err
		}); err != nil {
			t.Errorf("finish the job: %v", err)
		}
	})
	defer finish.Stop()
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	if code != 0 || errb.String() != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	for _, want := range []string{
		"engine paused for the drain",
		fmt.Sprintf("draining: job %d (foreman, running)", job),
		"engine drained",
		"runner stopped",
		"engine stopped",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout %q lacks %q", out.String(), want)
		}
	}
	// The drain's pause outlives the stop: stored, it waits for
	// `brigada start` to lift it (§8.3).
	if origin := drainPause(t, st); origin != engine.PauseOriginDrain {
		t.Fatalf("the standing engine pause has origin %q, want drain", origin)
	}
}

// TestStopEngineDrainOverUserPause: over a user's pause the origin
// stays the user's (§8.3), and the drain still waits the jobs out.
func TestStopEngineDrainOverUserPause(t *testing.T) {
	state, st, job := drainTestEnv(t)
	client := api.NewClient(lifecycle.PathsOf(state).Socket, clientToken(t, state))
	if _, err := client.Pause(context.Background(), "", engine.PauseOriginUser); err != nil {
		t.Fatalf("pause the engine: %v", err)
	}
	finish := time.AfterFunc(2*drainPollInterval, func() {
		if err := st.Update(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE jobs SET status = 'done', updated_at = '2026-11-09T00:01:00Z' WHERE id = ?`, job)
			return err
		}); err != nil {
			t.Errorf("finish the job: %v", err)
		}
	})
	defer finish.Stop()
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	if code != 0 || errb.String() != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "engine already paused (origin user)") || !strings.Contains(out.String(), "engine drained") {
		t.Fatalf("stdout=%q, want the user's origin named and the drain finished", out.String())
	}
	if origin := drainPause(t, st); origin != engine.PauseOriginUser {
		t.Fatalf("the standing engine pause has origin %q, want the user's", origin)
	}
}

// TestStopEngineDrainInterrupted: interrupting the wait stops nothing
// and leaves the pause in place, and says so (§8.3); `brigada start`
// then lifts the drain pause, the engine still up.
func TestStopEngineDrainInterrupted(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state, st, _ := drainTestEnv(t)
	runnerDir := filepath.Join(state, "runner")
	before, running, err := runnerstate.Running(runnerDir)
	if err != nil || !running {
		t.Fatalf("the runner helper is not running: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(3*drainPollInterval, cancel)
	var out, errb bytes.Buffer
	code := run(ctx, []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	if code != 1 {
		t.Fatalf("code=%d out=%q err=%q, want the interrupt's exit 1", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "drain interrupted: nothing stopped; the engine stays paused (origin drain); `brigada start` lifts it") {
		t.Fatalf("stdout=%q, want the interruption said", out.String())
	}
	if origin := drainPause(t, st); origin != engine.PauseOriginDrain {
		t.Fatalf("the standing engine pause has origin %q, want drain", origin)
	}
	if rec, running, _ := runnerstate.Running(runnerDir); !running || rec.PID != before.PID {
		t.Fatal("the drain's interrupt stopped the runner")
	}
	if pid := lifecycle.EnginePid(lifecycle.PathsOf(state).Lock); pid == 0 {
		t.Fatal("the drain's interrupt stopped the engine")
	}
	// The engine still up after the interrupted drain: `brigada start`
	// lifts the drain pause (§8.3).
	startCode, startOut, startErrs := startDo("--state-dir", state)
	if startCode != 0 || !strings.Contains(startOut, "engine resumed: the drain pause is lifted") || startErrs != "" {
		t.Fatalf("start after the interrupt: code=%d out=%q err=%q", startCode, startOut, startErrs)
	}
	if origin := drainPause(t, st); origin != "" {
		t.Fatalf("the engine pause still stands with origin %q, want it lifted", origin)
	}
}

// clientToken reads the state directory's client token secret, for the
// fixtures that drive the in-process API directly.
func clientToken(t *testing.T, state string) string {
	t.Helper()
	_, secret, err := lifecycle.TokenForRole(lifecycle.PathsOf(state).Tokens, "client")
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// TestWaitDrainedWaitsForATurnOfNoProject: a running turn of a role bound
// to no project holds the drain wait, is named in its draining line like
// any job, and the wait ends once the turn is done (§8.3). It calls
// waitDrained against an in-process API; no engine starts or stops.
func TestWaitDrainedWaitsForATurnOfNoProject(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	ctx := context.Background()
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	var job int64
	err := st.Update(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (NULL, NULL, 'role', 'role:1', 'session', 'a turn', 'running', '2026-11-09T00:00:00Z', '2026-11-09T00:00:00Z')`)
		if err != nil {
			return err
		}
		job, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed the store: %v", err)
	}
	srv, err := api.New(ctx, st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatalf("listen on the test socket: %v", err)
	}
	server := httptest.NewUnstartedServer(srv.Handler())
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	client := api.NewClient(paths.Socket, clientToken(t, state))
	if _, err := client.Pause(ctx, "", engine.PauseOriginDrain); err != nil {
		t.Fatalf("pause the engine: %v", err)
	}
	// The turn ends only after the wait has named it, however slow the host.
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() { done <- waitDrained(ctx, client, engine.PauseOriginDrain, &out, &errb) }()
	deadline := time.Now().Add(2 * time.Minute)
	for !strings.Contains(out.String(), fmt.Sprintf("draining: job %d (role, running)", job)) {
		select {
		case code := <-done:
			t.Fatalf("the wait ended (code %d) while the turn ran; out=%q err=%q", code, out.String(), errb.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the wait never named the turn: out=%q", out.String())
		}
	}
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE jobs SET status = 'done', updated_at = '2026-11-09T00:01:00Z' WHERE id = ?`, job)
		return err
	}); err != nil {
		t.Fatalf("finish the turn: %v", err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("waitDrained = %d, err=%q", code, errb.String())
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("the wait did not end after the turn was done")
	}
}

// drainHelperPids reads the runner and engine helper pids once their
// locks are held, for the tests that assert a refusal stopped neither.
func drainHelperPids(t *testing.T, state string) (runnerPid, enginePid int) {
	t.Helper()
	rec, running, err := runnerstate.Running(filepath.Join(state, "runner"))
	if err != nil || !running {
		t.Fatalf("the runner helper is not running: %v", err)
	}
	enginePid = lifecycle.EnginePid(lifecycle.PathsOf(state).Lock)
	if enginePid <= 0 {
		t.Fatal("the engine helper does not hold its lock")
	}
	return rec.PID, enginePid
}

// drainStopsNothing asserts the runner and engine helpers still hold
// their locks and live: a drain refusal signalled neither.
func drainStopsNothing(t *testing.T, state string, runnerPid, enginePid int) {
	t.Helper()
	if rec, running, _ := runnerstate.Running(filepath.Join(state, "runner")); !running || rec.PID != runnerPid {
		t.Fatal("the drain refusal stopped the runner")
	}
	if !processAlive(runnerPid) {
		t.Fatal("the runner helper was signalled")
	}
	if pid := lifecycle.EnginePid(lifecycle.PathsOf(state).Lock); pid != enginePid {
		t.Fatalf("the engine lock reads pid %d, want the helper's %d", pid, enginePid)
	}
	if !processAlive(enginePid) {
		t.Fatal("the engine helper was signalled")
	}
}

// drainWaitFor polls out for want while the drain runs in done, failing
// fast if the drain ends first and giving up only at a deadline a real
// hang alone trips — never on the host's speed.
func drainWaitFor(t *testing.T, out *syncBuffer, done <-chan int, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for !strings.Contains(out.String(), want) {
		select {
		case code := <-done:
			t.Fatalf("the drain ended (code %d) before %q; out=%q", code, want, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the drain never showed %q; out=%q", want, out.String())
		}
	}
}

// drainEnd waits for the drain goroutine to return its exit code.
func drainEnd(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(2 * time.Minute):
		t.Fatal("the drain did not end")
		return 0
	}
}

// TestStopEngineDrainPauseLifted: a pause lifted while the drain waits
// stops nothing — the runner and the engine keep their locks and their
// processes — and the drain says the pause was lifted and to run again
// (§8.3).
func TestStopEngineDrainPauseLifted(t *testing.T) {
	state, st, job := drainTestEnv(t)
	runnerPid, enginePid := drainHelperPids(t, state)
	client := api.NewClient(lifecycle.PathsOf(state).Socket, clientToken(t, state))
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	}()
	drainWaitFor(t, &out, done, fmt.Sprintf("draining: job %d (foreman, running)", job))
	if _, err := client.Resume(context.Background(), ""); err != nil {
		t.Fatalf("lift the pause: %v", err)
	}
	if code := drainEnd(t, done); code != 1 {
		t.Fatalf("code=%d out=%q err=%q, want the lifted pause's exit 1", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "the engine's pause was lifted while the drain waited; nothing stopped") {
		t.Fatalf("stdout=%q, want the lifted pause said", out.String())
	}
	for _, absent := range []string{"engine drained", "runner stopped", "engine stopped"} {
		if strings.Contains(out.String(), absent) {
			t.Fatalf("stdout=%q, want no %q after a lifted pause", out.String(), absent)
		}
	}
	drainStopsNothing(t, state, runnerPid, enginePid)
	if origin := drainPause(t, st); origin != "" {
		t.Fatalf("the pause still stands with origin %q, want it lifted", origin)
	}
}

// TestStopEngineDrainInterruptedOverReplacedPause: a user's pause that
// replaces the drain's during the wait owns the interrupt line — it names
// `brigada resume`, the lift of the origin standing then, not `brigada
// start` (§8.3).
func TestStopEngineDrainInterruptedOverReplacedPause(t *testing.T) {
	state, st, job := drainTestEnv(t)
	runnerPid, enginePid := drainHelperPids(t, state)
	client := api.NewClient(lifecycle.PathsOf(state).Socket, clientToken(t, state))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	}()
	drainWaitFor(t, &out, done, fmt.Sprintf("draining: job %d (foreman, running)", job))
	if res, err := client.Pause(ctx, "", engine.PauseOriginUser); err != nil || res.Origin != engine.PauseOriginUser {
		t.Fatalf("replace the drain's pause: res=%+v err=%v", res, err)
	}
	// A second running job changes the draining line, so the look that
	// names it has also read the user's origin — the interrupt after it
	// cannot race the replacement.
	var job2 int64
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO jobs (project_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (1, 'foreman', 'foreman:2', 'session', 'wake up again', 'running', '2026-11-09T00:00:00Z', '2026-11-09T00:00:00Z')`)
		if err != nil {
			return err
		}
		job2, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed the second job: %v", err)
	}
	drainWaitFor(t, &out, done, fmt.Sprintf("job %d (foreman, running)", job2))
	cancel()
	if code := drainEnd(t, done); code != 1 {
		t.Fatalf("code=%d out=%q err=%q, want the interrupt's exit 1", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "drain interrupted: nothing stopped; the engine stays paused (origin user); `brigada resume` lifts it") {
		t.Fatalf("stdout=%q, want the user's lift named", out.String())
	}
	if strings.Contains(out.String(), "`brigada start` lifts it") {
		t.Fatalf("stdout=%q, want no drain lift over a user's pause", out.String())
	}
	drainStopsNothing(t, state, runnerPid, enginePid)
	if origin := drainPause(t, st); origin != engine.PauseOriginUser {
		t.Fatalf("the standing pause has origin %q, want the user's", origin)
	}
}

// TestStopEngineDrainInterruptedOverUserPause: a user's pause that stood
// before the drain owns the interrupt line too — it names `brigada
// resume`, not `brigada start` (§8.3).
func TestStopEngineDrainInterruptedOverUserPause(t *testing.T) {
	state, st, job := drainTestEnv(t)
	runnerPid, enginePid := drainHelperPids(t, state)
	client := api.NewClient(lifecycle.PathsOf(state).Socket, clientToken(t, state))
	if _, err := client.Pause(context.Background(), "", engine.PauseOriginUser); err != nil {
		t.Fatalf("pause the engine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	}()
	drainWaitFor(t, &out, done, fmt.Sprintf("draining: job %d (foreman, running)", job))
	cancel()
	if code := drainEnd(t, done); code != 1 {
		t.Fatalf("code=%d out=%q err=%q, want the interrupt's exit 1", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "engine already paused (origin user)") {
		t.Fatalf("stdout=%q, want the user's origin named", out.String())
	}
	if !strings.Contains(out.String(), "drain interrupted: nothing stopped; the engine stays paused (origin user); `brigada resume` lifts it") {
		t.Fatalf("stdout=%q, want the user's lift named", out.String())
	}
	if strings.Contains(out.String(), "`brigada start` lifts it") {
		t.Fatalf("stdout=%q, want no drain lift over a user's pause", out.String())
	}
	drainStopsNothing(t, state, runnerPid, enginePid)
	if origin := drainPause(t, st); origin != engine.PauseOriginUser {
		t.Fatalf("the standing pause has origin %q, want the user's", origin)
	}
}

// TestStopEngineDrainSilentEngine: an engine that holds its lock but never
// answers the health probe stops nothing — neither the runner nor the
// engine — and the refusal names the pid and the stop that cuts (§8.3).
// The plain `stop --engine` afterwards still stops both, unchanged.
func TestStopEngineDrainSilentEngine(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	release := make(chan struct{})
	st, _ := drainTestEnvAt(t, state, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/health" {
				<-release
			}
			h.ServeHTTP(w, r)
		})
	})
	// Registered after the fixture's own cleanups, so it runs before the
	// server closes and unblocks the held health handlers.
	t.Cleanup(func() { close(release) })
	oldWait, oldPoll := drainHealthWait, drainPollInterval
	drainHealthWait, drainPollInterval = time.Second, 10*time.Millisecond
	t.Cleanup(func() { drainHealthWait, drainPollInterval = oldWait, oldPoll })
	runnerPid, enginePid := drainHelperPids(t, state)
	code, out, errs := stopDo(t, state, "--engine", "--drain")
	if code != 1 {
		t.Fatalf("code=%d out=%q err=%q, want the silent engine's exit 1", code, out, errs)
	}
	if !strings.Contains(errs, fmt.Sprintf("pid %d", enginePid)) ||
		!strings.Contains(errs, "holds its lock but does not answer") ||
		!strings.Contains(errs, "brigada stop --engine") {
		t.Fatalf("stderr=%q, want the pid, the silence and the cutting stop named", errs)
	}
	drainStopsNothing(t, state, runnerPid, enginePid)
	if origin := drainPause(t, st); origin != "" {
		t.Fatalf("the silent engine was paused with origin %q, want no pause", origin)
	}
	// Without --drain the stop is unchanged: it stops both by their locks.
	code, out, errs = stopDo(t, state, "--engine")
	if code != 0 || errs != "" || !strings.Contains(out, "runner stopped") || !strings.Contains(out, "engine stopped") {
		t.Fatalf("plain stop: code=%d out=%q err=%q", code, out, errs)
	}
}

// TestStopEngineDrainSlowHealth: a first health answer too late for the
// probe's timeout must not skip the drain — a retry answers in time and
// the drain runs as usual (§8.3). The first answer is held until the retry
// arrives, so it is late by construction, never by the host's speed.
func TestStopEngineDrainSlowHealth(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	var calls atomic.Int32
	retried := make(chan struct{})
	var once sync.Once
	st, job := drainTestEnvAt(t, state, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/health" {
				if calls.Add(1) == 1 {
					<-retried
				} else {
					once.Do(func() { close(retried) })
				}
			}
			h.ServeHTTP(w, r)
		})
	})
	t.Cleanup(func() { once.Do(func() { close(retried) }) })
	oldWait, oldPoll := drainHealthWait, drainPollInterval
	drainHealthWait, drainPollInterval = 30*time.Second, 10*time.Millisecond
	t.Cleanup(func() { drainHealthWait, drainPollInterval = oldWait, oldPoll })
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(context.Background(), []string{"stop", "--engine", "--drain", "--state-dir", state}, &out, &errb)
	}()
	drainWaitFor(t, &out, done, fmt.Sprintf("draining: job %d (foreman, running)", job))
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE jobs SET status = 'done', updated_at = '2026-11-09T00:01:00Z' WHERE id = ?`, job)
		return err
	}); err != nil {
		t.Fatalf("finish the job: %v", err)
	}
	if code := drainEnd(t, done); code != 0 || errb.String() != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	for _, want := range []string{"engine paused for the drain", "engine drained", "runner stopped", "engine stopped"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout %q lacks %q", out.String(), want)
		}
	}
	if origin := drainPause(t, st); origin != engine.PauseOriginDrain {
		t.Fatalf("the standing pause has origin %q, want drain", origin)
	}
}

// TestStopEngineDrainNoEngine: with no engine — its lock free — the drain
// waits on nothing and the stop proceeds as `stop --engine` does (§8.3).
func TestStopEngineDrainNoEngine(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	runnerPid := startStopHelper(t, "runner", state)
	code, out, errs := stopDo(t, state, "--engine", "--drain")
	if code != 0 || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if !strings.Contains(out, "runner stopped (pid "+strconv.Itoa(runnerPid)+")") || !strings.Contains(out, "no engine running") {
		t.Fatalf("out=%q, want the runner stopped and no engine", out)
	}
	if strings.Contains(out, "paused") || strings.Contains(out, "drained") {
		t.Fatalf("out=%q, want no drain over a free lock", out)
	}
}
