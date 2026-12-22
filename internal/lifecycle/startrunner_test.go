package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// Re-exec the test binary as a lock-owning child. It does not need an engine,
// vendor CLI or network; it exercises exactly the detached startup protocol.
func TestDetachedRunnerHelper(t *testing.T) {
	if os.Getenv("BRIGADA_RUNNER_HELPER") != "1" {
		return
	}
	var state string
	for i, arg := range os.Args {
		if arg == "--state-dir" && i+1 < len(os.Args) {
			state = os.Args[i+1]
		}
	}
	dir := filepath.Join(state, "runner")
	release, err := runnerstate.Acquire(dir)
	if err != nil {
		os.Exit(11)
	}
	defer release()
	fmt.Println("helper runner up")
	if err := runnerstate.Publish(dir, []api.Agent{{Harness: "claude", Model: "sonnet"}}); err != nil {
		os.Exit(12)
	}
	// A restart request is honoured the way the real runner honours one:
	// `now` exits at once, a drain only once its running job ended —
	// here, when the parent writes the release marker. Parent test
	// terminates us otherwise; the OS releases the lock. A parent killed
	// before it could terminate us leaves us reparented, so we exit then
	// too rather than poll forever. The parent's pid comes from the test
	// that made us, so a parent killed before we ran is caught as well.
	parent, err := strconv.Atoi(os.Getenv("BRIGADA_RUNNER_PARENT"))
	if err != nil {
		os.Exit(14)
	}
	orphaned := func() bool { return os.Getppid() != parent }
	for {
		mode, ok := runnerstate.RestartRequested(dir)
		if !ok {
			if orphaned() {
				os.Exit(13)
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if mode == runnerstate.RestartNow {
			os.Exit(0)
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
				os.Exit(0)
			}
			if orphaned() {
				os.Exit(13)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func helperRunnerBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "runner-helper")
	// The extra flags belong to the CLI being simulated, so pass them after --
	// and let the helper read them itself instead of Go's testing flag parser.
	script := "#!/bin/sh\nexec " + shellTestQuote(self) + " -test.run=^TestDetachedRunnerHelper$ -- \"$@\"\n"
	if err := testsupport.WriteExecutable(binary, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIGADA_RUNNER_HELPER", "1")
	t.Setenv("BRIGADA_RUNNER_PARENT", strconv.Itoa(os.Getpid()))
	return binary
}
func shellTestQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func TestEnsureRunnerStaleAndRacingStarts(t *testing.T) {
	binary := helperRunnerBinary(t)
	state := t.TempDir()
	dir := filepath.Join(state, "runner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	stale, _ := json.Marshal(runnerstate.Record{PID: os.Getpid(), Agents: []api.Agent{{Model: "stale"}}})
	for name, data := range map[string][]byte{"runner.lock": []byte(strconv.Itoa(os.Getpid())), "runner.json": stale} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "runner.log"), []byte("stale log\n"), 0600); err != nil {
		t.Fatal(err)
	}
	results := make(chan RunnerStartResult, 4)
	failures := make(chan error, 4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			r, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: state, Binary: binary})
			if err != nil {
				failures <- err
			} else {
				results <- r
			}
		})
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		data, _ := os.ReadFile(filepath.Join(state, "runner.log"))
		t.Errorf("%v; log: %s", err, data)
	}
	started, pid := 0, 0
	for r := range results {
		if !r.Existing {
			started++
		}
		if pid != 0 && pid != r.Record.PID {
			t.Error("concurrent starters returned different pids")
		}
		pid = r.Record.PID
		if len(r.Record.Agents) != 1 || r.Record.Agents[0].Model != "sonnet" {
			t.Errorf("stale agents: %+v", r.Record)
		}
	}
	if pid > 0 && pid != os.Getpid() {
		defer syscall.Kill(pid, syscall.SIGTERM)
	}
	if started != 1 {
		t.Fatalf("started %d runners; want exactly one", started)
	}
	if pid == os.Getpid() {
		t.Fatal("trusted stale pid instead of kernel lock")
	}
	data, err := os.ReadFile(filepath.Join(state, "runner.log"))
	if err != nil || !strings.Contains(string(data), "helper runner up") {
		t.Fatal("no runner log")
	}
}

func TestEnsureRunnerStartupFailure(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "fails")
	if err := testsupport.WriteExecutable(binary, []byte("#!/bin/sh\nexit 23\n")); err != nil {
		t.Fatal(err)
	}
	_, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: t.TempDir(), Binary: binary, Wait: time.Second})
	if err == nil {
		t.Fatal("reported a failed runner as started")
	}
}

