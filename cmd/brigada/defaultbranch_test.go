package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// guessWords is the part of the shared words every guessed branch has.
const guessWords = "recorded main as the default branch; this is a guess"

// branchClone makes a repository whose origin is remote and enters it.
func branchClone(t *testing.T, remote string) string {
	t.Helper()
	dir := parentRepo(t, t.TempDir(), "clone", remote)
	gitIn(t, dir, "config", "user.name", "init test")
	gitIn(t, dir, "config", "user.email", "init-test@example.invalid")
	t.Chdir(dir)
	return dir
}

func branchClient(t *testing.T, state string) *api.Client {
	t.Helper()
	paths := lifecycle.PathsOf(state)
	_, secret, err := lifecycle.TokenForRole(paths.Tokens, "client")
	if err != nil {
		t.Fatal(err)
	}
	client := api.NewClient(paths.Socket, secret)
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// recordedFor is the default branch the engine lists for remote.
func recordedFor(t *testing.T, state, remote string) string {
	t.Helper()
	projects, err := branchClient(t, state).Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if sameCanonicalRepo(p.RepoURL, remote) {
			return p.DefaultBranch
		}
	}
	t.Fatalf("no project for %s", remote)
	return ""
}

// knownProject creates remote's project with nothing set, so the test's own
// commands on it ask no remote and warn of no guess.
func knownProject(t *testing.T, state, remote string) {
	t.Helper()
	if _, err := branchClient(t, state).SetProjectSettings(context.Background(), remote, map[string]string{"default_check": ""}); err != nil {
		t.Fatal(err)
	}
}

