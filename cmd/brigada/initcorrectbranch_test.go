package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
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

// Init corrects a project's recorded default branch (§13.1 step 5). Every
// remote here is a real bare repository.

const (
	correctionWords = "main (recorded for this project); it will be corrected from main to master: the remote does not have main, and its HEAD names master"
	promiseWords    = "a recorded branch the remote does not have will be corrected to master"
	elsewhereWords  = "main (recorded for this project); nothing is corrected: the remote's HEAD names develop, but the remote has main too; to land on another branch, set land_target"
	unaskedWords    = "nothing is corrected: the remote could not be asked: "
	namelessWords   = "nothing is corrected: the remote's HEAD names no branch (a repository with no commits, or a detached HEAD)"
	correctedWords  = "Default branch: corrected from main to master"
)

func flatWords(s string) string { return strings.Join(strings.Fields(s), " ") }

// planLine is the plan's `Default branch:` line of a wrapped output.
func planLine(t *testing.T, out string) string {
	t.Helper()
	_, rest, ok := strings.Cut(flatWords(out), "Default branch: ")
	line, _, end := strings.Cut(rest, " What workers may do:")
	if !ok || !end {
		t.Fatalf("no plan line of the default branch:\n%s", out)
	}
	return line
}

// recordProject records branch as the default branch of a new project.
func recordProject(t *testing.T, state, remote, branch string) {
	t.Helper()
	if _, err := branchClient(t, state).WithDefaultBranch(branch).SetProjectForeman(context.Background(), remote, "claude", "sonnet", ""); err != nil {
		t.Fatal(err)
	}
}

func archiveProject(t *testing.T, state, remote string) {
	t.Helper()
	if _, err := branchClient(t, state).ArchiveProject(context.Background(), remote, true); err != nil {
		t.Fatal(err)
	}
}

// storeInt reads one number from the engine's store.
func storeInt(t *testing.T, state, query string) int64 {
	t.Helper()
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int64
	if err := st.View(context.Background(), func(tx *sql.Tx) error { return tx.QueryRow(query).Scan(&n) }); err != nil {
		t.Fatal(err)
	}
	return n
}

func corrections(t *testing.T, state string) int64 {
	t.Helper()
	return storeInt(t, state, "SELECT COUNT(*) FROM events WHERE kind = 'default_branch_corrected'")
}

// TestInitPlanSaysWhatItCorrects: the plan's line in each case a running
// engine makes, and a probe that changes neither the folder nor the record.
func TestInitPlanSaysWhatItCorrects(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	onlyMaster := func(t *testing.T) string { return testsupport.NewBareRepo(t, "master", "master") }
	gone := func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone.git") }
	const removedLead = "the one the project already records; "
	for _, c := range []struct {
		name     string
		make     func(t *testing.T) string
		recorded string // empty for a new project
		removed  bool
		want     string
		prefix   bool // want is followed by git's own words
	}{
		{"same branch", func(t *testing.T) string { return testsupport.NewBareRepo(t, "main", "main") }, "main", false, "main (recorded for this project)", false},
		{"missing branch", onlyMaster, "main", false, correctionWords, false},
		{"HEAD elsewhere", func(t *testing.T) string { return testsupport.NewBareRepo(t, "develop", "main", "develop") }, "main", false, elsewhereWords, false},
		{"unreachable", gone, "main", false, "main (recorded for this project); " + unaskedWords, true},
		{"no commits", func(t *testing.T) string { return testsupport.NewBareRepo(t, "main") }, "main", false, "main (recorded for this project); " + namelessWords, false},
		{"removed", onlyMaster, "main", true, removedLead + "the remote's HEAD names master; " + promiseWords, false},
		{"removed, unreachable", gone, "main", true, removedLead + unaskedWords, true},
		{"removed, no commits", func(t *testing.T) string { return testsupport.NewBareRepo(t, "main") }, "main", true, removedLead + namelessWords, false},
		{"new project", onlyMaster, "", false, "master (the remote's HEAD names it; the new project records it)", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			remote := c.make(t)
			if c.recorded != "" {
				recordProject(t, state, remote, c.recorded)
			}
			if c.removed {
				archiveProject(t, state, remote)
			}
			dir := branchClone(t, remote)
			fakeInitPATH(t, "claude", "codex")
			before := snapshotTree(t, dir)
			code, out, errOut := runWithStdin(t, ctx, state, "", branchProbe)
			if code != 0 || errOut != "" {
				t.Fatalf("probe = %d\n%s\n%s", code, out, errOut)
			}
			if line := planLine(t, out); line != c.want && !(c.prefix && strings.HasPrefix(line, c.want) && len(line) > len(c.want)) {
				t.Errorf("the line is %q, want %q", line, c.want)
			}
			if after := snapshotTree(t, dir); !reflect.DeepEqual(before, after) {
				t.Errorf("the probe changed the folder")
			}
			if c.recorded != "" {
				if c.removed {
					recordProject(t, state, remote, "trunk") // a known project ignores it
				}
				if got := recordedFor(t, state, remote); got != c.recorded {
					t.Errorf("the probe left %q recorded, want %q", got, c.recorded)
				}
			}
			if n := corrections(t, state); n != 0 {
				t.Errorf("the probe left %d corrections in the history", n)
			}
		})
	}
}