// TestEnsureRunnerRestartHandoff covers the restart modes a starter can
// ask for: a drain waits out the runner's running job before the fresh
// start, and `now` makes way at once.
func TestEnsureRunnerRestartHandoff(t *testing.T) {
	binary := helperRunnerBinary(t)
	state := t.TempDir()
	dir := filepath.Join(state, "runner")
	ctx := context.Background()
	first, err := EnsureRunner(ctx, RunnerStartOptions{StateDir: state, Binary: binary})
	if err != nil {
		t.Fatalf("start the first runner: %v", err)
	}
	defer syscall.Kill(first.Record.PID, syscall.SIGTERM)

	// The drain blocks while the runner's running job has not ended —
	// longer, here, than the whole readiness wait the call was given:
	// the wait must restart after the handoff, not expire with it.
	type start struct {
		result RunnerStartResult
		err    error
	}
	drained := make(chan start, 1)
	go func() {
		r, err := EnsureRunner(ctx, RunnerStartOptions{StateDir: state, Binary: binary, Wait: 200 * time.Millisecond, Restart: runnerstate.RestartDrain})
		drained <- start{r, err}
	}()
	select {
	case r := <-drained:
		t.Fatalf("the drain restarted the runner before its job ended: %+v %v", r.result, r.err)
	case <-time.After(400 * time.Millisecond):
	}
	if _, running, _ := runnerstate.Running(dir); !running {
		t.Fatal("the drain replaced a runner without waiting for its exit")
	}
	// The job ends — after the readiness window the call came with —
	// and the drain completes into a fresh runner anyway.
	// The request is pending for the whole of it; the pause only lets
	// the call's own 200ms readiness window lapse, nothing to poll for.
	waitFor(t, "the drain request to be pending", func() bool {
		mode, ok := runnerstate.RestartRequested(dir)
		return ok && mode == runnerstate.RestartDrain
	})
	time.Sleep(400 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-drained:
		if r.err != nil {
			t.Fatalf("the drain restart: %v", r.err)
		}
		if r.result.Existing || r.result.Record.PID == first.Record.PID {
			t.Fatalf("the drain restart = %+v, want a fresh runner", r.result)
		}
		defer syscall.Kill(r.result.Record.PID, syscall.SIGTERM)
	case <-time.After(10 * time.Second):
		t.Fatal("the drain restart never finished")
	}
	// The fresh runner clears the request that ended the old one, and
	// the old one is out of the process table (a zombie counts), before
	// the next restart is asked for.
	waitFor(t, "the consumed restart request to be cleared", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return !ok
	})
	waitFor(t, "the first runner to be gone", func() bool { return procGone(first.Record.PID) })
	waitFor(t, "the fresh runner to publish its state", func() bool {
		rec, running, _ := runnerstate.Running(dir)
		return running && rec.PID != first.Record.PID && rec.Agents != nil
	})

	// `now` makes way at once, with no job to wait out.
	now := make(chan start, 1)
	go func() {
		r, err := EnsureRunner(ctx, RunnerStartOptions{StateDir: state, Binary: binary, Restart: runnerstate.RestartNow})
		now <- start{r, err}
	}()
	select {
	case r := <-now:
		if r.err != nil {
			t.Fatalf("the --now restart: %v", r.err)
		}
		if r.result.Existing {
			t.Fatalf("the --now restart = %+v, want a fresh runner", r.result)
		}
		syscall.Kill(r.result.Record.PID, syscall.SIGTERM)
	case <-time.After(10 * time.Second):
		t.Fatal("the --now restart never finished")
	}
}

// waitFor polls cond every 10ms until it holds, failing the test after a
// generous deadline.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// procGone reports whether pid is out of the process table — dead, or a
// zombie awaiting its reaper. Where /proc cannot be read, the kill
// syscall alone decides.
func procGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state letter follows the comm field in parentheses.
	i := strings.LastIndexByte(string(data), ')')
	return i >= 0 && i+2 < len(data) && data[i+2] == 'Z'
}

// A fresh runner holds the lock a moment before it clears the last
// owner's runner.json and pid: a record naming a runner that held the
// lock before the start is that stale advertisement, not a runner that
// won the race.
func TestRunnerReadyIgnoresStaleRecord(t *testing.T) {
	agents := []api.Agent{{Harness: "claude", Model: "sonnet"}}
	stale := []int{100, 200}
	for _, tc := range []struct {
		name    string
		rec     runnerstate.Record
		running bool
		want    bool
	}{
		{"lock free", runnerstate.Record{PID: 300, Agents: agents}, false, false},
		{"no agents yet", runnerstate.Record{PID: 300}, true, false},
		{"old runner's record under the new lock", runnerstate.Record{PID: 100, Agents: agents}, true, false},
		{"old runner's second pid", runnerstate.Record{PID: 200, Agents: agents}, true, false},
		{"own child", runnerstate.Record{PID: 300, Agents: agents}, true, true},
		{"manual runner that won the race", runnerstate.Record{PID: 400, Agents: agents}, true, true},
	} {
		if got := runnerReady(tc.rec, tc.running, 300, stale); got != tc.want {
			t.Errorf("%s: ready = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !runnerReady(runnerstate.Record{PID: 100, Agents: agents}, true, 100, stale) {
		t.Error("a child that reuses a stale pid must count as ready")
	}
}
