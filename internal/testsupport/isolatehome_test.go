package testsupport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// childReportVar names the file TestIsolateHomeChild reports to.
const childReportVar = "BRIGADA_ISOLATE_REPORT"

// childReport is what a re-run of this test binary saw once its TestMain
// had called IsolateHome.
type childReport struct {
	Env map[string]string
	// Socket is the default socket path, and FallbackSocket the same
	// without XDG_STATE_HOME. Cache is what os.UserCacheDir resolves to,
	// and FallbackCache the same without XDG_CACHE_HOME.
	Socket, FallbackSocket string
	Cache, FallbackCache   string
	ConfigPath             string
}

// TestIsolateHomeChild is the re-run's one test: it writes the report.
// Run by itself it does nothing.
func TestIsolateHomeChild(t *testing.T) {
	path := os.Getenv(childReportVar)
	if path == "" {
		return
	}
	r := childReport{Env: map[string]string{}}
	for _, name := range append([]string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", IsolatedHomeVar}, goPlaces...) {
		r.Env[name] = os.Getenv(name)
	}
	r.Socket = lifecycle.PathsOf(lifecycle.DefaultStateDir()).Socket
	r.ConfigPath = lifecycle.DefaultConfigPath()
	var err error
	if r.Cache, err = os.UserCacheDir(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	r.FallbackSocket = lifecycle.PathsOf(lifecycle.DefaultStateDir()).Socket
	if r.FallbackCache, err = os.UserCacheDir(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// envWith is the process's environment with the names dropped and the
// NAME=value entries of set added.
func envWith(drop []string, set ...string) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	})
	return append(env, set...)
}

// unisolated are the variables a child must not inherit to isolate by
// itself, as a test binary started by `go test` does.
var unisolated = []string{IsolatedHomeVar, "HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"}

// rerun runs TestIsolateHomeChild in a re-run of this test binary. ran
// says whether the test ran at all.
func rerun(t *testing.T, env []string) (r childReport, ran bool, out string, err error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "report.json")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestIsolateHomeChild$")
	cmd.Env = append(env, childReportVar+"="+report)
	raw, err := cmd.CombinedOutput()
	data, readErr := os.ReadFile(report)
	if readErr != nil {
		return r, false, string(raw), err
	}
	if jsonErr := json.Unmarshal(data, &r); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	return r, true, string(raw), err
}

// mustRerun is rerun for a child that must succeed.
func mustRerun(t *testing.T, env []string) childReport {
	t.Helper()
	r, ran, out, err := rerun(t, env)
	if err != nil || !ran {
		t.Fatalf("child: %v, its test ran: %t\n%s", err, ran, out)
	}
	return r
}

// assertIsolated: the child moved its home into one directory away from
// start, every default path is inside it and short enough, and the child
// removed it.
func assertIsolated(t *testing.T, r childReport, start string) {
	t.Helper()
	dir := r.Env[IsolatedHomeVar]
	if dir == "" || dir == start {
		t.Fatalf("isolated directory = %q, started under %q", dir, start)
	}
	for what, path := range map[string]string{
		"HOME": r.Env["HOME"], "XDG_STATE_HOME": r.Env["XDG_STATE_HOME"], "XDG_CONFIG_HOME": r.Env["XDG_CONFIG_HOME"],
		"XDG_CACHE_HOME": r.Env["XDG_CACHE_HOME"], "XDG_DATA_HOME": r.Env["XDG_DATA_HOME"],
		"the default socket": r.Socket, "the default socket under HOME": r.FallbackSocket, "the default config": r.ConfigPath,
		"the user cache directory": r.Cache, "the user cache directory under HOME": r.FallbackCache,
	} {
		if path != dir && !strings.HasPrefix(path, dir+string(filepath.Separator)) {
			t.Errorf("%s = %q, want it inside %s", what, path, dir)
		}
	}
	for _, socket := range []string{r.Socket, r.FallbackSocket} {
		if err := lifecycle.CheckSocketPath(socket); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the isolated directory %s outlived its process: %v", dir, err)
	}
}

// TestIsolateHome: a process with no marker gets a home of its own,
// short enough for the default socket even under a long TMPDIR, and
// removes it. A marker whose directory is gone counts as none.
func TestIsolateHome(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("long", 25))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		set  []string
	}{
		{"no marker", nil},
		{"stale marker", []string{IsolatedHomeVar + "=" + filepath.Join(t.TempDir(), "gone")}},
		{"long TMPDIR", []string{"TMPDIR=" + long}},
		{"no go command", []string{"PATH=" + t.TempDir()}},
		{"the user's XDG directories", []string{"XDG_STATE_HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir()}},
		{"the user's cache and data directories", []string{"XDG_CACHE_HOME=" + t.TempDir(), "XDG_DATA_HOME=" + t.TempDir()}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			r := mustRerun(t, envWith(unisolated, append([]string{"HOME=" + home}, c.set...)...))
			assertIsolated(t, r, home)
		})
	}
}