// branchRemotes are the remotes a new project is created on, with the
// branch it records and, for a guess, the reason in the words.
var branchRemotes = []struct {
	name         string
	make         func(t *testing.T) string
	want, reason string
}{
	{"only master", func(t *testing.T) string { return testsupport.NewBareRepo(t, "master", "master") }, "master", ""},
	{"HEAD on develop beside main", func(t *testing.T) string { return testsupport.NewBareRepo(t, "develop", "main", "develop") }, "develop", ""},
	{"HEAD on main", func(t *testing.T) string { return testsupport.NewBareRepo(t, "main", "main", "master") }, "main", ""},
	{"unreachable", func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone.git") }, "main", "the remote could not be asked"},
	{"no commits", func(t *testing.T) string { return testsupport.NewBareRepo(t, "master") }, "main", "its HEAD names no branch"},
}

// assertGuess checks the shared words: once with their reason for a guess,
// never otherwise.
func assertGuess(t *testing.T, output, reason string) {
	t.Helper()
	output = strings.Join(strings.Fields(output), " ") // init wraps its lines
	want := 0
	if reason != "" {
		want = 1
	}
	if got := strings.Count(output, guessWords); got != want {
		t.Errorf("the words for a guess are printed %d times, want %d:\n%s", got, want, output)
	}
	if !strings.Contains(output, reason) {
		t.Errorf("the output lacks the reason %q:\n%s", reason, output)
	}
}

// TestNewProjectRecordsTheRemotesDefaultBranch: every command that can
// create a project records the branch the remote's HEAD names, or main
// with the shared words, once, when it cannot be found out. A whole init
// is TestInitRecordsTheRemotesDefaultBranch.
func TestNewProjectRecordsTheRemotesDefaultBranch(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	command := func(args ...string) func(*testing.T, string) (int, string) {
		return func(t *testing.T, remote string) (int, string) {
			branchClone(t, remote)
			code, out, errOut := runWithStdin(t, ctx, state, "", args)
			return code, out + errOut
		}
	}
	for _, c := range []struct {
		name string
		run  func(t *testing.T, remote string) (int, string)
	}{
		{"project set", command("project", "set", "default_check=make test")},
		{"project set of a role and a setting", command("project", "set", "instructions.reviewer=be strict", "default_check=make test")},
		{"project foreman", command("project", "foreman", "--harness", "claude", "--model", "sonnet")},
		{"project import", func(t *testing.T, remote string) (int, string) {
			dir := branchClone(t, remote)
			canon, err := engine.Canonicalize(remote)
			if err != nil {
				t.Fatal(err)
			}
			wireWrite(t, dir, ".brigada/project.yaml", "schema: 1\nrepo: "+canon+"\ndefault_check: make test\n")
			code, out, errOut := runWithStdin(t, ctx, state, "", []string{"project", "import"})
			return code, out + errOut
		}},
		{"budget --wakes", func(t *testing.T, remote string) (int, string) {
			branchClone(t, remote)
			code, out, errOut := runWithStdin(t, ctx, state, "", []string{"budget", "--repo", remote, "--wakes", "5"})
			return code, out + errOut
		}},
		{"agents update --foremen", func(t *testing.T, remote string) (int, string) {
			var out bytes.Buffer
			failed := switchForemen(ctx, branchClient(t, state), agentsUpdateCandidate{
				newPair: "claude/sonnet", foremen: []agentsForeman{{repo: remote}},
			}, &out, &out)
			return failed, out.String()
		}},
		{"init in a parent folder", func(t *testing.T, remote string) (int, string) {
			parent := t.TempDir()
			parentRepo(t, parent, "child", remote)
			fakeInitPATH(t)
			t.Chdir(parent)
			code, out, errOut := runWithStdin(t, ctx, state, "", []string{"init", "--yes", "--all", "--foreman", "claude/sonnet"})
			return code, out + errOut
		}},
	} {
		for _, r := range branchRemotes {
			t.Run(c.name+"/"+r.name, func(t *testing.T) {
				remote := r.make(t)
				code, output := c.run(t, remote)
				if code != 0 {
					t.Fatalf("code = %d\n%s", code, output)
				}
				if got := recordedFor(t, state, remote); got != r.want {
					t.Errorf("recorded %q, want %q", got, r.want)
				}
				assertGuess(t, output, r.reason)
			})
		}
	}
}

// TestExistingProjectAsksNoRemote: with the remote gone, a command on a
// project the engine knows works without a warning and leaves the branch;
// an archived project is known too.
func TestExistingProjectAsksNoRemote(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	remote := testsupport.NewBareRepo(t, "master", "master")
	dir := branchClone(t, remote)
	do := func(stdin string, args ...string) string {
		t.Helper()
		code, out, errOut := runWithStdin(t, ctx, state, stdin, args)
		if code != 0 {
			t.Fatalf("%v = %d\n%s\n%s", args, code, out, errOut)
		}
		return errOut
	}
	do("", "project", "set", "default_check=make test")
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	if errOut := do("", "project", "set", "default_check=make check"); errOut != "" {
		t.Errorf("project set on an existing project warns: %q", errOut)
	}
	canon, err := engine.Canonicalize(remote)
	if err != nil {
		t.Fatal(err)
	}
	// The import asks before it replaces the hand-set value: both calls.
	wireWrite(t, dir, ".brigada/project.yaml", "schema: 1\nrepo: "+canon+"\ndefault_check: make all\n")
	if errOut := do("y\n", "project", "import"); errOut != "" {
		t.Errorf("project import on an existing project warns: %q", errOut)
	}
	if errOut := do("", "budget", "--repo", remote, "--wakes", "5"); errOut != "" {
		t.Errorf("budget --wakes on an existing project warns: %q", errOut)
	}
	if got := recordedFor(t, state, remote); got != "master" {
		t.Errorf("the branch became %q, want master", got)
	}
	if _, err := branchClient(t, state).ArchiveProject(ctx, remote, true); err != nil {
		t.Fatal(err)
	}
	assertGuess(t, do("", "project", "foreman", "--harness", "claude", "--model", "sonnet"), "")
	if got := recordedFor(t, state, remote); got != "master" {
		t.Errorf("the branch of the project registered again is %q, want master", got)
	}
}

// TestBranchLookupUsesTheClonesGitConfig: inside a clone of the named
// repository git runs there, so its insteadOf applies; the configuration
// of another repository does not.
func TestBranchLookupUsesTheClonesGitConfig(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	bare := testsupport.NewBareRepo(t, "master", "master")
	for _, tc := range []struct{ name, origin, repo, want, reason string }{
		{"the clone", "https://example.invalid/org/app.git", "https://example.invalid/org/app.git", "master", ""},
		{"another repository", "https://example.invalid/org/other.git", "https://example.invalid/org/third.git", "main", "the remote could not be asked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := branchClone(t, tc.origin)
			for _, u := range []string{tc.origin, tc.repo} {
				gitIn(t, dir, "config", "--add", "url."+bare+".insteadOf", u)
			}
			code, out, errOut := runWithStdin(t, ctx, state, "", []string{"project", "set", "--repo", tc.repo, "default_check=make test"})
			if code != 0 {
				t.Fatalf("set = %d\n%s\n%s", code, out, errOut)
			}
			if got := recordedFor(t, state, tc.repo); got != tc.want {
				t.Errorf("recorded %q, want %q (stderr %q)", got, tc.want, errOut)
			}
			assertGuess(t, out+errOut, tc.reason)
		})
	}
}

var branchProbe = []string{"init", "--probe", "--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5", "--signed-in", "claude,codex"}

