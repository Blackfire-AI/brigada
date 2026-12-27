package runner

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

const markWant = JobStateDirVar + "=/shared/state"

func countMark(env []string) (n int, last string) {
	for _, kv := range env {
		if strings.HasPrefix(kv, JobStateDirVar+"=") {
			n++
			last = kv
		}
	}
	return
}

// The mark is in the environment of the setup, worker check and land
// check, once and with the runner's value, whatever was inherited; and
// not in land_ready, after_land and after_release, also when the runner
// inherited one.
func TestJobMarkInCommandEnvironments(t *testing.T) {
	t.Setenv(JobStateDirVar, "/inherited")
	cfg := &Config{JobStateDir: "/shared/state"}
	n, got := countMark(cfg.markedCommandEnv("BRIGADA_CACHE_DIR=/c"))
	if n != 1 || got != markWant {
		t.Errorf("marked env: %d marks, last %q, want one %q", n, got, markWant)
	}
	if n, _ := countMark(cfg.commandEnv()); n != 0 {
		t.Errorf("the unmarked command env (land_ready, after_land, after_release) holds %d marks", n)
	}
	// A Config without the field sets none and drops the inherited one.
	if n, _ := countMark((&Config{}).markedCommandEnv()); n != 0 {
		t.Errorf("a Config without JobStateDir set %d marks", n)
	}
	// Through a real command.
	res := runCheckIn(context.Background(), t.TempDir(), `test "$`+JobStateDirVar+`" = /shared/state`, 5*time.Second, cfg.markedCommandEnv())
	if res.Failed() {
		t.Errorf("the check did not see the mark: %+v", res)
	}
}

// The callers: the worker check and the land check, and the setup,
// build their environment with the mark; land_ready, after_land and
// after_release do not. The two checks run through one helper,
// checkInSlot (checkslot.go), which builds the marked environment for
// both: each call site reaches its check through that helper alone and
// builds no command environment of its own.
func TestJobMarkCallers(t *testing.T) {
	calls := func(file, pattern string) []string {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(pattern).FindAllString(string(src), -1)
	}
	const envs = `cfg\.(markedCommandEnv|commandEnv)\(`
	for file, want := range map[string]string{
		"checkslot.go":    "cfg.markedCommandEnv(",
		"setup.go":        "cfg.markedCommandEnv(",
		"releaseafter.go": "cfg.commandEnv(",
	} {
		if got := calls(file, envs); len(got) != 1 || got[0] != want {
			t.Errorf("%s: calls %q, want one %q", file, got, want)
		}
	}
	got := strings.Join(calls("land.go", envs), " ")
	if want := "cfg.commandEnv( cfg.commandEnv("; got != want {
		t.Errorf("land.go calls %q, want land_ready and after_land unmarked and the land check marked through checkInSlot: %q", got, want)
	}
	if got := calls("jobrun.go", envs); len(got) != 0 {
		t.Errorf("jobrun.go calls %q, want none: the worker check is marked through checkInSlot", got)
	}
	// Both checks reach the helper through the rerun layer (checkrerun.go).
	for file, want := range map[string]string{
		"jobrun.go":     "r.checkWithReruns(",
		"checkrerun.go": "r.checkInSlot(",
		"land.go":       "r.checkWithReruns(",
	} {
		if got := calls(file, `r\.(checkInSlot|checkWithReruns)\(`); len(got) != 1 || got[0] != want {
			t.Errorf("%s: check calls %q, want exactly one %q", file, got, want)
		}
	}
}

func TestJobMarkInSetupCommand(t *testing.T) {
	t.Setenv(JobStateDirVar, "/inherited")
	dir, seen := t.TempDir(), filepath.Join(t.TempDir(), "seen")
	cfg := &Config{StateDir: t.TempDir(), JobStateDir: "/shared/state", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r := &jobRun{
		cfg:    cfg,
		client: api.NewClient(filepath.Join(t.TempDir(), "none.sock"), "x"),
		grant: &api.JobGrant{JobID: 1, Attempt: 1, Kind: "work", RepoURL: "file:///repo.git",
			Setup: &engine.SetupSpec{Command: `env | grep '^` + JobStateDirVar + `=' > "` + seen + `"`, TimeoutMinutes: 1}},
	}
	if why := r.runSetup(context.Background(), dir, true); why != "" {
		t.Fatal(why)
	}
	got, _ := os.ReadFile(seen)
	if strings.TrimSpace(string(got)) != markWant {
		t.Errorf("setup saw %q, want exactly %q", got, markWant)
	}
}

// A harness run holds the mark once with the runner's value: an
// inherited one is replaced and a HarnessEnv entry of the name does not
// win. A Config without the field drops the inherited one.
func TestJobMarkInHarnessRun(t *testing.T) {
	t.Setenv(JobStateDirVar, "/inherited")
	for name, tc := range map[string]struct{ dir, want string }{
		"marked":   {"/shared/state", markWant},
		"no field": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "worker.sh")
			body := "#!/bin/sh\ncat > /dev/null\nenv | grep '^" + JobStateDirVar + "=' > \"" + filepath.Join(dir, "seen") + "\"\n"
			if err := writeExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{JobStateDir: tc.dir, HarnessEnv: map[string][]string{"dsh": {JobStateDirVar + "=/configured"}}}
			cfg.Clock.fill()
			cfg.Log = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
			r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "work", Agent: "dsh", Prompt: "p"}}
			_ = r.runWorker(context.Background(), &fake.Adapter{Script: script}, "m", dir, nil)
			got, _ := os.ReadFile(filepath.Join(dir, "seen"))
			if strings.TrimSpace(string(got)) != tc.want {
				t.Errorf("worker saw %q, want %q", got, tc.want)
			}
		})
	}
}