// TestIsolateHomeKeepsTheGoPlaces: the go command's places are the ones
// it had under the home the process started with.
func TestIsolateHomeKeepsTheGoPlaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := turnOffGoTelemetry(config); err != nil {
		t.Fatal(err)
	}
	env := envWith(append(slices.Clone(unisolated), goPlaces...), "HOME="+home)
	r := mustRerun(t, env)
	for name, want := range map[string]string{
		"GOPATH":     filepath.Join(home, "go"),
		"GOMODCACHE": filepath.Join(home, "go", "pkg", "mod"),
	} {
		if got := r.Env[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	// Their place below the home differs by system.
	for _, name := range []string{"GOCACHE", "GOENV"} {
		if got := r.Env[name]; !strings.HasPrefix(got, home+string(filepath.Separator)) {
			t.Errorf("%s = %q, want it below the starting home %s", name, got, home)
		}
	}
}

// TestIsolateHomeOnce: a helper process started under a test's own HOME
// keeps it, and leaves its parent's directory in place.
func TestIsolateHomeOnce(t *testing.T) {
	dir := os.Getenv(IsolatedHomeVar)
	if dir == "" {
		t.Fatalf("%s is not set: TestMain must call IsolateHome", IsolatedHomeVar)
	}
	own := t.TempDir()
	t.Setenv("HOME", own)
	r := mustRerun(t, os.Environ())
	if got := r.Env["HOME"]; got != own {
		t.Errorf("the helper's HOME = %q, want the test's own %q", got, own)
	}
	if got := r.Env[IsolatedHomeVar]; got != dir {
		t.Errorf("the helper's marker = %q, want its parent's %q", got, dir)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the helper removed its parent's directory: %v", err)
	}
}

// TestIsolateHomeFailsClosed: when the directory cannot be made the
// process says why and exits non-zero, and no test runs.
func TestIsolateHomeFailsClosed(t *testing.T) {
	// The path is short: with a long TMPDIR, as macOS temp paths are,
	// the child would take /tmp instead and isolate after all.
	short, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	missing := filepath.Join(short, "x")
	_, ran, out, err := rerun(t, envWith(unisolated, "HOME="+t.TempDir(), "TMPDIR="+missing))
	if err == nil {
		t.Errorf("the child exited 0, want a failure\n%s", out)
	}
	if ran {
		t.Error("a test ran without an isolated home")
	}
	if !strings.Contains(out, "cannot be isolated") || !strings.Contains(out, missing) {
		t.Errorf("output = %q, want the reason and %s named", out, missing)
	}
}

// engineCanaryVar names a directory; the canary test writes a file there
// only when it runs, so a file is the proof that a test ran.
const engineCanaryVar = "TESTSUPPORT_ENGINE_CANARY_DIR"

func TestEngineCanary(t *testing.T) {
	if dir := os.Getenv(engineCanaryVar); dir != "" {
		os.WriteFile(filepath.Join(dir, "ran"), []byte("x"), 0o600)
	}
}

func TestRefuseEngineStartTable(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"bin", "engine", "--state-dir", "x"}, true},
		{[]string{"bin", "engine"}, true},
		{[]string{"bin"}, false},
		{[]string{"bin", "-test.run=X", "--", "engine"}, false},
		{[]string{"bin", "engines"}, false},
		{nil, false},
	} {
		code, out := 0, &strings.Builder{}
		refuseEngineStart(tc.args, out, func(c int) { code = c })
		if (code != 0) != tc.want || (tc.want && out.Len() == 0) {
			t.Errorf("args %q: exit %d, output %q, want refusal %v", tc.args, code, out, tc.want)
		}
	}
}

// A test binary started as `engine` exits non-zero with the reason and
// runs no test, also with IsolatedHomeVar naming an existing directory.
func TestTestBinaryStartedAsEngineRunsNothing(t *testing.T) {
	if os.Getenv(engineCanaryVar) != "" {
		t.Skip("the child of this test")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, home := range map[string]string{"no home": "", "isolated home": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			canary := t.TempDir()
			cmd := exec.Command(self, "engine", "--state-dir", t.TempDir())
			cmd.Env = append(os.Environ(), engineCanaryVar+"="+canary)
			if home != "" {
				cmd.Env = append(cmd.Env, IsolatedHomeVar+"="+home)
			}
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() == 0 {
				t.Fatalf("exit error = %v, want non-zero\n%s", err, out)
			}
			if !strings.Contains(string(out), "no test runs") {
				t.Errorf("output lacks the reason: %s", out)
			}
			if _, err := os.Stat(filepath.Join(canary, "ran")); err == nil {
				t.Error("a test ran in the binary started as engine")
			}
		})
	}
}
