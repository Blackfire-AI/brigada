package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/mcp"
	"github.com/Blackfire-AI/brigada/internal/runner"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The job guard's process tests (design §5.8): the built brigada, run as
// whole commands with BRIGADA_JOB_STATE_DIR set, against a canary that
// records every request and whose locks are held by helper processes, so a
// write, a signal or a started engine would show. jobguard_test.go holds
// the guard's unit tests.
//
// A guard that failed here would start engines and send signals, so
// everything a test runs lives in its own throwaway directory: the state
// directories, the home, the config files and the repository. Each process
// carries guardRunVar, which the detached ones inherit, and the cleanup
// kills whatever still does.

// guardRefusal and guardNoStart are the opening words of the guard's two
// messages; what follows them may change.
const (
	guardRefusal = "a command run by a job cannot change the engine that job runs under"
	guardNoStart = "a command run by a job does not start the engine that job runs under"
)

// guardRunVar marks every process of one test; its value is the test's
// directory. The name has no BRIGADA_ prefix, which the agent adapters
// strip from the CLIs they start.
const guardRunVar = "TESTSUPPORT_GUARD_RUN"

// guardWorld is one test's throwaway directory and the marked state
// directory in it.
type guardWorld struct {
	bin    string // the built brigada
	root   string
	marked string // the default state directory below xdg
	xdg    string // XDG_STATE_HOME, which makes marked the default
	config string // a config file that names no state directory
	repo   string // a clone with a usable remote, the working directory
	remote string
	path   string // PATH: git, sh and a claude that is not the real one
}

// newGuardWorld makes the directory, with saved agents and tokens in the
// marked state directory, so that start would have something to start. It
// starts no engine.
func newGuardWorld(t *testing.T) *guardWorld {
	t.Helper()
	bin := testsupport.BuildBrigada(t)
	root, err := filepath.EvalSymlinks(testsupport.ShortStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	w := &guardWorld{
		bin: bin, root: root, xdg: filepath.Join(root, "x"), config: filepath.Join(root, "config"),
		repo: filepath.Join(root, "repo"), remote: testsupport.NewGitRemote(t), path: filepath.Join(root, "bin"),
	}
	w.marked = filepath.Join(w.xdg, "brigada")
	for _, dir := range []string{w.marked, w.path, filepath.Join(root, "home")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.writeConfig(t, w.config, "")
	if err := os.Symlink(w.marked, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"git", "sh"} {
		tool, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tool, filepath.Join(w.path, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := testsupport.WriteExecutable(filepath.Join(w.path, "claude"), []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", w.remote, w.repo).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	for _, kv := range [][2]string{{"user.name", "brigada test"}, {"user.email", "test@brigada.invalid"}} {
		if out, err := exec.Command("git", "-C", w.repo, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatalf("git config: %v: %s", err, out)
		}
	}
	saveAgentLines(t, w.marked, "harness=claude,model=sonnet", "harness=claude,model=haiku")
	if err := lifecycle.EnsureTokenFile(lifecycle.PathsOf(w.marked).Tokens); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.killAll(t) })
	return w
}

// writeConfig writes a machine config file that keeps an engine from
// notifying the desktop and from outliving its test for long.
func (w *guardWorld) writeConfig(t *testing.T, path, stateDir string) {
	t.Helper()
	body := "notify = none\nidle_minutes = 2\n"
	if stateDir != "" {
		body += "state_dir = " + stateDir + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// processes are the live processes of this test: those that carry its
// guardRunVar and, where /proc has no environments, the holders of the
// locks of the state directories in it.
func (w *guardWorld) processes() []int {
	var pids []int
	want := []byte(guardRunVar + "=" + w.root)
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil || !slices.ContainsFunc(bytes.Split(data, []byte{0}), func(kv []byte) bool { return bytes.Equal(kv, want) }) {
			continue
		}
		if !testsupport.ProcGone(pid) {
			pids = append(pids, pid)
		}
	}
	if len(entries) == 0 {
		private := filepath.Join(w.root, "private")
		if pid := lifecycle.EnginePid(lifecycle.PathsOf(private).Lock); pid > 0 {
			pids = append(pids, pid)
		}
		if rec, running, _ := runnerstate.Running(filepath.Join(private, "runner")); running && rec.PID > 0 {
			pids = append(pids, rec.PID)
		}
	}
	return pids
}

// killAll leaves no process of the test behind, however it ended.
func (w *guardWorld) killAll(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		pids := w.processes()
		if len(pids) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("processes %v outlived the test", pids)
			return
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// guardRun is one brigada process to run.
type guardRun struct {
	mark  string // BRIGADA_JOB_STATE_DIR; empty runs without it
	xdg   string // XDG_STATE_HOME; empty leaves the default below the home
	stdin string
}

// env is the environment of a process of the test: nothing of this
// process's own home, default directories or brigada variables, the mark
// included, which a marked check sets here.
func (w *guardWorld) env(r guardRun) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(name, "BRIGADA_") || strings.HasPrefix(name, "XDG_") ||
			slices.Contains([]string{"HOME", "PATH", "CODEX_HOME", "DEEPSEEK_API_KEY"}, name)
	})
	home := filepath.Join(w.root, "home")
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "PATH="+w.path, guardRunVar+"="+w.root)
	if r.xdg != "" {
		env = append(env, "XDG_STATE_HOME="+r.xdg)
	}
	if r.mark != "" {
		env = append(env, runner.JobStateDirVar+"="+r.mark)
	}
	return env
}

