package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const importOrigin = "https://example.invalid/imported.git"

// importRepo makes a git repo with the origin importOrigin, chdirs into
// it and returns a writer for its .brigada/project.yaml.
func importRepo(t *testing.T) (writeFile func(body string)) {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", importOrigin}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git %v: %v: %s", args, err, out)
		}
	}
	// A git identity, so an applied init's push probe can build its scratch
	// commit.
	for _, args := range [][]string{{"config", "user.name", "init test"}, {"config", "user.email", "init-test@example.invalid"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git %v: %v: %s", args, err, out)
		}
	}
	t.Chdir(dir)
	return func(body string) {
		t.Helper()
		path := filepath.Join(dir, ".brigada", "project.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// initPushURL points the current repo's origin at a local bare repo for
// pushes, so an applied init's push probe succeeds without reaching the
// network; the fetch URL stays put, so canonical identities and registration
// assertions keep working. It returns the bare repo's path.
func initPushURL(t *testing.T) string {
	t.Helper()
	remote := t.TempDir()
	wireGit(t, remote, "init", "--bare", "-q")
	wireGit(t, ".", "remote", "set-url", "--push", "origin", remote)
	return remote
}

func projectFile(body string) string {
	return "schema: 1\nrepo: example.invalid/imported\n" + body
}

func TestProjectImportCommand(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	do := func(stdin string, args ...string) (int, string, string) {
		return runWithStdin(t, ctx, state, stdin, args)
	}
	statusOut := func() string {
		t.Helper()
		code, stdout, stderr := do("", "status")
		if code != 0 {
			t.Fatalf("status = %d, stderr %q", code, stderr)
		}
		return stdout
	}

	// An unknown project: status says nothing about the file.
	write(projectFile("default_check: make test\napproval_max_tasks: 2\n"))
	if out := statusOut(); strings.Contains(out, "project.yaml") {
		t.Fatalf("status flags a file for a project the engine does not know:\n%s", out)
	}

	// Import applies and show prints the provenance per key.
	code, stdout, stderr := do("", "project", "import")
	if code != 0 || !strings.Contains(stdout, "imported .brigada/project.yaml") ||
		!strings.Contains(stdout, "default_check: default -> make test") {
		t.Fatalf("import = %d %q (stderr %q)", code, stdout, stderr)
	}
	code, stdout, stderr = do("", "project", "show")
	if code != 0 || !strings.Contains(stdout, "default_check=make test (imported ") ||
		!strings.Contains(stdout, "approval_max_tasks=2 (imported ") ||
		!strings.Contains(stdout, "approval_classes=implement+review+answer (default)") {
		t.Fatalf("show = %d %q (stderr %q)", code, stdout, stderr)
	}
	if out := statusOut(); strings.Contains(out, "project.yaml") {
		t.Fatalf("status flags an imported, unchanged file:\n%s", out)
	}

	// A file change makes status flag it, and changes nothing by itself.
	write(projectFile("default_check: make check\napproval_max_tasks: 2\n"))
	if out := statusOut(); !strings.Contains(out, ".brigada/project.yaml: changed since the last import") {
		t.Fatalf("status does not flag the changed file:\n%s", out)
	}
	if _, stdout, _ = do("", "project", "show"); !strings.Contains(stdout, "default_check=make test (imported ") {
		t.Fatalf("status changed a setting: %q", stdout)
	}

	// A local override wins on re-import, with the conflict printed.
	if code, _, stderr = do("", "project", "set", "default_check=go test ./..."); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	write(projectFile("default_check: make check\napproval_max_tasks: 3\n"))
	code, stdout, stderr = do("", "project", "import")
	if code != 0 || !strings.Contains(stdout, "conflict: default_check: local override go test ./... kept, file has make check") ||
		!strings.Contains(stdout, "approval_max_tasks: 2 -> 3") ||
		!strings.Contains(stdout, "default_check=go test ./... (set)") {
		t.Fatalf("re-import = %d %q (stderr %q)", code, stdout, stderr)
	}
	if out := statusOut(); strings.Contains(out, "project.yaml") {
		t.Fatalf("status flags a file that was just imported:\n%s", out)
	}

	// A file of another repository is refused, with nothing changed.
	write("schema: 1\nrepo: example.invalid/other\ndefault_check: evil\n")
	code, _, stderr = do("", "project", "import")
	if code != 1 || !strings.Contains(stderr, "not this repository's origin") {
		t.Fatalf("mismatch = %d %q", code, stderr)
	}
	// An unknown key is refused before the engine is asked, naming it.
	write(projectFile("token: abc\n"))
	if code, _, stderr = do("", "project", "import"); code != 1 || !strings.Contains(stderr, `unknown key "token"`) {
		t.Fatalf("unknown key = %d %q", code, stderr)
	}
}

func TestProjectImportFirstOverHandSetAsks(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	do := func(stdin string, args ...string) (int, string, string) {
		return runWithStdin(t, ctx, state, stdin, args)
	}
	if code, _, stderr := do("", "project", "set", "default_check=hand check"); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	write(projectFile("default_check: file check\napproval_max_tasks: 2\n"))

	// Declined: the diff is printed and nothing is stored.
	code, stdout, _ := do("n\n", "project", "import")
	if code != 1 || !strings.Contains(stdout, "default_check: hand-set hand check -> file file check") ||
		!strings.Contains(stdout, "nothing changed") {
		t.Fatalf("declined import = %d %q", code, stdout)
	}
	_, stdout, _ = do("", "project", "show")
	if !strings.Contains(stdout, "default_check=hand check (set)") || !strings.Contains(stdout, "approval_max_tasks=0 (default)") {
		t.Fatalf("a declined import changed the store: %q", stdout)
	}
	// No answer at all (EOF) is no either.
	if code, _, _ = do("", "project", "import"); code != 1 {
		t.Fatalf("an unanswered question imported anyway: exit %d", code)
	}

	// Accepted by answer.
	code, stdout, stderr := do("y\n", "project", "import")
	if code != 0 || !strings.Contains(stdout, "default_check=file check (imported ") {
		t.Fatalf("accepted import = %d %q (stderr %q)", code, stdout, stderr)
	}

	// --yes accepts without asking, on a fresh project.
	_, state2 := startSettingsEngine(t)
	state = state2
	if code, _, stderr = do("", "project", "set", "default_check=hand check"); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	code, stdout, stderr = do("", "project", "import", "--yes")
	if code != 0 || !strings.Contains(stdout, "default_check=file check (imported ") {
		t.Fatalf("--yes import = %d %q (stderr %q)", code, stdout, stderr)
	}
}

// TestProjectImportGates covers the gate and land keys (§6.3) in the
// shared file: an import applies them with provenance, a bad value is
// refused before the engine is asked, and a local override conflicts.
func TestProjectImportGates(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	do := func(stdin string, args ...string) (int, string, string) {
		return runWithStdin(t, ctx, state, stdin, args)
	}

	write(projectFile("gate_plan: ask\ngate_push: never\napproval_tiers: [heavy]\napproval_restarted: true\napproval_retro: true\nland_target: brigada/landed\nafter_land: make announce\nland_ready: .brigada/land-ready.sh\nretro_min_tasks: 6\nrequester_approval_rules: [classes, retro]\n"))
	code, stdout, stderr := do("", "project", "import")
	if code != 0 || !strings.Contains(stdout, "imported .brigada/project.yaml") ||
		!strings.Contains(stdout, "gate_plan: default -> ask") {
		t.Fatalf("import = %d %q (stderr %q)", code, stdout, stderr)
	}
	code, stdout, stderr = do("", "project", "show")
	if code != 0 {
		t.Fatalf("show = %d %q", code, stderr)
	}
	for _, want := range []string{
		"gate_plan=ask (imported ", "gate_push=never (imported ",
		"approval_tiers=heavy (imported ", "approval_restarted=true (imported ", "approval_retro=true (imported ",
		"requester_approval_rules=classes+retro (imported ",
		"land_target=brigada/landed (imported ", "after_land=make announce (imported ",
		"land_ready=.brigada/land-ready.sh (imported ",
		"retro_min_tasks=6 (imported ",
		"gate_land=auto (default)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("show lacks %q:\n%s", want, stdout)
		}
	}

	// A bad value is refused before the engine is asked.
	write(projectFile("gate_plan: maybe\n"))
	if code, _, stderr = do("", "project", "import"); code != 1 || !strings.Contains(stderr, "gate_plan takes auto or ask") {
		t.Fatalf("bad value = %d %q, want a refusal", code, stderr)
	}
	write(projectFile("retro_min_tasks: often\n"))
	if code, _, stderr = do("", "project", "import"); code != 1 || !strings.Contains(stderr, "retro_min_tasks takes a whole number") {
		t.Fatalf("bad retro_min_tasks = %d %q, want a refusal", code, stderr)
	}

	// A local override wins on re-import, with the conflict printed.
	if code, _, stderr = do("", "project", "set", "gate_push=ask"); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	write(projectFile("gate_plan: ask\ngate_push: never\n"))
	code, stdout, stderr = do("", "project", "import")
	if code != 0 || !strings.Contains(stdout, "conflict: gate_push: local override ask kept, file has never") {
		t.Fatalf("re-import = %d %q (stderr %q)", code, stdout, stderr)
	}
}

// runWithStdin runs one command against the engine of state, answering
// its questions from stdin. --state-dir goes right after the command
// words, before any key=value or flag of the call.
func runWithStdin(t *testing.T, ctx context.Context, state, stdin string, args []string) (int, string, string) {
	t.Helper()
	projectStdin = strings.NewReader(stdin)
	t.Cleanup(func() { projectStdin = os.Stdin })
	n := 1
	if args[0] == "project" || args[0] == "instructions" {
		n = 2
	}
	full := append(append(append([]string{}, args[:n]...), "--state-dir", state), args[n:]...)
	var stdout, stderr bytes.Buffer
	code := run(ctx, full, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestProjectImportDefaultSkillsDir: a project.yaml that names no
// skills_dir reads the default .brigada/skills at import when it exists
// (as `init --take-default <skill>` writes it), sends no skills when it
// does not, and a named skills_dir is still the only directory read.
func TestProjectImportDefaultSkillsDir(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	do := func(stdin string, args ...string) (int, string, string) {
		return runWithStdin(t, ctx, state, stdin, args)
	}

	// No skills_dir key and no default directory: no skills are sent.
	write(projectFile(""))
	if code, stdout, stderr := do("", "project", "import"); code != 0 || !strings.Contains(stdout, "imported .brigada/project.yaml") {
		t.Fatalf("import = %d %q (stderr %q)", code, stdout, stderr)
	}
	if _, stdout, _ := do("", "project", "show"); !strings.Contains(stdout, "skills: none imported") {
		t.Fatalf("show = %q, want no skills imported", stdout)
	}

	// The default directory, with the file still naming no skills_dir,
	// imports its skill.
	writeTree(t, ".", map[string]string{
		".brigada/skills/bugfix/SKILL.md": "---\nname: bugfix\ndescription: fix a bug\n---\nbody\n",
	})
	if code, _, stderr := do("", "project", "import"); code != 0 {
		t.Fatalf("import = %d %q", code, stderr)
	}
	_, stdout, _ := do("", "project", "show")
	if !strings.Contains(stdout, "skill bugfix: fix a bug, sha256 ") {
		t.Fatalf("show = %q, want the imported skill bugfix", stdout)
	}

	// A skill added under the default directory after the import is
	// reported by status as added; nothing stored changes until the
	// next import.
	writeTree(t, ".", map[string]string{
		".brigada/skills/extra/SKILL.md": "---\nname: extra\ndescription: a later skill\n---\nbody\n",
	})
	if code, stdout, _ := do("", "status"); code != 0 ||
		!strings.Contains(stdout, "skill extra: added since the last import; brigada project import applies it") {
		t.Fatalf("status = %d %q, want the added skill reported", code, stdout)
	}

	// A named skills_dir is the only directory read: its skill replaces
	// the default directory's, which is not read again.
	writeTree(t, ".", map[string]string{
		"skills/other/SKILL.md": "---\nname: other\ndescription: an own skill\n---\nbody\n",
	})
	write(projectFile("skills_dir: skills"))
	if code, _, stderr := do("", "project", "import"); code != 0 {
		t.Fatalf("import = %d %q", code, stderr)
	}
	_, stdout, _ = do("", "project", "show")
	if !strings.Contains(stdout, "skill other: an own skill, sha256 ") || strings.Contains(stdout, "skill bugfix: fix a bug") {
		t.Fatalf("show = %q, want only the named directory's skill", stdout)
	}
}

// TestProjectImportRequireIssue: an import carries require_issue
// (§6.1), shows it as imported, and warns when it leaves the setting on
// with no tracker to read; a file that names a tracker earns nothing.
func TestProjectImportRequireIssue(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	do := func(args ...string) (int, string, string) {
		return runWithStdin(t, ctx, state, "", args)
	}
	const warning = "warning: every new implement task will be refused until a tracker is set"
	write(projectFile("require_issue: true\n"))
	code, stdout, stderr := do("project", "import")
	if code != 0 || !strings.Contains(stdout, "require_issue: default -> true") || !strings.Contains(stderr, warning) {
		t.Fatalf("import on, no tracker = %d %q (stderr %q)", code, stdout, stderr)
	}
	if code, stdout, _ = do("project", "show"); code != 0 || !strings.Contains(stdout, "require_issue=true (imported ") {
		t.Fatalf("show = %d %q", code, stdout)
	}
	write(projectFile("require_issue: true\ntracker: gitea\ntracker_url: https://forge.example.invalid\n"))
	if code, stdout, stderr = do("project", "import"); code != 0 || strings.Contains(stderr, warning) {
		t.Fatalf("import with a tracker = %d %q (stderr %q)", code, stdout, stderr)
	}
	write(projectFile("require_issue: true\ntracker: none\n"))
	if code, stdout, stderr = do("project", "import"); code != 0 || !strings.Contains(stderr, warning) {
		t.Fatalf("import tracker none = %d %q (stderr %q)", code, stdout, stderr)
	}
	write(projectFile("require_issue: maybe\n"))
	if code, _, stderr = do("project", "import"); code != 1 || !strings.Contains(stderr, "require_issue takes true or false") {
		t.Fatalf("import maybe = %d %q", code, stderr)
	}
}
