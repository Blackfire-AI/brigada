package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/runner"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestInitUnderTheConfigMark runs the built binary as a whole command
// under both marks of the job guard (design §5.8), in a process with its
// own HOME, config and state directories, all in one throwaway directory.
// The harnesses are not on its PATH, so no agent can be started, and
// whatever engine would start is stopped when the test ends.
func TestInitUnderTheConfigMark(t *testing.T) {
	bin := testsupport.BuildBrigada(t)
	root := testsupport.ShortStateDir(t)
	home := filepath.Join(root, "home")
	xdgConfig, xdgState := filepath.Join(home, ".config"), filepath.Join(home, ".state")
	marked := filepath.Join(xdgConfig, "brigada", "config")
	otherState := filepath.Join(root, "other")
	markedState := filepath.Join(root, "marked")
	private := filepath.Join(root, "private-config")
	binDir := filepath.Join(root, "bin")
	repo := filepath.Join(root, "repo")
	for _, d := range []string{filepath.Dir(marked), xdgState, otherState, markedState, binDir, repo} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	original := []byte("# the job's engine config\ncaps.global = 3\n")
	if err := os.WriteFile(marked, original, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "file://" + filepath.Join(root, "nowhere.git")}} {
		if out, err := exec.Command(gitPath, append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	env := []string{
		"PATH=" + binDir, "HOME=" + home, "XDG_CONFIG_HOME=" + xdgConfig, "XDG_STATE_HOME=" + xdgState,
		runner.JobStateDirVar + "=" + markedState, runner.JobConfigVar + "=" + marked,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
	}
	if err := os.WriteFile(private, []byte("caps.global = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Whatever happens, no engine of this test outlives it. The stop runs
	// without the marks, on the throwaway directories only, and reads the
	// throwaway config under HOME.
	var stopEnv []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, runner.JobStateDirVar+"=") && !strings.HasPrefix(kv, runner.JobConfigVar+"=") {
			stopEnv = append(stopEnv, kv)
		}
	}
	t.Cleanup(func() {
		for _, dir := range []string{otherState, markedState} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			cmd := exec.CommandContext(ctx, bin, "stop", "--state-dir", dir)
			cmd.Env = stopEnv
			cmd.Run()
			cancel()
		}
	})
	runInit := func(args ...string) (int, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"init"}, args...)...)
		cmd.Dir, cmd.Env = repo, env
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("init %v hung: %s", args, out.String())
		}
		if err == nil {
			return 0, out.String()
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), out.String()
		}
		t.Fatal(err)
		return -1, ""
	}
	noEngine := func(label string) {
		t.Helper()
		for _, dir := range []string{otherState, markedState} {
			if _, err := os.Stat(filepath.Join(dir, "brigada.sock")); err == nil {
				t.Errorf("%s: an engine socket exists in %s", label, dir)
			}
		}
	}

	code, out := runInit("--yes", "--state-dir", otherState)
	want := "a command run by a job cannot change the config file of the engine that job runs under (config file " + marked + ")"
	if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "--config FILE") {
		t.Errorf("init --state-dir OTHER without --config: exit %d, output %q; want 1 with %q", code, out, want)
	}
	if got, _ := os.ReadFile(marked); !bytes.Equal(got, original) {
		t.Errorf("the marked config file changed: %q", got)
	}
	noEngine("refused init")

	// A private config file gets past the check and ends at the first
	// later step that needs an agent, with none on PATH: no engine and no
	// write of the marked file.
	code, out = runInit("--yes", "--state-dir", otherState, "--config", private)
	if got, _ := os.ReadFile(private); string(got) != "caps.global = 2\n" {
		t.Errorf("the private config file changed: %q", got)
	}
	t.Logf("init --config PRIVATE ended: %s", strings.TrimSpace(out))
	if code != 1 || strings.Contains(out, "cannot change the config file") || strings.Contains(out, "cannot change the engine") {
		t.Errorf("init --config PRIVATE: exit %d, output %q; want 1 past the guard", code, out)
	}
	if got, _ := os.ReadFile(marked); !bytes.Equal(got, original) {
		t.Errorf("the marked config file changed: %q", got)
	}
	noEngine("private config")
}