// run runs one brigada command in the repository and returns its exit
// code and output. A command that hangs is killed and fails the test.
func (w *guardWorld) run(t *testing.T, r guardRun, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = w.repo, w.env(r), strings.NewReader(r.stdin)
	cmd.WaitDelay = 10 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || err != nil && !errors.As(err, &exit) {
		t.Fatalf("brigada %q did not run to its end: %v\nstdout: %s\nstderr: %s", args, err, out.String(), errb.String())
	}
	return cmd.ProcessState.ExitCode(), out.String(), errb.String()
}

// mustRun is run for a command that must succeed; it returns stdout.
func (w *guardWorld) mustRun(t *testing.T, r guardRun, args ...string) string {
	t.Helper()
	code, out, errs := w.run(t, r, args...)
	if code != 0 {
		t.Fatalf("brigada %q = %d\nstdout: %s\nstderr: %s", args, code, out, errs)
	}
	return out
}

// files is the content of every file of the test's directory by path:
// the state directories, the config files, the home and the repository.
// The store's files are left out, since the canary's own store is open,
// and so is .git, whose index a git status may refresh.
func (w *guardWorld) files(t *testing.T) map[string]string {
	t.Helper()
	store := filepath.Base(lifecycle.PathsOf(w.marked).Store)
	got := map[string]string{}
	err := filepath.WalkDir(w.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if strings.HasPrefix(d.Name(), store) {
			return nil
		}
		got[path] = d.Type().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			got[path] = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// assertFilesUnchanged compares the directory with an earlier files.
func (w *guardWorld) assertFilesUnchanged(t *testing.T, before map[string]string) {
	t.Helper()
	after := w.files(t)
	if maps.Equal(before, after) {
		return
	}
	for path, sum := range after {
		if old, ok := before[path]; !ok || old != sum {
			t.Errorf("%s was written", path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("%s was removed", path)
		}
	}
}

// assertNoProcess: a command that returned left no process behind, so it
// started no engine and no runner.
func (w *guardWorld) assertNoProcess(t *testing.T) {
	t.Helper()
	if pids := w.processes(); len(pids) != 0 {
		t.Errorf("the command left the processes %v running", pids)
		w.killAll(t)
	}
}

// assertRefused: the command ended non-zero with the guard's words and
// the marked directory's path.
func (w *guardWorld) assertRefused(t *testing.T, args []string, code int, stderr string) {
	t.Helper()
	if code == 0 || !strings.Contains(stderr, guardRefusal) || !strings.Contains(stderr, w.marked) {
		t.Errorf("brigada %q = %d, stderr %q; want it refused with %q and %s", args, code, stderr, guardRefusal, w.marked)
	}
}

// guardForm is one way a command comes to the marked directory.
type guardForm struct {
	name string
	args []string // after the command's name
	xdg  string
}

// forms are every way: the default directory, --state-dir, a symlink to
// it and state_dir in the config file. Only the first has the default
// directory be the marked one, so the others prove what they name.
func (w *guardWorld) forms(t *testing.T) []guardForm {
	t.Helper()
	naming := filepath.Join(w.root, "config-state-dir")
	w.writeConfig(t, naming, w.marked)
	return []guardForm{
		{"the default directory", []string{"--config", w.config}, w.xdg},
		{"--state-dir", []string{"--config", w.config, "--state-dir", w.marked}, ""},
		{"a symlink to it", []string{"--config", w.config, "--state-dir", filepath.Join(w.root, "link")}, ""},
		{"state_dir in the config file", []string{"--config", naming}, ""},
	}
}

// explicit is the --state-dir form's arguments for any state directory.
func (w *guardWorld) explicit(state string) []string {
	return []string{"--config", w.config, "--state-dir", state}
}

// guardArgs puts the form's flags after the command's words (the first n
// of command) and before the rest.
func guardArgs(form []string, n int, command ...string) []string {
	return slices.Concat(command[:n], form, command[n:])
}

// guardWrites are the commands that would start, stop, pause or drive the
// engine.
func guardWrites(form []string) [][]string {
	return [][]string{
		guardArgs(form, 1, "pause"),
		guardArgs(form, 1, "resume"),
		guardArgs(form, 1, "stop"),
		guardArgs(form, 1, "stop", "--engine"),
		guardArgs(form, 1, "stop", "--engine", "--drain"),
		guardArgs(form, 1, "start"),
		guardArgs(form, 1, "init", "--yes", "--agent", "harness=claude,model=sonnet", "--signed-in", "claude", "--foreman", "claude/sonnet", "--check", "none"),
		guardArgs(form, 1, "ask", "hello"),
	}
}

// canaryRepo is the project newCanary's store holds.
const canaryRepo = "https://example.invalid/one.git"

// isRead reports whether a recorded request is a GET.
func isRead(request string) bool { return strings.HasPrefix(request, "GET ") }

// assertOnlyReads: requests came, all of them GETs, and nothing else
// touched the canary. It forgets the requests.
func (c *canary) assertOnlyReads(t *testing.T, args []string) {
	t.Helper()
	got := c.takeRequests()
	if len(got) == 0 || slices.ContainsFunc(got, func(r string) bool { return !isRead(r) }) {
		t.Errorf("brigada %q: the canary received %q, want reads alone", args, got)
	}
	c.assertUntouched(t)
}

// TestGuardCanaryHears is the control of the tests below: without the
// mark, and with the mark of another directory, the same commands on the
// same canary do reach it, do signal its helpers and do start an engine
// where none runs. So a canary that saw nothing there is not a deaf one.
func TestGuardCanaryHears(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("another directory marked=%t", marked), func(t *testing.T) {
			w := newGuardWorld(t)
			r := guardRun{}
			if marked {
				r.mark = filepath.Join(w.root, "another")
			}
			form := w.explicit(w.marked)

			idle := w.explicit(filepath.Join(w.root, "private"))
			w.mustRun(t, r, guardArgs(idle, 1, "pause")...)
			if len(w.processes()) == 0 {
				t.Error("pause with no engine running started none that the test sees")
			}
			w.mustRun(t, r, guardArgs(idle, 1, "stop", "--engine")...)
			w.assertNoProcess(t)
			// The cleanup of a test that failed ends an engine left running.
			w.mustRun(t, r, guardArgs(idle, 1, "resume")...)
			w.killAll(t)
			w.assertNoProcess(t)

			canary := newCanary(t, w.marked)
			for _, args := range [][]string{
				guardArgs(form, 1, "pause"),
				guardArgs(form, 1, "resume"),
				guardArgs(form, 1, "start"),
				guardArgs(form, 1, "ask", "--repo", canaryRepo, "hello"),
				guardArgs(form, 1, "budget", "--repo", canaryRepo, "--wakes", "5"),
				guardArgs(form, 2, "project", "foreman", "--repo", canaryRepo, "--harness", "claude", "--model", "haiku"),
				guardArgs(form, 2, "agents", "reset", "claude/sonnet"),
			} {
				canary.takeRequests()
				code, _, errs := w.run(t, r, args...)
				if got := canary.takeRequests(); !slices.ContainsFunc(got, func(r string) bool { return !isRead(r) }) {
					t.Errorf("brigada %q = %d, %q: the canary received %q, want a write", args, code, errs, got)
				}
			}
			w.mustRun(t, r, guardArgs(form, 1, "stop", "--engine")...)
			if engine, runner := canary.holders(t); engine != 0 || runner != 0 {
				t.Errorf("after stop --engine the locks are held by %d and %d, want both helpers signalled", engine, runner)
			}
		})
	}
}

// TestGuardRefusesAJobsWrites: a marked process cannot start, stop, pause
// or drive the engine of the marked directory, whichever way it names it.
// With an engine running the canary gets no request and no signal; with
// none running none is started. Nothing is written, in the state
// directory, the config files, the home or the repository.
func TestGuardRefusesAJobsWrites(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("engine running=%t", live), func(t *testing.T) {
			w := newGuardWorld(t)
			forms := w.forms(t)
			var canary *canary
			if live {
				canary = newCanary(t, w.marked)
			}
			before := w.files(t)
			for _, form := range forms {
				t.Run(form.name, func(t *testing.T) {
					for _, args := range guardWrites(form.args) {
						code, _, errs := w.run(t, guardRun{mark: w.marked, xdg: form.xdg}, args...)
						w.assertRefused(t, args, code, errs)
						w.assertNoProcess(t)
						w.assertFilesUnchanged(t, before)
						if live {
							canary.assertUntouched(t)
						}
						if t.Failed() {
							t.Fatalf("after brigada %q", args)
						}
					}
				})
			}
		})
	}
}