// TestInitPlanPromisesTheCorrectionWithNoEngine: with no engine running the
// line stays and the sentence on the correction follows, where the remote
// names a branch.
func TestInitPlanPromisesTheCorrectionWithNoEngine(t *testing.T) {
	const tail = "; no engine is running; a new project records it)"
	for _, c := range []struct{ name, remote, want string }{
		{"only master", testsupport.NewBareRepo(t, "master", "master"), "master (the remote's HEAD names it" + tail + "; " + promiseWords},
		{"no commits", testsupport.NewBareRepo(t, "master"), "main (a guess, the remote's HEAD names no branch" + tail},
		{"unreachable", filepath.Join(t.TempDir(), "gone.git"), "main (a guess, the remote could not be asked" + tail},
	} {
		t.Run(c.name, func(t *testing.T) {
			branchClone(t, c.remote)
			fakeInitPATH(t, "claude", "codex")
			state := filepath.Join(testsupport.ShortStateDir(t), "absent")
			code, out, errOut := runWithStdin(t, context.Background(), state, "", branchProbe)
			if code != 0 || errOut != "" {
				t.Fatalf("probe = %d\n%s\n%s", code, out, errOut)
			}
			if line := planLine(t, out); line != c.want {
				t.Errorf("the line is %q, want %q", line, c.want)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Errorf("the probe created the state directory: %v", err)
			}
		})
	}
}