// TestInitPlanShowsTheDefaultBranchWithNoEngine: the plan names what the
// remote does, says a new project records it, and a probe writes nothing
// and starts nothing.
func TestInitPlanShowsTheDefaultBranchWithNoEngine(t *testing.T) {
	const tail = "; no engine is running; a new project records it)"
	for _, r := range branchRemotes {
		t.Run(r.name, func(t *testing.T) {
			line := "main (a guess, the remote's HEAD names no branch" + tail
			switch {
			case r.reason == "":
				line = r.want + " (the remote's HEAD names it" + tail
			case r.name == "unreachable":
				line = "main (a guess, the remote could not be asked" + tail
			}
			remote := r.make(t)
			dir := branchClone(t, remote)
			fakeInitPATH(t, "claude", "codex")
			state := filepath.Join(testsupport.ShortStateDir(t), "absent")
			probe := func(root string, args []string) {
				t.Helper()
				before := snapshotTree(t, root)
				code, out, errOut := runWithStdin(t, context.Background(), state, "", args)
				if code != 0 || errOut != "" {
					t.Fatalf("probe = %d\n%s\n%s", code, out, errOut)
				}
				if flat := strings.Join(strings.Fields(out), " "); !strings.Contains(strings.ToLower(flat), "default branch: "+strings.ToLower(line)) {
					t.Errorf("the plan lacks %q:\n%s", line, out)
				}
				if after := snapshotTree(t, root); !reflect.DeepEqual(before, after) {
					t.Errorf("the probe changed the folder")
				}
				if _, err := os.Stat(state); !os.IsNotExist(err) {
					t.Errorf("the probe created the state directory: %v", err)
				}
			}
			probe(dir, branchProbe)
			parent := filepath.Dir(dir)
			t.Chdir(parent)
			probe(parent, []string{"init", "--probe", "--all", "--foreman", "claude/sonnet"})
		})
	}
}

// TestInitPlanShowsTheRecordedDefaultBranch: a running engine that knows
// the project gives its recorded branch, whatever the remote names now; one
// that does not know it leaves the answer to the remote.
func TestInitPlanShowsTheRecordedDefaultBranch(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	client := branchClient(t, state)
	remote := testsupport.NewBareRepo(t, "master", "master")
	dir := branchClone(t, remote)
	fakeInitPATH(t, "claude", "codex")
	plan := func(want string, args []string) {
		t.Helper()
		code, out, errOut := runWithStdin(t, ctx, state, "", args)
		if code != 0 || errOut != "" {
			t.Fatalf("probe = %d\n%s\n%s", code, out, errOut)
		}
		if flat := strings.Join(strings.Fields(out), " "); !strings.Contains(flat, want) {
			t.Errorf("the plan lacks %q:\n%s", want, out)
		}
	}
	parentProbe := []string{"init", "--probe", "--all", "--foreman", "claude/sonnet"}
	const isNew = "master (the remote's HEAD names it; the new project records it)"
	plan("Default branch: "+isNew, branchProbe)
	t.Chdir(filepath.Dir(dir))
	plan("default branch: "+isNew, parentProbe)
	if projects, err := client.Projects(ctx); err != nil || len(projects) != 0 {
		t.Fatalf("a probe registered %v (%v)", projects, err)
	}
	if _, err := client.WithDefaultBranch("develop").SetProjectForeman(ctx, remote, "claude", "sonnet", ""); err != nil {
		t.Fatal(err)
	}
	plan("known; default branch develop", parentProbe)
	t.Chdir(dir)
	plan("Default branch: develop (recorded for this project)", branchProbe)
}

// TestInitRecordsTheRemotesDefaultBranch is the whole init: its import is
// the call that creates the project.
func TestInitRecordsTheRemotesDefaultBranch(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	oldBinary := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = oldBinary })
	for _, r := range branchRemotes {
		t.Run(r.name, func(t *testing.T) {
			remote := r.make(t)
			dir := branchClone(t, remote)
			// The push probe is not what this test is about: an
			// unreachable remote still has a place to push to.
			gitIn(t, dir, "remote", "set-url", "--push", "origin", testsupport.NewBareRepo(t, "main"))
			fakeInitPATH(t, "claude", "codex")
			state := testsupport.ShortStateDir(t)
			initApplyCleanup(t, state)
			code, out, errOut := initFixedParallel(t, state, "", "--yes",
				"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
				"--signed-in", "claude,codex", "--check", "true")
			if code != 0 {
				t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
			}
			if got := recordedFor(t, state, remote); got != r.want {
				t.Errorf("recorded %q, want %q", got, r.want)
			}
			assertGuess(t, out+errOut, r.reason)
		})
	}
}