// TestGuardServesAJobsReads: a marked process reads the status and the
// history of the marked directory's engine. With none running the
// commands say so, and why they start none.
func TestGuardServesAJobsReads(t *testing.T) {
	t.Run("engine running", func(t *testing.T) {
		w := newGuardWorld(t)
		forms := w.forms(t)
		canary := newCanary(t, w.marked)
		for _, form := range forms {
			r := guardRun{mark: w.marked, xdg: form.xdg}
			status := guardArgs(form.args, 1, "status")
			if out := w.mustRun(t, r, status...); !strings.Contains(out, "jobs:") {
				t.Errorf("%s: status printed %q, want the jobs", form.name, out)
			}
			canary.assertOnlyReads(t, status)
			hist := guardArgs(form.args, 1, "history")
			w.mustRun(t, r, hist...)
			canary.assertOnlyReads(t, hist)
			w.assertNoProcess(t)
		}
	})
	t.Run("no engine running", func(t *testing.T) {
		w := newGuardWorld(t)
		forms := w.forms(t)
		before := w.files(t)
		for _, form := range forms {
			for _, name := range []string{"status", "history"} {
				args := guardArgs(form.args, 1, name)
				code, _, errs := w.run(t, guardRun{mark: w.marked, xdg: form.xdg}, args...)
				if code == 0 || !strings.Contains(errs, "no engine is answering on ") ||
					!strings.Contains(errs, guardNoStart) || !strings.Contains(errs, w.marked) {
					t.Errorf("brigada %q = %d, stderr %q; want it to say no engine answers and why none is started", args, code, errs)
				}
				w.assertNoProcess(t)
				w.assertFilesUnchanged(t, before)
			}
		}
	})
}

