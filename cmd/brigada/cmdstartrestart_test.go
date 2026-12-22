package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

// TestRestartRunnerHelperProcess re-execs the test binary as a stand-in
// runner (BRIGADA_RESTART_RUNNER_HELPER=1): it takes the runner lock,
// advertises the agents of its --agent flags and its --max-parallel
// value, and honours a restart request the way the real runner does
// (§5.1) — `now` exits at once, `drain` waits for the jobs-done marker,
// the stand-in for its running jobs ending. Like the real runner, it
// clears the request on its way out.
func TestRestartRunnerHelperProcess(t *testing.T) {
	if os.Getenv("BRIGADA_RESTART_RUNNER_HELPER") != "1" {
		return
	}
	var state string
	var agentFlags []string
	parallel := 1
	for i, arg := range os.Args {
		switch arg {
		case "--state-dir":
			state = os.Args[i+1]
		case "--agent":
			agentFlags = append(agentFlags, os.Args[i+1])
		case "--max-parallel":
			parallel, _ = strconv.Atoi(os.Args[i+1])
		}
	}
	if state == "" {
		os.Exit(2)
	}
	dir := filepath.Join(state, "runner")
	var release func()
	var err error
	// The starter probes this lock while we take it; retry past a
	// refused instant, like the real runner's Acquire loop does.
	for stop := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if release, err = runnerstate.Acquire(dir); err == nil || !time.Now().Before(stop) {
			break
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "restart runner helper:", err)
		os.Exit(11)
	}
	defer release()
	var specs agentSpecs
	for _, f := range agentFlags {
		if err := specs.Set(f); err != nil {
			fmt.Fprintln(os.Stderr, "restart runner helper: --agent:", err)
			os.Exit(12)
		}
	}
	var agents []api.Agent
	for _, s := range specs.specs {
		if s.model == "" {
			s.model = runnerDefaultModel(s.harness)
		}
		agents = append(agents, api.Agent{Harness: s.harness, Model: s.model, Account: s.account, Effort: s.effort, Classes: s.classes})
	}
	if err := runnerstate.PublishParallel(dir, agents, parallel); err != nil {
		os.Exit(13)
	}
	jobsDone := filepath.Join(state, "jobs-done")
	for {
		mode, ok := runnerstate.RestartRequested(dir)
		if !ok {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if mode == runnerstate.RestartNow {
			_ = runnerstate.ClearRestart(dir)
			os.Exit(0)
		}
		for !fileExists(jobsDone) {
			time.Sleep(10 * time.Millisecond)
		}
		_ = runnerstate.ClearRestart(dir)
		os.Exit(0)
	}
}

// restartRunnerBinary wraps the test binary as the stand-in runner
// startDetachedRunner launches, the way initBinary would launch the
// real one.
func restartRunnerBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "restart-runner")
	script := "#!/bin/sh\nexec " + shellQuote(self) + " -test.run=^TestRestartRunnerHelperProcess$ -- \"$@\"\n"
	if err := testsupport.WriteExecutable(binary, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIGADA_RESTART_RUNNER_HELPER", "1")
	return binary
}

