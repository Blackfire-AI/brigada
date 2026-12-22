package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// isolationChildVar selects what TestIsolatedHomeChild does: "isolated"
// or "reach".
const isolationChildVar = "BRIGADA_ISOLATION_CHILD"

// TestIsolatedHomeChild is the one test of the re-run test binary that
// TestIsolatedHomeSparesTheDefaultEngine starts. It runs commands with
// no --state-dir, as a test that forgot the flag does. Run by itself it
// does nothing.
//
// pause and resume carry --no-start: without it they would start the
// executable, here the test binary, as an engine. An engine that already
// answers serves them either way.
func TestIsolatedHomeChild(t *testing.T) {
	mode := os.Getenv(isolationChildVar)
	if mode == "" {
		return
	}
	noEngine := "no engine is answering on " + os.Getenv("HOME") + string(filepath.Separator)
	type command struct {
		args     []string
		code     int
		out, err string
	}
	commands := []command{
		{[]string{"stop"}, 0, "no runner running", ""},
		{[]string{"stop", "--engine"}, 0, "no engine running", ""},
		{[]string{"stop", "--engine", "--drain"}, 0, "no engine running", ""},
		{[]string{"pause", "--no-start"}, 1, "", noEngine},
		{[]string{"resume", "--no-start"}, 1, "", noEngine},
	}
	if mode == "reach" {
		commands = []command{
			{[]string{"pause", "--no-start"}, 0, "engine paused", ""},
			{[]string{"resume", "--no-start"}, 0, "engine resumed", ""},
		}
	}
	for _, c := range commands {
		// A drain that did reach the canary would wait for its job.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var out, errb bytes.Buffer
		code := run(ctx, c.args, &out, &errb)
		cancel()
		if code != c.code || !strings.Contains(out.String(), c.out) || !strings.Contains(errb.String(), c.err) {
			t.Errorf("%v = %d, stdout %q, stderr %q; want %d, %q, %q", c.args, code, out.String(), errb.String(), c.code, c.out, c.err)
		}
	}
}

// canary is a state directory that stands in for the user's live one:
// an API that records each request, and helper processes that hold the
// engine's and the runner's locks.
type canary struct {
	state          string
	st             *store.Store
	engine, runner int // pids

	mu       sync.Mutex
	requests []string
}

func newCanary(t *testing.T, state string) *canary {
	t.Helper()
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	c := &canary{state: state}
	c.st, _ = drainTestEnvAt(t, state, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.mu.Lock()
			c.requests = append(c.requests, r.Method+" "+r.URL.Path)
			c.mu.Unlock()
			next.ServeHTTP(w, r)
		})
	})
	c.engine, c.runner = c.holders(t)
	if c.engine <= 0 || c.runner <= 0 {
		t.Fatalf("the canary's locks are held by pids %d and %d, want two helpers", c.engine, c.runner)
	}
	return c
}

// holders are the pids holding the engine's and the runner's locks, 0
// for a free lock.
func (c *canary) holders(t *testing.T) (engine, runner int) {
	t.Helper()
	rec, running, err := runnerstate.Running(filepath.Join(c.state, "runner"))
	if err != nil {
		t.Fatal(err)
	}
	if running {
		runner = rec.PID
	}
	return lifecycle.EnginePid(lifecycle.PathsOf(c.state).Lock), runner
}

// takeRequests returns the requests recorded since the last call.
func (c *canary) takeRequests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := c.requests
	c.requests = nil
	return got
}

// assertUntouched: no request came, no pause stands and the helpers
// live. A SIGTERM ends a helper, and stop waits for the lock to be let
// go, so after the command a signalled helper no longer holds its lock.
func (c *canary) assertUntouched(t *testing.T) {
	t.Helper()
	if got := c.takeRequests(); len(got) != 0 {
		t.Errorf("the canary received %q, want no request", got)
	}
	if origin := drainPause(t, c.st); origin != "" {
		t.Errorf("the canary is paused (origin %s)", origin)
	}
	engine, runner := c.holders(t)
	if engine != c.engine || runner != c.runner || !processAlive(c.engine) || !processAlive(c.runner) {
		t.Errorf("the canary's locks are held by %d and %d, want its live helpers %d and %d", engine, runner, c.engine, c.runner)
	}
}

// runIsolationChild re-runs the test binary as TestIsolatedHomeChild
// with none of the isolation's variables but those in set.
func runIsolationChild(t *testing.T, mode string, set ...string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	drop := []string{testsupport.IsolatedHomeVar, "HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestIsolatedHomeChild$", "-test.v")
	cmd.Env = append(append(env, isolationChildVar+"="+mode), set...)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestIsolatedHomeChild") {
		t.Errorf("the %s child: %v\n%s", mode, err, out)
	}
}

// TestIsolatedHomeSparesTheDefaultEngine: a test binary started under a
// home whose default state directory holds a live engine and runner
// leaves them alone, though its commands name no state directory. The
// same holds when the default config file names that directory.
//
// Each case ends with controls, so it cannot pass on a deaf canary: the
// commands do reach it from a child that is marked as isolated already,
// and with --state-dir.
func TestIsolatedHomeSparesTheDefaultEngine(t *testing.T) {
	writeConfig := func(t *testing.T, configHome, state string) {
		t.Helper()
		dir := filepath.Join(configHome, "brigada")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte("state_dir = "+state+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		// set prepares the starting home and returns the canary's state
		// directory and the child's environment.
		set func(t *testing.T, home string) (state string, env []string)
	}{
		{"default state directory", func(t *testing.T, home string) (string, []string) {
			return filepath.Join(home, ".local", "state", "brigada"), nil
		}},
		{"state_dir in the config under HOME", func(t *testing.T, home string) (string, []string) {
			state := testsupport.ShortStateDir(t)
			writeConfig(t, filepath.Join(home, ".config"), state)
			return state, nil
		}},
		{"state_dir in the config under XDG_CONFIG_HOME", func(t *testing.T, home string) (string, []string) {
			state, xdg := testsupport.ShortStateDir(t), t.TempDir()
			writeConfig(t, xdg, state)
			return state, []string{"XDG_CONFIG_HOME=" + xdg}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := testsupport.ShortStateDir(t)
			state, env := c.set(t, home)
			env = append(env, "HOME="+home)
			canary := newCanary(t, state)

			runIsolationChild(t, "isolated", env...)
			canary.assertUntouched(t)
			if t.Failed() {
				return
			}

			runIsolationChild(t, "reach", append(env, testsupport.IsolatedHomeVar+"="+t.TempDir())...)
			if len(canary.takeRequests()) == 0 {
				t.Error("the canary recorded no request from a child that does not isolate")
			}
			var out, errb bytes.Buffer
			if code := run(context.Background(), []string{"pause", "--no-start", "--state-dir", state}, &out, &errb); code != 0 {
				t.Errorf("pause --state-dir: code=%d err=%q", code, errb.String())
			}
			if len(canary.takeRequests()) == 0 {
				t.Error("the canary recorded no request from pause --state-dir")
			}
			if code, _, errs := stopDo(t, state, "--engine"); code != 0 {
				t.Errorf("stop --engine --state-dir: code=%d err=%q", code, errs)
			}
			if engine, runner := canary.holders(t); engine != 0 || runner != 0 {
				t.Errorf("after stop --engine --state-dir the locks are held by %d and %d, want both free", engine, runner)
			}
		})
	}
}