// TestGuardLeavesAnotherDirectoryAlone: a marked process with another
// state directory sets up, starts, reads, pauses and stops a private
// engine as without the mark, and the marked one hears none of it.
func TestGuardLeavesAnotherDirectoryAlone(t *testing.T) {
	w := newGuardWorld(t)
	canary := newCanary(t, w.marked)
	private := filepath.Join(w.root, "private")
	config := filepath.Join(w.root, "config-private")
	w.writeConfig(t, config, "")
	form := []string{"--config", config, "--state-dir", private}
	r := guardRun{mark: w.marked}

	// The init of guardWrites, so its refusal there is the guard's alone.
	i := slices.IndexFunc(guardWrites(form), func(args []string) bool { return args[0] == "init" })
	w.mustRun(t, r, guardWrites(form)[i]...)
	if engine := lifecycle.EnginePid(lifecycle.PathsOf(private).Lock); engine <= 0 {
		t.Error("init started no private engine")
	}
	w.mustRun(t, r, guardArgs(form, 1, "pause")...)
	if out := w.mustRun(t, r, guardArgs(form, 1, "status")...); !strings.Contains(out, "paused:") {
		t.Errorf("status after pause printed %q, want the pause", out)
	}
	w.mustRun(t, r, guardArgs(form, 1, "resume")...)
	if out := w.mustRun(t, r, guardArgs(form, 1, "status")...); strings.Contains(out, "paused:") {
		t.Errorf("status after resume printed %q, want no pause", out)
	}
	w.mustRun(t, r, guardArgs(form, 1, "budget", "--wakes", "7")...)
	if out := w.mustRun(t, r, guardArgs(form, 1, "budget")...); !strings.Contains(out, "7 per day") {
		t.Errorf("budget printed %q, want the 7 that were set", out)
	}
	w.mustRun(t, r, guardArgs(form, 1, "history")...)
	w.mustRun(t, r, guardArgs(form, 1, "stop", "--engine")...)
	w.assertNoProcess(t)

	// With no runner to restart, the agents file alone changes.
	w.mustRun(t, r, guardArgs(form, 2, "agents", "add", "claude/haiku")...)
	if got := loadAgentLines(t, private); len(got) != 2 {
		t.Errorf("agents add left %q, want a second line", got)
	}
	w.mustRun(t, r, guardArgs(form, 2, "agents", "remove", "claude/haiku")...)
	if got := loadAgentLines(t, private); len(got) != 1 {
		t.Errorf("agents remove left %q, want one line", got)
	}
	canary.assertUntouched(t)

	// init wrote its caps to the config file it was given, not to the
	// default one of the test's own home.
	if fileExists(filepath.Join(w.root, "home", ".config", "brigada", "config")) {
		t.Error("the default config file was written")
	}
}