// startRestartRunner spawns the stand-in runner and returns its pid once
// it holds the lock and has advertised its agents.
func startRestartRunner(t *testing.T, state, binary string, agents ...string) int {
	t.Helper()
	args := []string{"runner", "--state-dir", state, "--max-parallel", "1"}
	for _, a := range agents {
		args = append(args, "--agent", a)
	}
	cmd := exec.Command(binary, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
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
	deadline := time.Now().Add(60 * time.Second)
	for {
		select {
		case <-exited:
			t.Fatalf("the stand-in runner exited before advertising: %v; output:\n%s", cmd.ProcessState, out.String())
		default:
		}
		if rec, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running && rec.PID == cmd.Process.Pid && rec.Agents != nil {
			return cmd.Process.Pid
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the stand-in runner did not advertise within 60s; output:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cleanupDetachedRunner ends the runner a `brigada start` may leave
// behind in dir besides the original stand-in: the detached replacement
// EnsureRunner starts with Setsid, leading its own process group. No
// *exec.Cmd of the test owns that process — EnsureRunner starts it and
// reaps it in its own goroutine — and with no restart request coming
// the stand-in polls forever, so the test must end it itself.
// Registered before any replacement can exist, the cleanup runs for a
// failed test too. It reads the live record — only a process holding
// the runner lock makes one — and, unless the live runner is original
// (startRestartRunner's cleanup ends that one), terminates the runner's
// process group, waits a bounded time, then kills it: the stand-in's
// wrapper execs the test binary, so the group holds that one process.
func cleanupDetachedRunner(t *testing.T, dir string, original int) {
	t.Helper()
	t.Cleanup(func() {
		rec, running, _ := runnerstate.Running(dir)
		if !running || rec.PID <= 0 || rec.PID == original {
			return
		}
		syscall.Kill(-rec.PID, syscall.SIGTERM)
		for i := 0; i < 300 && processAlive(rec.PID); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		syscall.Kill(-rec.PID, syscall.SIGKILL)
	})
}

// restartStartEnv is the `brigada start` fixture: the in-process API on
// the state directory's socket — health, resume and status answer, so a
// start neither spawns an engine nor misses one — over a fresh store in
// a disposable state directory.
func restartStartEnv(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(context.Background(), st, engine.New(st, engine.Config{}), nil, paths.Tokens)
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
	return state
}

// lockedBuffer is a bytes.Buffer safe to read while a goroutine writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runStartAsync runs `brigada start` the way a second terminal would,
// with its own ctx and buffers.
func runStartAsync(ctx context.Context, state string) (chan int, *lockedBuffer, *lockedBuffer) {
	done := make(chan int, 1)
	var out, errs lockedBuffer
	go func() { done <- run(ctx, []string{"start", "--state-dir", state}, &out, &errs) }()
	return done, &out, &errs
}

// waitStartDone fails the test unless the start finishes within a
// generous bound, and returns its exit code.
func waitStartDone(t *testing.T, done chan int, out, errs *lockedBuffer) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(30 * time.Second):
		t.Fatalf("start did not finish; stdout=%q stderr=%q", out.String(), errs.String())
		return -1
	}
}

// TestStartServesPendingRestartAfterCancelledStarter: an agents change
// that gave up on its draining restart — the Ctrl-C path, or the hour —
// leaves the request standing with nobody to start the next runner;
// `brigada start` sees the pending restart, names what it waits for,
// waits for the old runner to finish its jobs, and starts the next
// runner from the agents file as it stands then, so a change made while
// the wait ran is served (§5.1).
func TestStartServesPendingRestartAfterCancelledStarter(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	oldPID := startRestartRunner(t, state, binary, saved...)
	cleanupDetachedRunner(t, dir, oldPID)

	// The starter that gives up: a drain restart cancelled mid-wait.
	starterCtx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() {
		_, err := lifecycle.EnsureRunner(starterCtx, lifecycle.RunnerStartOptions{
			StateDir: state, Binary: binary, Restart: runnerstate.RestartDrain,
			Args: []string{"--max-parallel", "1", "--agent", saved[0]},
		})
		started <- err
	}()
	waitFor(t, "the restart request to stand", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return ok
	})
	cancel()
	select {
	case err := <-started:
		if err == nil || !strings.Contains(err.Error(), "brigada start") {
			t.Fatalf("the cancelled starter's error = %v, want it to say `brigada start` starts the next runner", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled starter did not give up")
	}
	if _, running, _ := runnerstate.Running(dir); !running {
		t.Fatal("the cancelled starter took the old runner down")
	}

	// The start begins waiting on the pending restart.
	done, out, errs := runStartAsync(context.Background(), state)
	waitFor(t, "the start to name the pending restart and its wait", func() bool {
		s := out.String()
		return strings.Contains(s, "pending") && strings.Contains(s, "running jobs")
	})

	// Only now, while the start waits, the file changes: a start that
	// read the agents before its wait would serve the old line, so the
	// change must land here, between the wait and the old runner's exit.
	changed := []string{"harness=codex,model=gpt-5", "harness=codex,model=gpt-5-mini"}
	if err := runnerstate.SaveAgents(dir, changed); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		t.Fatalf("start returned %d while the old runner still ran; stdout=%q stderr=%q", code, out.String(), errs.String())
	default:
	}
	if err := os.WriteFile(filepath.Join(state, "jobs-done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	code := waitStartDone(t, done, out, errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
	}

	// The next runner took over alone, serving the changed file.
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running {
		t.Fatalf("no runner running after the recovery: %v", err)
	}
	if rec.PID == oldPID {
		t.Fatalf("the old runner (pid %d) is still the live one", oldPID)
	}
	if len(rec.Agents) != 2 || rec.Agents[0].Model != "gpt-5" || rec.Agents[1].Harness != "codex" || rec.Agents[1].Model != "gpt-5-mini" {
		t.Fatalf("the recovery runner serves %+v, want the changed file's two agents", rec.Agents)
	}
	if !strings.Contains(out.String(), fmt.Sprintf("runner started (pid %d)", rec.PID)) {
		t.Fatalf("stdout=%q, want the started line naming pid %d", out.String(), rec.PID)
	}
	waitFor(t, "the old runner to be gone", func() bool { return !processAlive(oldPID) })
	if _, ok := runnerstate.RestartRequested(dir); ok {
		t.Fatal("the restart request outlived the recovery")
	}

	// A latecomer start finds the recovered runner running and ends
	// without error — the other half of the race, from the waiting
	// start's side (§5.1).
	var lateOut, lateErrs bytes.Buffer
	code = run(context.Background(), []string{"start", "--state-dir", state}, &lateOut, &lateErrs)
	if want := fmt.Sprintf("runner already running (pid %d)\n", rec.PID); code != 0 || lateOut.String() != want || lateErrs.String() != "" {
		t.Fatalf("the latecomer start: code=%d stdout=%q stderr=%q, want %q", code, lateOut.String(), lateErrs.String(), want)
	}
}

// TestStartPendingRestartStarterWinsTheRace: while the agents change
// that asked for the restart still waits, a second-terminal `brigada
// start` sees the pending restart and waits; when the old runner exits,
// the starter's own handoff starts the next runner first, and the
// waiting start finds it running and ends without error (§5.1). The
// other order is TestStartPendingRestartWaitingStartWinsWhenStarterGivesUp.
func TestStartPendingRestartStarterWinsTheRace(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	oldPID := startRestartRunner(t, state, binary, saved...)
	cleanupDetachedRunner(t, dir, oldPID)

	type starterResult struct {
		result lifecycle.RunnerStartResult
		err    error
	}
	started := make(chan starterResult, 1)
	go func() {
		r, err := lifecycle.EnsureRunner(context.Background(), lifecycle.RunnerStartOptions{
			StateDir: state, Binary: binary, Restart: runnerstate.RestartDrain,
			Args: []string{"--max-parallel", "1", "--agent", saved[0]},
		})
		started <- starterResult{r, err}
	}()
	waitFor(t, "the restart request to stand", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return ok
	})

	done, out, errs := runStartAsync(context.Background(), state)
	waitFor(t, "the start to name the pending restart and its wait", func() bool {
		s := out.String()
		return strings.Contains(s, "pending") && strings.Contains(s, "running jobs")
	})
	if err := os.WriteFile(filepath.Join(state, "jobs-done"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	// The starter's handoff completes into the fresh runner.
	select {
	case s := <-started:
		if s.err != nil {
			t.Fatalf("the starter's handoff: %v", s.err)
		}
		if s.result.Existing || s.result.Record.PID == oldPID {
			t.Fatalf("the starter's handoff = %+v, want the fresh runner it started", s.result)
		}
		// The waiting start then finds that runner running and ends
		// without error, naming it.
		code := waitStartDone(t, done, out, errs)
		if code != 0 || errs.String() != "" {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
		}
		if want := fmt.Sprintf("runner already running (pid %d)\n", s.result.Record.PID); !strings.HasSuffix(out.String(), want) {
			t.Fatalf("stdout=%q, want it to end with %q", out.String(), want)
		}
		if rec, running, _ := runnerstate.Running(dir); !running || rec.PID != s.result.Record.PID {
			t.Fatalf("the live runner = %+v live=%t, want the starter's fresh runner", rec, running)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the starter's handoff never finished")
	}
	waitFor(t, "the old runner to be gone", func() bool { return !processAlive(oldPID) })
}

// TestStartPendingRestartWaitingStartWinsWhenStarterGivesUp: point 5's
// other order — the second-terminal `brigada start`, already waiting on
// the pending restart while the original starter still waits and holds
// start.lock, is the one that starts the new runner when the old runner
// exits. The starter fails between the old runner's exit and its spawn
// (its Binary is gone, and EnsureRunner only reaches cmd.Start after
// handoffRunner has seen the old runner exit, so the failure's place in
// the sequence is exact on any host speed), and the other side then
// finds that runner running and ends without error. start.lock is never
// weakened: EnsureRunner's defer releases it when the starter fails.
func TestStartPendingRestartWaitingStartWinsWhenStarterGivesUp(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	oldPID := startRestartRunner(t, state, binary, saved...)
	cleanupDetachedRunner(t, dir, oldPID)

	// The first command still waits inside EnsureRunner (holding
	// start.lock) when the second-terminal start begins. Its own Binary
	// path is broken, which it reaches only after handoffRunner returns.
	broken := filepath.Join(t.TempDir(), "missing-brigada")
	started := make(chan error, 1)
	go func() {
		_, err := lifecycle.EnsureRunner(context.Background(), lifecycle.RunnerStartOptions{
			StateDir: state, Binary: broken, Restart: runnerstate.RestartDrain,
			Args: []string{"--max-parallel", "1", "--agent", saved[0]},
		})
		started <- err
	}()
	waitFor(t, "the restart request to stand under start.lock", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return ok
	})

	done, out, errs := runStartAsync(context.Background(), state)
	waitFor(t, "the start to name the pending restart and its wait", func() bool {
		s := out.String()
		return strings.Contains(s, "pending") && strings.Contains(s, "running jobs") && strings.Contains(s, "--now")
	})
	select {
	case err := <-started:
		t.Fatalf("the starter finished before the waiting start was in place: %v", err)
	default:
	}
	select {
	case code := <-done:
		t.Fatalf("the waiting start returned %d while the old runner still ran and the starter still waited", code)
	default:
	}

	// The old runner finishes its job and exits on its own. The starter's
	// handoff then ends and its spawn fails (Binary missing) before it
	// ever starts a child, releasing start.lock. The already waiting
	// start is the one that starts the next runner from the file.
	if err := os.WriteFile(filepath.Join(state, "jobs-done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-started:
		if err == nil || !strings.Contains(err.Error(), "start runner") {
			t.Fatalf("the starter's error after the old runner exited = %v, want its failed spawn", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the starter never failed between the old runner's exit and its spawn")
	}
	code := waitStartDone(t, done, out, errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("the winning waiting start: code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID == oldPID {
		t.Fatalf("the runner after the waiting start won: %+v live=%t err=%v, want a fresh pid", rec, running, err)
	}
	if len(rec.Agents) != 1 || rec.Agents[0].Model != "gpt-5" {
		t.Fatalf("the new runner serves %+v, want the saved agent", rec.Agents)
	}
	if !strings.Contains(out.String(), fmt.Sprintf("runner started (pid %d)", rec.PID)) {
		t.Fatalf("the winning start's stdout=%q, want it to say it started pid %d", out.String(), rec.PID)
	}
	waitFor(t, "the old runner to be gone", func() bool { return !processAlive(oldPID) })
	if _, ok := runnerstate.RestartRequested(dir); ok {
		t.Fatal("the restart request outlived the recovery")
	}

	// The other side finds that runner running and ends without error:
	// a start from the starter's side (or its retry once its command
	// gave up) reports the live runner and exits 0, starting no second.
	var oOut, oErrs bytes.Buffer
	ocode := run(context.Background(), []string{"start", "--state-dir", state}, &oOut, &oErrs)
	if want := fmt.Sprintf("runner already running (pid %d)\n", rec.PID); ocode != 0 || oOut.String() != want || oErrs.String() != "" {
		t.Fatalf("the other side's start: code=%d stdout=%q stderr=%q, want %q and no error", ocode, oOut.String(), oErrs.String(), want)
	}
	if after, running, _ := runnerstate.Running(dir); !running || after.PID != rec.PID {
		t.Fatalf("a second runner took over: %+v live=%t, want pid %d still alone", after, running, rec.PID)
	}
}

// TestStartPendingRestartInterruptedChangesNothing: Ctrl-C during the
// waiting start stops the wait, not the runner — the old runner keeps
// its lock, finishes its jobs and exits, and a later `brigada start`
// starts the next runner (§5.1).
func TestStartPendingRestartInterruptedChangesNothing(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	oldPID := startRestartRunner(t, state, binary, saved...)
	cleanupDetachedRunner(t, dir, oldPID)

	// The starter is long gone; its request stands.
	if err := runnerstate.RequestRestart(dir, runnerstate.RestartDrain); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done, out, errs := runStartAsync(ctx, state)
	waitFor(t, "the start to name the pending restart and its wait", func() bool {
		return strings.Contains(out.String(), "pending")
	})
	cancel()
	code := waitStartDone(t, done, out, errs)
	if code == 0 {
		t.Fatalf("the interrupted start exited 0; stdout=%q", out.String())
	}
	if !strings.Contains(errs.String(), "context canceled") {
		t.Fatalf("stderr=%q, want the ctx's cancellation", errs.String())
	}

	// Nothing changed for the runner: it still holds its lock and
	// finishes its jobs before it exits.
	if rec, running, _ := runnerstate.Running(dir); !running || rec.PID != oldPID {
		t.Fatalf("the interrupted start disturbed the old runner: %+v live=%t", rec, running)
	}
	if err := os.WriteFile(filepath.Join(state, "jobs-done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the old runner to finish its jobs and exit", func() bool { return !processAlive(oldPID) })
	waitFor(t, "the request the old runner honoured to be cleared", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return !ok
	})

	// The recovery the interrupted start pointed at: the next start
	// begins a healthy runner with the saved agents.
	var out2, errs2 bytes.Buffer
	code = run(context.Background(), []string{"start", "--state-dir", state}, &out2, &errs2)
	if code != 0 || errs2.String() != "" {
		t.Fatalf("the recovery start: code=%d stdout=%q stderr=%q", code, out2.String(), errs2.String())
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID == oldPID {
		t.Fatalf("the recovery runner: %+v live=%t err=%v", rec, running, err)
	}
	if len(rec.Agents) != 1 || rec.Agents[0].Model != "gpt-5" {
		t.Fatalf("the recovery runner serves %+v, want the saved agent", rec.Agents)
	}
	if want := fmt.Sprintf("runner started (pid %d)", rec.PID); !strings.Contains(out2.String(), want) {
		t.Fatalf("stdout=%q, want %q", out2.String(), want)
	}
}

// TestStartPendingRestartStaleRecordStartsAtOnce: a crashed runner's
// stale lock and record never count as a running process — a pending
// restart over them does not make `brigada start` wait, and the start
// begins the next runner at once.
func TestStartPendingRestartStaleRecordStartsAtOnce(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}

	// A dead pid, certain by having been reaped: the leftovers of a
	// runner that crashed with its starter's request still standing.
	dead := exec.Command("sleep", "30")
	if err := dead.Start(); err != nil {
		t.Fatal(err)
	}
	deadPID := dead.Process.Pid
	if err := dead.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := dead.Wait(); err == nil {
		t.Fatal("the dead-pid child exited cleanly, want it killed")
	}
	cleanupDetachedRunner(t, dir, deadPID)
	stale, _ := json.Marshal(runnerstate.Record{PID: deadPID, Agents: []api.Agent{{Harness: "codex", Model: "gpt-5"}}})
	if err := os.WriteFile(filepath.Join(dir, "runner.lock"), []byte(strconv.Itoa(deadPID)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runner.json"), stale, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.RequestRestart(dir, runnerstate.RestartDrain); err != nil {
		t.Fatal(err)
	}

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID == deadPID {
		t.Fatalf("the started runner: %+v live=%t err=%v", rec, running, err)
	}
	if len(rec.Agents) != 1 || rec.Agents[0].Model != "gpt-5" {
		t.Fatalf("the started runner serves %+v, want the saved agent", rec.Agents)
	}
	if want := fmt.Sprintf("runner started (pid %d); log: %s\n", rec.PID, filepath.Join(state, "runner.log")); out.String() != want {
		t.Fatalf("stdout=%q, want exactly %q — no pending-restart wait over a dead pid", out.String(), want)
	}
}

// TestStartPendingRestartTwoWaitingStartsRace: two `brigada start`s that
// both wait on the same pending restart race to start the next runner
// when the old one exits — whichever gets there first starts it, the
// other finds it running and ends without error, and exactly one runner
// is live (§5.1). (A live agents-command starter serializes ahead of
// any start through start.lock — see TestStartPendingRestartStarterWins
// TheRace — so this race is the reachable shape of the start winning.)
func TestStartPendingRestartTwoWaitingStartsRace(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := restartStartEnv(t)
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	oldPID := startRestartRunner(t, state, binary, saved...)
	cleanupDetachedRunner(t, dir, oldPID)

	// The starter is long gone; its request stands.
	if err := runnerstate.RequestRestart(dir, runnerstate.RestartDrain); err != nil {
		t.Fatal(err)
	}
	done1, out1, errs1 := runStartAsync(context.Background(), state)
	done2, out2, errs2 := runStartAsync(context.Background(), state)
	waitFor(t, "the first start to name the pending restart", func() bool {
		return strings.Contains(out1.String(), "pending")
	})
	waitFor(t, "the second start to name the pending restart", func() bool {
		return strings.Contains(out2.String(), "pending")
	})
	if err := os.WriteFile(filepath.Join(state, "jobs-done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	code1 := waitStartDone(t, done1, out1, errs1)
	code2 := waitStartDone(t, done2, out2, errs2)
	if code1 != 0 || errs1.String() != "" || code2 != 0 || errs2.String() != "" {
		t.Fatalf("codes=%d,%d stderr=%q,%q", code1, code2, errs1.String(), errs2.String())
	}

	// Exactly one of the two started the runner; the other found it
	// running and named it — whichever won the race.
	started := -1
	var freshPID int
	for i, out := range []string{out1.String(), out2.String()} {
		if strings.Contains(out, "runner started (pid ") {
			if started != -1 {
				t.Fatalf("both starts started a runner: %q and %q", out1.String(), out2.String())
			}
			started = i
			rest := out[strings.Index(out, "runner started (pid "):]
			if _, err := fmt.Sscanf(rest, "runner started (pid %d", &freshPID); err != nil {
				t.Fatalf("parse the started pid from %q: %v", out, err)
			}
		}
	}
	if started == -1 {
		t.Fatalf("neither start started the runner: %q and %q", out1.String(), out2.String())
	}
	late := out1.String()
	if started == 0 {
		late = out2.String()
	}
	if want := fmt.Sprintf("runner already running (pid %d)\n", freshPID); !strings.HasSuffix(late, want) {
		t.Fatalf("the losing start's stdout=%q, want it to end with %q", late, want)
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID != freshPID {
		t.Fatalf("the live runner = %+v live=%t err=%v, want the raced winner's pid %d", rec, running, err, freshPID)
	}
	if len(rec.Agents) != 1 || rec.Agents[0].Model != "gpt-5" {
		t.Fatalf("the raced runner serves %+v, want the saved agent", rec.Agents)
	}
	waitFor(t, "the old runner to be gone", func() bool { return !processAlive(oldPID) })
	if _, ok := runnerstate.RestartRequested(dir); ok {
		t.Fatal("the restart request outlived the race")
	}
}

// recoveryEnv is the queued-work fixture: a real engine in the test
// process over a disposable state directory and a local bare git
// remote, so a submitted task runs end to end on the fake harness.
func recoveryEnv(t *testing.T, state string) {
	t.Helper()
	seedMigratedStore(t, lifecycle.PathsOf(state).Store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.Run(ctx, lifecycle.Config{StateDir: state, Idle: time.Minute}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the engine did not stop")
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for !lifecycle.EngineRunning(ctx, lifecycle.PathsOf(state).Socket) {
		if time.Now().After(deadline) {
			t.Fatal("the engine did not answer in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// jobStatus polls the store for one job's status.
func jobStatus(t *testing.T, st *store.Store, job int64) string {
	t.Helper()
	var status string
	if err := st.View(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT status FROM jobs WHERE id = ?`, job).Scan(&status)
	}); err != nil {
		t.Fatalf("read job %d's status: %v", job, err)
	}
	return status
}

// submitTask submits one task and returns its job id, from the
// "task N job M: created" line.
func submitTask(t *testing.T, state, remote, spec string) int64 {
	t.Helper()
	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"task", "submit", "--state-dir", state, "--repo", remote, "--base", "main",
		"--spec", spec, "--check", `test "$(cat work.txt)" = hello`}, &out, &errs)
	if code != 0 {
		t.Fatalf("task submit: code=%d stdout=%q stderr=%q", code, out.String(), errs.String())
	}
	fields := strings.Fields(out.String())
	if len(fields) < 4 || fields[0] != "task" || fields[2] != "job" {
		t.Fatalf("task submit stdout = %q, want the task N job M line", out.String())
	}
	job, err := strconv.ParseInt(strings.TrimSuffix(fields[3], ":"), 10, 64)
	if err != nil {
		t.Fatalf("parse the job id from %q: %v", out.String(), err)
	}
	return job
}

// TestStartRecoveryRunsQueuedWork: the recovery is not only a healthy
// runner — work held while the old runner drained progresses again on the
// new runner once it registers (§5.1, §8.1). A task whose worker holds
// occupies the old runner's only slot when an agents change's drain
// starts; we wait until the old runner is inside its drain exit loop
// before queuing a second task and before giving the starter up. Only
// after the waiting `brigada start` is in place does the first job's hold
// end: the old runner finishes job A and exits, `brigada start` starts
// the new runner, and queued job B runs to done on that new runner — each
// job's worker ran exactly once, on the runner its pid marker names.
func TestStartRecoveryRunsQueuedWork(t *testing.T) {
	bin := testsupport.BuildBrigada(t)
	remote := testsupport.NewGitRemote(t)
	state := testsupport.ShortStateDir(t)

	// A one-family world, as the exit test builds it: parked reviews,
	// so only the two work jobs walk.
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.MkdirAll(filepath.Join(xdg, "brigada"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "brigada", "config"), []byte("review.family = require\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recoveryEnv(t, state)
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	defer st.Close()

	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}

	// Each worker run records its tag and the pid holding runner.lock at
	// run start, so the test can tell which runner ran which job. Job A's
	// worker holds on its marker until hold-done appears.
	markers := t.TempDir()
	hold := filepath.Join(t.TempDir(), "hold-done")
	t.Setenv("BRIGADA_RECOVERY_MARKERS", markers)
	t.Setenv("BRIGADA_RECOVERY_HOLD", hold)
	t.Setenv("BRIGADA_RECOVERY_STATE", state)
	worker := filepath.Join(t.TempDir(), "worker.sh")
	script := `#!/bin/sh
prompt=$(cat)
tag=other
case "$prompt" in
  *HOLDTHELINE*) tag=A ;;
  *QUEUEDWORKB*) tag=B ;;
esac
pid=$(cat "$BRIGADA_RECOVERY_STATE/runner/runner.lock" 2>/dev/null || echo 0)
echo "$tag pid=$pid" >> "$BRIGADA_RECOVERY_MARKERS/runs"
echo "fake-cli — starting"
printf '{"type":"system_init","session_id":"sess-%s"}\n' "$tag"
if [ "$tag" = "A" ]; then
  echo "held $pid" >> "$BRIGADA_RECOVERY_MARKERS/held"
  while [ ! -f "$BRIGADA_RECOVERY_HOLD" ]; do sleep 0.05; done
fi
echo '{"type":"tool_start","name":"Edit"}'
echo hello > work.txt
git add -A
git commit -qm 'recovery-test work'
echo '{"type":"tool_end","name":"Edit"}'
br=$(git rev-parse --abbrev-ref HEAD)
printf '{"type":"result","text":"done: {\"status\":\"done\",\"summary\":\"done\",\"branch\":\"%s\"}"}\n' "$br"
`
	if err := testsupport.WriteExecutable(worker, []byte(script)); err != nil {
		t.Fatal(err)
	}

	// initBinary must serve the saved codex line through start's
	// validation, yet run the fake harness: the wrapper drops the
	// --agent args and answers with the scripted worker instead.
	wrapper := filepath.Join(t.TempDir(), "brigada-fake")
	wrap := "#!/bin/sh\nstate=\nprev=\nfor a in \"$@\"; do\n\tif [ \"$prev\" = \"--state-dir\" ]; then state=$a; fi\n\tprev=$a\ndone\nexec " + shellQuote(bin) + " runner --state-dir \"$state\" --agent harness=fake,model=fake-1,classes=implement+answer --worker-script " + shellQuote(worker) + "\n"
	if err := testsupport.WriteExecutable(wrapper, []byte(wrap)); err != nil {
		t.Fatal(err)
	}
	old := initBinary
	initBinary = wrapper
	t.Cleanup(func() { initBinary = old })

	// The old runner runs as its own process holding runner.lock, with
	// one slot and the fake harness. Neither runner offers the review
	// class, so a task's review can never lease.
	oldLogPath := filepath.Join(t.TempDir(), "old-runner.log")
	oldLog, err := os.Create(oldLogPath)
	if err != nil {
		t.Fatal(err)
	}
	oldCmd := exec.Command(bin, "runner", "--state-dir", state, "--no-start", "--max-parallel", "1",
		"--agent", "harness=fake,model=fake-1,classes=implement+answer", "--worker-script", worker)
	oldCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	oldCmd.Stdout, oldCmd.Stderr = oldLog, oldLog
	if err := oldCmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldPID := oldCmd.Process.Pid
	oldExited := make(chan struct{})
	go func() {
		oldCmd.Wait()
		close(oldExited)
	}()
	oldLogPathFinal := oldLogPath
	t.Cleanup(func() {
		syscall.Kill(-oldPID, syscall.SIGKILL)
		select {
		case <-oldExited:
		case <-time.After(10 * time.Second):
		}
		oldLog.Close()
	})

	waitFor(t, "the old runner to hold its lock and advertise", func() bool {
		rec, running, _ := runnerstate.Running(dir)
		return running && rec.PID == oldPID && rec.Agents != nil
	})

	// Task A: its worker takes the old runner's only slot and holds.
	specA := filepath.Join(t.TempDir(), "spec-a.md")
	if err := os.WriteFile(specA, []byte("Add a work.txt with hello in it.\nHOLDTHELINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobA := submitTask(t, state, remote, specA)
	waitFor(t, "task A's job to lease and its worker to hold", func() bool {
		s := jobStatus(t, st, jobA)
		return (s == "leased" || s == "running") && fileExists(filepath.Join(markers, "held"))
	})

	// The agents change whose drain we abandon: wait until the old
	// runner is inside restartExit (its log line) with job A still
	// holding — only then can it neither lease again nor exit early.
	starterCtx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() {
		_, err := lifecycle.EnsureRunner(starterCtx, lifecycle.RunnerStartOptions{
			StateDir: state, Binary: wrapper, Restart: runnerstate.RestartDrain,
			Args: []string{"--max-parallel", "1", "--agent", saved[0]},
		})
		started <- err
	}()
	waitFor(t, "the old runner to be draining with job A still held", func() bool {
		data, err := os.ReadFile(oldLogPathFinal)
		return err == nil && strings.Contains(string(data), "restart requested; draining before exit")
	})
	cancel()
	select {
	case err := <-started:
		if err == nil || !strings.Contains(err.Error(), "brigada start") || !strings.Contains(err.Error(), "finishes its running jobs") {
			t.Fatalf("the cancelled starter's error = %v, want it to name what follows and `brigada start`", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled starter did not give up")
	}

	// Task B queues while the old runner drains inside restartExit.
	specB := filepath.Join(t.TempDir(), "spec-b.md")
	if err := os.WriteFile(specB, []byte("Add a work.txt with hello in it.\nQUEUEDWORKB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobB := submitTask(t, state, remote, specB)

	// The waiting start sees the pending restart and blocks on the
	// drain; the request was left standing by the giving-up starter.
	if _, ok := runnerstate.RestartRequested(dir); !ok {
		t.Fatal("the restart request did not survive the starter giving up while job A held")
	}
	done, sOut, sErrs := runStartAsync(context.Background(), state)
	waitFor(t, "the start to name the pending restart and its wait", func() bool {
		s := sOut.String()
		return strings.Contains(s, "pending") && strings.Contains(s, "running jobs")
	})
	if stB := jobStatus(t, st, jobB); stB == "leased" || stB == "running" || stB == "done" {
		t.Fatalf("queued job B = %q while the old runner drained job A and before jobs-done was released", stB)
	}
	runsBefore, err := os.ReadFile(filepath.Join(markers, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(runsBefore)), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "A pid=") {
		t.Fatalf("worker runs before releasing job A = %q, want exactly job A's one run", string(runsBefore))
	}
	select {
	case code := <-done:
		t.Fatalf("start returned %d while job A still held the draining old runner", code)
	default:
	}

	// Release job A: it finishes on the old runner, the old runner
	// exits, and the waiting start's new runner runs job B to done.
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code := waitStartDone(t, done, sOut, sErrs)
	if code != 0 || sErrs.String() != "" {
		t.Fatalf("the recovery start: code=%d stdout=%q stderr=%q", code, sOut.String(), sErrs.String())
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID == oldPID {
		t.Fatalf("the recovered runner: %+v live=%t err=%v, want a fresh pid", rec, running, err)
	}
	if len(rec.Agents) != 1 || rec.Agents[0].Harness != "fake" || rec.Agents[0].Model != "fake-1" {
		t.Fatalf("the recovered runner serves %+v, want the fake agent", rec.Agents)
	}
	waitFor(t, "task A's job to finish on the old runner", func() bool { return jobStatus(t, st, jobA) == "done" })
	waitFor(t, "task B's queued job to finish on the recovered runner", func() bool { return jobStatus(t, st, jobB) == "done" })

	runs, err := os.ReadFile(filepath.Join(markers, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(runs)), "\n")
	wantA := fmt.Sprintf("A pid=%d", oldPID)
	wantB := fmt.Sprintf("B pid=%d", rec.PID)
	if len(lines) != 2 || lines[0] != wantA || lines[1] != wantB {
		t.Fatalf("worker runs = %q, want exactly [%q %q] — A on old runner, B once on recovered runner", lines, wantA, wantB)
	}
	select {
	case <-oldExited:
	case <-time.After(30 * time.Second):
		t.Fatal("the old runner process did not exit after finishing its running job")
	}
	if _, ok := runnerstate.RestartRequested(dir); ok {
		t.Fatal("the restart request outlived the recovery")
	}
	if after, running, _ := runnerstate.Running(dir); !running || after.PID != rec.PID {
		t.Fatalf("live runner after recovery = %+v live=%t, want pid %d alone", after, running, rec.PID)
	}

	t.Cleanup(func() {
		rec, _, _ := runnerstate.Running(dir)
		if rec.PID > 0 && rec.PID != oldPID {
			syscall.Kill(-rec.PID, syscall.SIGTERM)
			for i := 0; i < 300 && processAlive(rec.PID); i++ {
				time.Sleep(20 * time.Millisecond)
			}
			syscall.Kill(-rec.PID, syscall.SIGKILL)
		}
	})
}