// silentEngine answers as an engine that knows remote's project and does
// not say which branch it records.
func silentEngine(t *testing.T, remote string) string {
	t.Helper()
	canon, err := engine.Canonicalize(remote)
	if err != nil {
		t.Fatal(err)
	}
	paths := lifecycle.PathsOf(testsupport.ShortStateDir(t))
	if err := os.WriteFile(paths.Tokens, []byte("user client client-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "{}") })
	mux.HandleFunc("/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"project_id": 1, "repo_url": canon}})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return filepath.Dir(paths.Socket)
}

// TestInitWithAnEngineThatHidesTheBranch: the plan has the sentence on the
// correction, and apply, which still can't read the branch, says so and
// goes on.
func TestInitWithAnEngineThatHidesTheBranch(t *testing.T) {
	remote := testsupport.NewBareRepo(t, "master", "master")
	dir := branchClone(t, remote)
	fakeInitPATH(t, "claude", "codex")
	state := silentEngine(t, remote)
	code, out, errOut := runWithStdin(t, context.Background(), state, "", branchProbe)
	if code != 0 || errOut != "" {
		t.Fatalf("probe = %d\n%s\n%s", code, out, errOut)
	}
	want := "the one the project already records; the remote's HEAD names master; " + promiseWords
	if line := planLine(t, out); line != want {
		t.Errorf("the line is %q, want %q", line, want)
	}
	client := branchClient(t, state)
	p := plannedBranch(t.Context(), client, remote, dir)
	p.planCorrection(t.Context(), remote, dir)
	var said bytes.Buffer
	if err := p.correct(t.Context(), client, remote, dir, &said); err != nil {
		t.Fatal(err)
	}
	if got := flatWords(said.String()); !strings.Contains(got, "nothing is corrected: the engine does not say which one it is") {
		t.Errorf("apply says %q", got)
	}
}

// TestInitCorrectionOverAStaleBranch: a branch another command recorded
// meanwhile is printed, not corrected and no error; a call the engine
// refuses is one.
func TestInitCorrectionOverAStaleBranch(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	client := branchClient(t, state)
	remote := testsupport.NewBareRepo(t, "master", "master")
	dir := branchClone(t, remote)
	recordProject(t, state, remote, "main")
	p := plannedBranch(ctx, client, remote, dir)
	p.planCorrection(ctx, remote, dir)
	if !p.corrects {
		t.Fatalf("the plan corrects nothing: %+v", p)
	}
	if _, err := client.CorrectDefaultBranch(ctx, remote, "main", "trunk"); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(*bytes.Buffer) error{
		"read before the call": func(out *bytes.Buffer) error { return p.correct(ctx, client, remote, dir, out) },
		"answered by the call": func(out *bytes.Buffer) error { return correctRecorded(ctx, client, remote, "main", "master", out) },
	} {
		var out bytes.Buffer
		if err := call(&out); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := flatWords(out.String()); got != "Default branch: trunk (recorded for this project meanwhile); nothing is corrected" {
			t.Errorf("%s: init says %q", name, got)
		}
	}
	if got := recordedFor(t, state, remote); got != "trunk" || corrections(t, state) != 1 {
		t.Errorf("recorded %q after %d corrections, want trunk after one", got, corrections(t, state))
	}
	archiveProject(t, state, remote)
	if err := correctRecorded(ctx, client, remote, "trunk", "master", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "correcting its default branch from trunk to master failed") {
		t.Errorf("a refused call: err = %v", err)
	}
}

// wholeInit sets up whole runs of init on a remote: the first records
// main, as HEAD names it.
type wholeInit struct {
	t             *testing.T
	remote, state string
}

func newWholeInit(t *testing.T) *wholeInit {
	t.Helper()
	w := &wholeInit{t: t, remote: testsupport.NewBareRepo(t, "main", "main"), state: testsupport.ShortStateDir(t)}
	quietGitMaintenance(t, w.remote)
	dir := branchClone(t, w.remote)
	// An unreachable remote still has a place to push to.
	pushRemote := testsupport.NewBareRepo(t, "main")
	quietGitMaintenance(t, pushRemote)
	gitIn(t, dir, "remote", "set-url", "--push", "origin", pushRemote)
	fakeInitPATH(t, "claude", "codex")
	initApplyCleanup(t, w.state)
	w.run()
	if got := recordedFor(t, w.state, w.remote); got != "main" {
		t.Fatalf("the first init recorded %q, want main", got)
	}
	return w
}

// quietGitMaintenance turns off git's automatic garbage collection and
// background maintenance in a bare remote, as NewGitRemote does: a push
// starts detached maintenance inside the remote, which can outlive the
// engine and the runner and write into it while the test deletes it.
func quietGitMaintenance(t *testing.T, remote string) {
	t.Helper()
	gitIn(t, remote, "config", "gc.auto", "0")
	gitIn(t, remote, "config", "maintenance.auto", "false")
}

// run is init with the same harness, model and effort each time.
func (w *wholeInit) run() string {
	w.t.Helper()
	code, out, errOut := initFixedParallel(w.t, w.state, "", "--yes",
		"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
		"--signed-in", "claude,codex", "--check", "true")
	if code != 0 {
		w.t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	return out
}

// renameMain leaves the remote with master alone.
func (w *wholeInit) renameMain() {
	w.t.Helper()
	gitIn(w.t, w.remote, "branch", "-m", "main", "master")
}

func (w *wholeInit) set(values map[string]string) {
	w.t.Helper()
	if _, err := branchClient(w.t, w.state).SetProjectSettings(context.Background(), w.remote, values); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wholeInit) landTarget() string {
	w.t.Helper()
	settings, err := branchClient(w.t, w.state).ProjectSettings(context.Background(), w.remote)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range settings.Settings {
		if s.Key == engine.SettingLandTarget {
			return s.Value
		}
	}
	w.t.Fatal("no land_target")
	return ""
}

// missingEntries counts the needs-you entries of a missing default branch.
func (w *wholeInit) missingEntries() int {
	w.t.Helper()
	st, err := branchClient(w.t, w.state).Status(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	n := 0
	for _, it := range st.NeedsYou {
		if it.State == "default_branch_missing" {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited two minutes for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stopDetachedEngine ends the engine an init started, and waits for it.
func stopDetachedEngine(t *testing.T, state string) {
	t.Helper()
	paths := lifecycle.PathsOf(state)
	data, err := os.ReadFile(paths.Lock)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 || pid == os.Getpid() {
		t.Fatalf("the engine's pid %q: %v", data, err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the engine to stop", func() bool {
		return syscall.Kill(pid, 0) != nil || (lifecycle.EnginePid(paths.Lock) == 0 && !lifecycle.EngineRunning(context.Background(), paths.Socket))
	})
}

// stopRunner ends the runner an init started, which would start the engine
// again.
func stopRunner(t *testing.T, state string) {
	t.Helper()
	dir := filepath.Join(state, "runner")
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running || rec.PID <= 1 {
		t.Fatalf("the runner = %+v, %t, %v", rec, running, err)
	}
	if err := syscall.Kill(rec.PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the runner to stop", func() bool {
		_, live, err := runnerstate.Running(dir)
		return err == nil && !live
	})
}

func useBuiltBrigada(t *testing.T) {
	t.Helper()
	old := initBinary
	initBinary = testsupport.BuildBrigada(t)
	t.Cleanup(func() { initBinary = old })
}

// assertCorrected checks a rerun that corrected main to master: its words,
// the record, and the history, which names both.
func (w *wholeInit) assertCorrected(out string) {
	w.t.Helper()
	if got := strings.Count(flatWords(out), correctedWords); got != 1 {
		w.t.Errorf("init says %q %d times, want once:\n%s", correctedWords, got, out)
	}
	if got := recordedFor(w.t, w.state, w.remote); got != "master" {
		w.t.Errorf("recorded %q, want master", got)
	}
	code, hist, errOut := runWithStdin(w.t, context.Background(), w.state, "", []string{"history"})
	if code != 0 || strings.Count(flatWords(hist), "default branch corrected from main to master") != 1 {
		w.t.Errorf("history = %d, want the correction once:\n%s%s", code, hist, errOut)
	}
}

// TestInitRerunCorrectsTheRecordedDefaultBranch is the whole rerun, its
// foreman unchanged.
func TestInitRerunCorrectsTheRecordedDefaultBranch(t *testing.T) {
	useBuiltBrigada(t)

	t.Run("no land target", func(t *testing.T) {
		w := newWholeInit(t)
		w.renameMain()
		out := w.run()
		if line := planLine(t, out); line != correctionWords {
			t.Errorf("the line is %q, want %q", line, correctionWords)
		}
		w.assertCorrected(out)
		if strings.Contains(out, "land_target still names") {
			t.Errorf("init warns of a land target nobody set:\n%s", out)
		}
		again := w.run()
		if line := planLine(t, again); line != "master (recorded for this project)" || strings.Contains(again, "corrected") {
			t.Errorf("a third run still speaks of a correction: %q\n%s", line, again)
		}
	})

	t.Run("a failing sync", func(t *testing.T) {
		w := newWholeInit(t)
		w.renameMain()
		w.set(map[string]string{"land_target": "master", "plan_review": "false"})
		if _, err := branchClient(t, w.state).CreatePlan(context.Background(), api.PlanCreate{
			RepoURL: w.remote, Title: "waits for the sync",
			Tasks: []api.PlanTask{{Title: "ask", Name: "ask", Spec: "say hello", Class: "answer"}},
		}, ""); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the sync to report the missing branch", func() bool { return w.missingEntries() == 1 })
		w.assertCorrected(w.run())
		if n := w.missingEntries(); n != 0 {
			t.Errorf("%d needs-you entries of the missing branch stay", n)
		}
		// The task the sync held is leased with no other sync before it.
		waitFor(t, "the held task to be leased", func() bool {
			return storeInt(t, w.state, "SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status != 'queued'") > 0
		})
		if n := storeInt(t, w.state, "SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status IN ('queued', 'leased', 'running')"); n != 0 {
			t.Errorf("%d syncs are live after the correction", n)
		}
		if n := storeInt(t, w.state, `SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND created_at >
			(SELECT MAX(created_at) FROM events WHERE kind = 'default_branch_corrected')`); n != 0 {
			t.Errorf("%d syncs were queued after the correction", n)
		}
	})

	t.Run("the land target is the missing branch", func(t *testing.T) {
		w := newWholeInit(t)
		w.renameMain()
		w.set(map[string]string{"land_target": "main"})
		out := w.run()
		w.assertCorrected(out)
		want := "land_target still names main, which the remote does not have: the next landing would create main again from master; to clear the setting, run `brigada project set land_target=`"
		if !strings.Contains(flatWords(out), want) {
			t.Errorf("init lacks %q:\n%s", want, out)
		}
		if got := w.landTarget(); got != "main" {
			t.Errorf("land_target = %q, want main kept", got)
		}
	})

	t.Run("the land target of the project file is the missing branch", func(t *testing.T) {
		w := newWholeInit(t)
		w.renameMain()
		f, err := os.OpenFile(engine.ProjectConfigPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("land_target: main\n"); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		out := w.run()
		w.assertCorrected(out)
		if want := "to clear the setting, remove it from .brigada/project.yaml and run `brigada project import`"; !strings.Contains(flatWords(out), want) {
			t.Errorf("init lacks %q:\n%s", want, out)
		}
	})

	for _, engineUp := range []bool{true, false} {
		t.Run(fmt.Sprintf("a removed project, engine running %t", engineUp), func(t *testing.T) {
			w := newWholeInit(t)
			w.renameMain()
			archiveProject(t, w.state, w.remote)
			want := "the one the project already records; the remote's HEAD names master; " + promiseWords
			if !engineUp {
				// Interactive init starts the stopped engine before the
				// foreman question, so the plan reads the archived project
				// from it as with an engine already running.
				stopRunner(t, w.state)
				stopDetachedEngine(t, w.state)
			}
			out := w.run()
			if line := planLine(t, out); line != want {
				t.Errorf("the line is %q, want %q", line, want)
			}
			w.assertCorrected(out)
		})
	}
}

// TestInitRerunCorrectsNothing: a recorded branch init has no reason, or no
// way, to correct stays. Init says why in the plan, and after the import
// where the plan could not know the branch.
func TestInitRerunCorrectsNothing(t *testing.T) {
	useBuiltBrigada(t)
	const recorded = "main (recorded for this project)"
	for _, c := range []struct {
		name   string
		change func(t *testing.T, remote string)
		want   string // what the line says, or starts with; empty for nothing
	}{
		{"HEAD on main", func(*testing.T, string) {}, ""},
		{"HEAD on develop", func(t *testing.T, remote string) {
			gitIn(t, remote, "branch", "develop", "main")
			gitIn(t, remote, "symbolic-ref", "HEAD", "refs/heads/develop")
		}, elsewhereWords},
		{"unreachable", func(t *testing.T, remote string) {
			if err := os.Rename(remote, remote+"-gone"); err != nil {
				t.Fatal(err)
			}
		}, recorded + "; " + unaskedWords},
		{"no commits", func(t *testing.T, remote string) {
			gitIn(t, remote, "update-ref", "-d", "refs/heads/main")
		}, recorded + "; " + namelessWords},
	} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, removed %t", c.name, removed), func(t *testing.T) {
				w := newWholeInit(t)
				c.change(t, w.remote)
				if removed {
					archiveProject(t, w.state, w.remote)
				}
				out := w.run()
				line := planLine(t, out)
				_, after, _ := strings.Cut(flatWords(out), "Push probe:")
				switch {
				case removed:
					if c.want != "" && !strings.Contains(after, "Default branch: "+c.want) {
						t.Errorf("after the import init lacks %q:\n%s", c.want, out)
					}
					if c.want == "" && strings.Contains(after, "Default branch:") {
						t.Errorf("init speaks of a branch that is right:\n%s", out)
					}
				case c.want == "" && line != recorded, !strings.HasPrefix(line, c.want):
					t.Errorf("the line is %q, want %q", line, c.want)
				case strings.Contains(after, "Default branch:"):
					t.Errorf("init says it again after the import:\n%s", out)
				}
				if got := recordedFor(t, w.state, w.remote); got != "main" || corrections(t, w.state) != 0 {
					t.Errorf("recorded %q after %d corrections, want main after none", got, corrections(t, w.state))
				}
			})
		}
	}
}

// parentInit runs init in a folder of one child per remote.
func parentInit(t *testing.T, ctx context.Context, state string, probe bool, remotes ...string) string {
	t.Helper()
	parent := t.TempDir()
	for i, r := range remotes {
		parentRepo(t, parent, fmt.Sprintf("child%d", i), r)
	}
	fakeInitPATH(t)
	t.Chdir(parent)
	mode := "--yes"
	if probe {
		mode = "--probe"
	}
	code, out, errOut := runWithStdin(t, ctx, state, "", []string{"init", mode, "--all", "--foreman", "claude/sonnet"})
	if code != 0 {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	if strings.Contains(out+errOut, "corrected") {
		t.Errorf("init in a parent folder speaks of a correction:\n%s\n%s", out, errOut)
	}
	return out
}

// TestInitParentNamesTheCheckOnce: the form corrects nothing and says once
// where a known project's branch is checked.
func TestInitParentNamesTheCheckOnce(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	onlyMaster := func() string { return testsupport.NewBareRepo(t, "master", "master") }
	for _, c := range []struct {
		name                string
		known, removed, new int
		want                int
	}{
		{"one known and one new", 1, 0, 1, 1},
		{"two known", 2, 0, 0, 1},
		{"only new", 0, 0, 2, 0},
		{"one removed", 0, 1, 0, 1},
		{"known, removed and new", 1, 2, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var recorded, remotes []string
			for i := range c.known + c.removed {
				r := onlyMaster()
				recordProject(t, state, r, "main")
				if i >= c.known {
					archiveProject(t, state, r)
				}
				recorded = append(recorded, r)
			}
			remotes = append(remotes, recorded...)
			for range c.new {
				remotes = append(remotes, onlyMaster())
			}
			for _, probe := range []bool{true, false} {
				out := parentInit(t, ctx, state, probe, remotes...)
				if got := strings.Count(out, knownBranchLine); got != c.want {
					t.Errorf("probe %t: the line is printed %d times, want %d:\n%s", probe, got, c.want, out)
				}
				if got := strings.Count(out, "default branch: the one the project already records\n"); got != c.removed {
					t.Errorf("probe %t: %d removed children shown, want %d:\n%s", probe, got, c.removed, out)
				}
			}
			for _, r := range recorded {
				if got := recordedFor(t, state, r); got != "main" {
					t.Errorf("recorded %q, want main left alone", got)
				}
			}
		})
	}
	if n := corrections(t, state); n != 0 {
		t.Errorf("%d corrections, want none", n)
	}
}

// TestInitParentNamesTheCheckWithNoEngineAtThePlan: the plan can't see that
// a child is a removed project; the line follows its registration.
func TestInitParentNamesTheCheckWithNoEngineAtThePlan(t *testing.T) {
	useBuiltBrigada(t)
	for _, c := range []struct {
		name         string
		known        int
		removed, new int
		want         int
	}{{"one removed", 0, 1, 1, 1}, {"two removed", 0, 2, 0, 1}, {"two known", 2, 0, 0, 1}, {"known and removed", 1, 1, 0, 1}, {"only new", 0, 0, 1, 0}} {
		t.Run(c.name, func(t *testing.T) {
			ctx, state := context.Background(), testsupport.ShortStateDir(t)
			fakeInitPATH(t) // its own home and config for the engine
			initApplyCleanup(t, state)
			if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{Socket: lifecycle.PathsOf(state).Socket, StateDir: state, Binary: initBinary}); err != nil {
				t.Fatal(err)
			}
			var recorded, remotes []string
			for i := range c.known + c.removed {
				r := testsupport.NewBareRepo(t, "master", "master")
				recordProject(t, state, r, "main")
				if i >= c.known {
					archiveProject(t, state, r)
				}
				recorded = append(recorded, r)
			}
			remotes = append(remotes, recorded...)
			for range c.new {
				remotes = append(remotes, testsupport.NewBareRepo(t, "master", "master"))
			}
			stopDetachedEngine(t, state)
			out := parentInit(t, ctx, state, false, remotes...)
			if got := strings.Count(out, "master (the remote's HEAD names it; no engine is running; a new project records it)\n"); got != len(remotes) {
				t.Errorf("%d lines of the plan name master, want %d:\n%s", got, len(remotes), out)
			}
			if got := strings.Count(out, knownBranchLine); got != c.want {
				t.Errorf("the line is printed %d times, want %d:\n%s", got, c.want, out)
			}
			if got := strings.Count(out, "Already known: "); got != c.known {
				t.Errorf("%d children are already known, want %d:\n%s", got, c.known, out)
			}
			for i, r := range remotes {
				want := "main"
				if i >= len(recorded) {
					want = "master"
				}
				if got := recordedFor(t, state, r); got != want {
					t.Errorf("child %d records %q, want %q", i, got, want)
				}
			}
		})
	}
}