// TestGuardSplitsShowAndSet: a command that both shows and sets shows,
// and is refused when it sets; the agents commands write nothing.
func TestGuardSplitsShowAndSet(t *testing.T) {
	w := newGuardWorld(t)
	canary := newCanary(t, w.marked)
	form := w.explicit(w.marked)
	r := guardRun{mark: w.marked}
	before := w.files(t)
	for _, c := range []struct {
		show []string
		set  []string
	}{
		{guardArgs(form, 1, "budget", "--repo", canaryRepo), []string{"--wakes", "5"}},
		{guardArgs(form, 2, "project", "foreman", "--repo", canaryRepo), []string{"--harness", "claude", "--model", "haiku"}},
	} {
		shown := w.mustRun(t, r, c.show...)
		canary.assertOnlyReads(t, c.show)
		set := slices.Concat(c.show, c.set)
		code, _, errs := w.run(t, r, set...)
		w.assertRefused(t, set, code, errs)
		canary.assertOnlyReads(t, set)
		if again := w.mustRun(t, r, c.show...); again != shown {
			t.Errorf("brigada %q printed %q before the refusal and %q after it", c.show, shown, again)
		}
		canary.assertOnlyReads(t, c.show)
	}
	for _, args := range [][]string{
		guardArgs(form, 2, "agents", "add", "claude/opus"),
		guardArgs(form, 2, "agents", "remove", "claude/haiku"),
		guardArgs(form, 2, "agents", "update", "--yes"),
		guardArgs(form, 2, "agents", "reset", "claude/sonnet"),
		guardArgs(form, 2, "agent", "reset", "claude/sonnet"),
	} {
		code, _, errs := w.run(t, r, args...)
		w.assertRefused(t, args, code, errs)
		canary.assertUntouched(t)
	}
	w.assertFilesUnchanged(t, before)
	w.assertNoProcess(t)
}

// mcpAnswer is the part of a tools/call answer the tests read.
type mcpAnswer struct {
	ID     int `json:"id"`
	Result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a mcpAnswer) text() string {
	var b strings.Builder
	for _, c := range a.Result.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

// served reports whether the tool did its work.
func (a mcpAnswer) served() bool { return a.Error == nil && !a.Result.IsError }

// mcpCall is one tools/call line.
func mcpCall(id int, tool string, args map[string]any) string {
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		panic(err)
	}
	return string(line) + "\n"
}