const configWant = JobConfigVar + "=/shared/config"

func countVar(env []string, name string) (n int, last string) {
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			n++
			last = kv
		}
	}
	return
}

// The second mark is in the environment of the setup, worker check and
// land check, once and with the runner's value; and not in land_ready,
// after_land and after_release, also when the runner inherited one.
func TestJobConfigMarkInCommandEnvironments(t *testing.T) {
	t.Setenv(JobConfigVar, "/inherited")
	t.Setenv(JobStateDirVar, "/inherited")
	cfg := &Config{JobStateDir: "/shared/state", JobConfig: "/shared/config"}
	env := cfg.markedCommandEnv("BRIGADA_CACHE_DIR=/c")
	if n, got := countVar(env, JobConfigVar); n != 1 || got != configWant {
		t.Errorf("marked env: %d config marks, last %q, want one %q", n, got, configWant)
	}
	if n, got := countVar(env, JobStateDirVar); n != 1 || got != markWant {
		t.Errorf("marked env: %d state marks, last %q, want one %q", n, got, markWant)
	}
	if n, _ := countVar(cfg.commandEnv(), JobConfigVar); n != 0 {
		t.Errorf("the unmarked command env (land_ready, after_land, after_release) holds %d config marks", n)
	}
	// A Config without the field sets none and drops the inherited one.
	if n, _ := countVar((&Config{JobStateDir: "/shared/state"}).markedCommandEnv(), JobConfigVar); n != 0 {
		t.Errorf("a Config without JobConfig set %d config marks", n)
	}
	res := runCheckIn(context.Background(), t.TempDir(), `test "$`+JobConfigVar+`" = /shared/config`, 5*time.Second, cfg.markedCommandEnv())
	if res.Failed() {
		t.Errorf("the check did not see the config mark: %+v", res)
	}
}

// The setup command sees the second mark once, with the runner's value.
func TestJobConfigMarkInSetupCommand(t *testing.T) {
	t.Setenv(JobConfigVar, "/inherited")
	dir, seen := t.TempDir(), filepath.Join(t.TempDir(), "seen")
	cfg := &Config{StateDir: t.TempDir(), JobConfig: "/shared/config", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r := &jobRun{
		cfg:    cfg,
		client: api.NewClient(filepath.Join(t.TempDir(), "none.sock"), "x"),
		grant: &api.JobGrant{JobID: 1, Attempt: 1, Kind: "work", RepoURL: "file:///repo.git",
			Setup: &engine.SetupSpec{Command: `env | grep '^` + JobConfigVar + `=' > "` + seen + `"`, TimeoutMinutes: 1}},
	}
	if why := r.runSetup(context.Background(), dir, true); why != "" {
		t.Fatal(why)
	}
	got, _ := os.ReadFile(seen)
	if strings.TrimSpace(string(got)) != configWant {
		t.Errorf("setup saw %q, want exactly %q", got, configWant)
	}
}

// A harness run holds the second mark once with the runner's value: an
// inherited one is replaced and a HarnessEnv entry of the name does not
// win. A Config without the field drops the inherited one.
func TestJobConfigMarkInHarnessRun(t *testing.T) {
	t.Setenv(JobConfigVar, "/inherited")
	for name, tc := range map[string]struct{ path, want string }{
		"marked":   {"/shared/config", configWant},
		"no field": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "worker.sh")
			body := "#!/bin/sh\ncat > /dev/null\nenv | grep '^" + JobConfigVar + "=' > \"" + filepath.Join(dir, "seen") + "\"\n"
			if err := writeExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{JobConfig: tc.path, HarnessEnv: map[string][]string{"dsh": {JobConfigVar + "=/configured"}}}
			cfg.Clock.fill()
			cfg.Log = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
			r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "work", Agent: "dsh", Prompt: "p"}}
			_ = r.runWorker(context.Background(), &fake.Adapter{Script: script}, "m", dir, nil)
			got, _ := os.ReadFile(filepath.Join(dir, "seen"))
			if strings.TrimSpace(string(got)) != tc.want {
				t.Errorf("worker saw %q, want %q", got, tc.want)
			}
		})
	}
}