// TestGuardUserMCPServers: `brigada mcp --client` and `--coordinator`
// bear the user's token, so in a marked process they answer status,
// refuse ask_foreman as a tool error, and start no engine.
func TestGuardUserMCPServers(t *testing.T) {
	for _, selector := range []string{"--client", "--coordinator"} {
		t.Run(selector, func(t *testing.T) {
			w := newGuardWorld(t)
			args := guardArgs(w.explicit(w.marked), 1, "mcp", selector)
			ask := func(id int) string {
				return mcpCall(id, "ask_foreman", map[string]any{"text": "hello", "repo_url": canaryRepo})
			}

			code, out, errs := w.run(t, guardRun{mark: w.marked, stdin: ask(1)}, args...)
			if code == 0 || out != "" || !strings.Contains(errs, guardNoStart) {
				t.Errorf("with no engine: exit %d, stdout %q, stderr %q; want it to say why none is started", code, out, errs)
			}
			w.assertNoProcess(t)

			canary := newCanary(t, w.marked)
			// One call per process, so each one's requests are its own.
			call := func(r guardRun) mcpAnswer {
				t.Helper()
				var a mcpAnswer
				out := w.mustRun(t, r, args...)
				if err := json.Unmarshal([]byte(out), &a); err != nil {
					t.Fatalf("decode %q: %v", out, err)
				}
				return a
			}
			if a := call(guardRun{mark: w.marked, stdin: mcpCall(1, "status", map[string]any{})}); !a.served() || !strings.Contains(a.text(), "jobs:") {
				t.Errorf("status answered %+v, want the jobs", a)
			}
			canary.assertOnlyReads(t, args)
			if a := call(guardRun{mark: w.marked, stdin: ask(2)}); !a.Result.IsError || !strings.Contains(a.text(), guardRefusal) || !strings.Contains(a.text(), w.marked) {
				t.Errorf("ask_foreman answered %+v, want the guard's refusal", a)
			}
			if got := canary.takeRequests(); slices.ContainsFunc(got, func(r string) bool { return !isRead(r) }) {
				t.Errorf("the refused ask_foreman sent %q", got)
			}
			canary.assertUntouched(t)
			w.assertNoProcess(t)

			// The control: without the mark the same call arrives.
			if a := call(guardRun{stdin: ask(3)}); !a.served() {
				t.Errorf("unmarked, ask_foreman answered %+v, want it served", a)
			}
			if got := canary.takeRequests(); !slices.ContainsFunc(got, func(r string) bool { return !isRead(r) }) {
				t.Errorf("unmarked, the canary received %q, want a write", got)
			}
		})
	}
}

// fakeGuardClaudeArg runs the test binary as the claude CLI of the turns
// and the chat of TestGuardTurnsReachTheirTools.
const fakeGuardClaudeArg = "fake-guard-claude"

// guardSession is what one fake claude session saw and did.
type guardSession struct {
	Mark      string    // the mark the session inherited
	Status    mcpAnswer // the bridge's status tool
	Write     mcpAnswer // a writing tool of the bridge
	ReadCode  int       // `brigada status` run by the session
	PauseCode int       // `brigada pause` run by the session
	PauseErr  string
}

// fakeGuardClaude stands in for a claude session: args are the record
// directory, the brigada binary, the state directory, the config file,
// then the CLI's own arguments. It calls two tools of the bridge its MCP
// config names and runs two brigada commands, all with the mark set, and
// records what came back as <session>.json.
func fakeGuardClaude(args []string) error {
	record, brigada, state, config, cli := args[0], args[1], args[2], args[3], args[4:]
	i := slices.Index(cli, "--mcp-config")
	if i < 0 || i+1 >= len(cli) {
		return nil // a probe of the CLI, not a session
	}
	headless := slices.Contains(cli, "-p")
	name, tool, toolArgs := "foreman", "ask_user", map[string]any{"text": "a question of the session"}
	if !headless {
		name = "attached"
	}

	s := guardSession{Mark: os.Getenv(runner.JobStateDirVar)}
	if err := os.Setenv(runner.JobStateDirVar, state); err != nil {
		return err
	}
	answers, err := callGuardBridge(cli[i+1], mcpCall(1, "status", map[string]any{}), mcpCall(2, tool, toolArgs))
	if err != nil {
		return err
	}
	s.Status, s.Write = answers[0], answers[1]
	brigadaDo := func(name string) (int, string) {
		cmd := exec.Command(brigada, name, "--config", config, "--state-dir", state)
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Run(); cmd.ProcessState == nil {
			return -1, err.Error()
		}
		return cmd.ProcessState.ExitCode(), errb.String()
	}
	s.ReadCode, _ = brigadaDo("status")
	s.PauseCode, s.PauseErr = brigadaDo("pause")

	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Renamed into place, so a record that exists is whole.
	tmp := filepath.Join(record, name+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(record, name+".json")); err != nil {
		return err
	}
	if headless {
		fmt.Println(`{"type":"system","subtype":"init","session_id":"guard-` + name + `"}`)
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"guard-` + name + `"}`)
	}
	return nil
}

// callGuardBridge starts the bridge the MCP config names, as the harness
// does, and returns its answer to each line.
func callGuardBridge(config string, lines ...string) ([]mcpAnswer, error) {
	data, err := os.ReadFile(config)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	srv, ok := cfg.Servers[mcp.ServerName]
	if !ok {
		return nil, fmt.Errorf("no %s server in %s", mcp.ServerName, config)
	}
	cmd := exec.Command(srv.Command, srv.Args...)
	cmd.Env = os.Environ()
	for k, v := range srv.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var answers []mcpAnswer
	r := bufio.NewReader(out)
	for _, line := range lines {
		if _, err = io.WriteString(in, line); err != nil {
			break
		}
		var a mcpAnswer
		if err = json.NewDecoder(r).Decode(&a); err != nil {
			break
		}
		answers = append(answers, a)
	}
	in.Close()
	if werr := cmd.Wait(); err == nil {
		err = werr
	}
	return answers, err
}

// TestGuardTurnsReachTheirTools: a real engine and runner in a private
// directory run a foreman turn, and the user attaches a chat. Each
// session's bridge, `brigada mcp --socket` with the mark set,
// serves a read and a write, while the session's own `brigada pause` on
// that directory is refused. The engine is started by a process marked
// with another directory: the runner replaces that mark with its own.
func TestGuardTurnsReachTheirTools(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w := newGuardWorld(t)
	private, record := filepath.Join(w.root, "private"), filepath.Join(w.root, "record")
	if err := os.MkdirAll(record, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec " + shellQuote(self) + " " + fakeGuardClaudeArg
	for _, arg := range []string{record, w.bin, private, w.config} {
		script += " " + shellQuote(arg)
	}
	if err := testsupport.WriteExecutable(filepath.Join(w.path, "claude"), []byte(script+" \"$@\"\n")); err != nil {
		t.Fatal(err)
	}
	saveAgentLines(t, private, "harness=claude,model=sonnet")
	form := w.explicit(private)
	started, user := guardRun{mark: w.marked}, guardRun{}
	w.mustRun(t, started, guardArgs(form, 1, "start")...)

	logs := func() string {
		var b strings.Builder
		for _, name := range []string{"engine.log", "runner.log"} {
			data, _ := os.ReadFile(filepath.Join(private, name))
			fmt.Fprintf(&b, "%s:\n%s\n", name, data)
		}
		return b.String()
	}
	session := func(name, wantMark string) {
		t.Helper()
		path := filepath.Join(record, name+".json")
		var data []byte
		deadline := time.Now().Add(2 * time.Minute)
		for {
			var err error
			if data, err = os.ReadFile(path); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the %s session left no record: %v\n%s", name, err, logs())
			}
			time.Sleep(50 * time.Millisecond)
		}
		var s guardSession
		if err := json.Unmarshal(data, &s); err != nil {
			t.Fatal(err)
		}
		if s.Mark != wantMark {
			t.Errorf("the %s session inherited the mark %q, want %q", name, s.Mark, wantMark)
		}
		if !s.Status.served() || !strings.Contains(s.Status.text(), "jobs:") {
			t.Errorf("the %s session's status tool answered %+v, want the jobs", name, s.Status)
		}
		if !s.Write.served() {
			t.Errorf("the %s session's writing tool answered %+v, want it served", name, s.Write)
		}
		if s.ReadCode != 0 {
			t.Errorf("the %s session's `brigada status` exited %d, want 0", name, s.ReadCode)
		}
		if s.PauseCode == 0 || !strings.Contains(s.PauseErr, guardRefusal) || !strings.Contains(s.PauseErr, private) {
			t.Errorf("the %s session's `brigada pause` = %d, %q; want it refused", name, s.PauseCode, s.PauseErr)
		}
	}

	w.mustRun(t, user, guardArgs(form, 2, "project", "foreman", "--harness", "claude", "--model", "sonnet")...)
	w.mustRun(t, user, guardArgs(form, 1, "ask", "look around")...)
	session("foreman", private)

	// The client starts the chat, not the runner, so nothing marks it; the
	// session sets the mark for its bridge and its commands itself.
	w.mustRun(t, user, guardArgs(form, 1, "attach")...)
	session("attached", "")

	if out := w.mustRun(t, user, guardArgs(form, 1, "status")...); strings.Contains(out, "paused:") {
		t.Errorf("the engine is paused after the sessions: %s", out)
	}
	w.mustRun(t, started, guardArgs(form, 1, "stop", "--engine")...)
	w.assertNoProcess(t)
}
