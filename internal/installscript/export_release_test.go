package installscript

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The private repository of the fixtures. It and every private address are
// put together at run time: a literal would trip guard on this file, which is
// itself exported.
var (
	exportPrivateHost = exportIP(10, 20, 30, 40)
	exportPrivateName = strings.Join([]string{"acme", "vault"}, "-")
)

func exportIP(a, b, c, d int) string { return fmt.Sprintf("%d.%d.%d.%d", a, b, c, d) }

const (
	gitleaksClean = `while [ $# -gt 0 ]; do [ "$1" = --report-path ] && report=$2; shift; done
: >"$report"`
	exportChecks = `# Fixture

## Checks

    echo one >>"$EXPORT_CHECK_LOG"
    test -f README.md

A later block is not a check:

    false
`
)

type exportFixture struct {
	t                           *testing.T
	source, public, bin, checks string
	env                         []string
	keeps, omits                []string
}

// newExportFixture builds a source repository holding the export script and
// its list, a public repository with a previous release, and a PATH holding
// only the tools the script needs, with gitleaks and gofmt stubbed.
func newExportFixture(t *testing.T) *exportFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the export script needs a POSIX shell")
	}
	dir := t.TempDir()
	f := &exportFixture{
		t:      t,
		source: filepath.Join(dir, "source"),
		public: filepath.Join(dir, "public"),
		bin:    filepath.Join(dir, "bin"),
		checks: filepath.Join(dir, "checks.log"),
	}
	config := filepath.Join(dir, "gitconfig")
	f.write(config, "[user]\n\tname = test\n\temail = test@example.com\n"+
		"[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")
	if err := os.MkdirAll(f.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bash", "git", "awk", "sed", "grep", "mktemp", "find", "tr", "wc", "sort", "cat", "dirname", "mkdir", "rm", "go"} {
		path := systemTool(name)
		if path == "" {
			t.Skipf("%s is unavailable", name)
		}
		f.tool(name, `exec '`+path+`' "$@"`)
	}
	f.tool("gitleaks", gitleaksClean)
	f.tool("gofmt", "exit 0")
	f.env = append(os.Environ(),
		"PATH="+f.bin, "EXPORT_CHECK_LOG="+f.checks,
		"GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1",
		"GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")

	for _, name := range []string{"export-release.sh", "export-release.list"} {
		f.write(filepath.Join(f.source, "scripts", name), f.read("../../scripts/"+name))
	}
	for _, line := range strings.Split(f.read("../../scripts/export-release.list"), "\n") {
		if path, ok := strings.CutPrefix(line, "keep "); ok {
			f.keeps = append(f.keeps, path)
		}
		if path, ok := strings.CutPrefix(line, "omit "); ok {
			f.omits = append(f.omits, path)
		}
	}

	// The source: a module with the real guard and the real gitleaks rules.
	var goLine string
	for _, line := range strings.Split(f.read("../../go.mod"), "\n") {
		if strings.HasPrefix(line, "go ") {
			goLine = line
		}
	}
	f.src("go.mod", "module example.com/fixture\n\n"+goLine+"\n")
	for _, name := range []string{"guard.go", "main.go"} {
		f.src("internal/tools/guard/"+name, f.read("../tools/guard/"+name))
	}
	for _, path := range append(append([]string{}, f.keeps...), f.omits...) {
		f.src(listedFile(path), "source "+path+"\n")
	}
	f.src(".github/gitleaks.toml", f.read("../../.github/gitleaks.toml"))
	f.src(".brigada/project.yaml", `repo: "`+exportPrivateHost+`:2222/team/`+exportPrivateName+`"`+"\n")
	f.src("AGENTS.md", exportChecks)
	f.src("README.md", "new release\n")
	f.src("docs/new.md", "added\n")

	// The public side: a previous release. It lacks the last kept path.
	f.pub("README.md", "old release\n")
	f.pub("gone.txt", "dropped since\n")
	f.pub("old/dir/file.txt", "dropped since\n")
	for _, path := range f.keeps[:len(f.keeps)-1] {
		f.pub(path, "# public "+path+"\n")
	}
	f.pub(".brigada/project.yaml", `repo: "github.com/team/tool"`+"\n")
	for _, path := range f.omits {
		f.pub(listedFile(path), "published by mistake\n")
	}

	for _, repo := range []string{f.source, f.public} {
		f.git(repo, "init", "-q")
		f.commit(repo)
	}
	return f
}

// systemTool finds a tool, in the system directories first: a wrapper earlier
// on the host's PATH may run the tool by name and so find itself again in the
// fixture's PATH. The go command is the one that runs the test, that of
// runtime.GOROOT or of PATH: a system one may be older than go.mod asks.
func systemTool(name string) string {
	dirs := []string{"/usr/bin", "/bin"}
	if name == "go" {
		dirs = []string{filepath.Join(runtime.GOROOT(), "bin")}
	}
	for _, dir := range dirs {
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path
		}
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

// listedFile is a file standing for one path of the export list.
func listedFile(path string) string {
	if strings.HasSuffix(path, "/") {
		return path + "area.md"
	}
	return path
}

func (f *exportFixture) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *exportFixture) write(path, data string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *exportFixture) src(path, data string) { f.write(filepath.Join(f.source, path), data) }
func (f *exportFixture) pub(path, data string) { f.write(filepath.Join(f.public, path), data) }

func (f *exportFixture) tool(name, body string) {
	f.t.Helper()
	if err := testsupport.WriteExecutable(filepath.Join(f.bin, name), []byte("#!/bin/sh\n"+body+"\n")); err != nil {
		f.t.Fatal(err)
	}
}

func (f *exportFixture) removeTool(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.bin, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *exportFixture) git(repo string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = f.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *exportFixture) commit(repo string) {
	f.t.Helper()
	f.git(repo, "add", "-A", "-f")
	f.git(repo, "commit", "-q", "-m", "fixture")
}

// export runs the fixture's script on the source's HEAD.
func (f *exportFixture) export(args ...string) (int, string) {
	f.t.Helper()
	argv := append([]string{filepath.Join(f.source, "scripts", "export-release.sh"), "HEAD", f.public}, args...)
	cmd := exec.Command(filepath.Join(f.bin, "bash"), argv...)
	cmd.Env = f.env
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		f.t.Fatal(err)
	}
	return exit.ExitCode(), string(out)
}

// fails runs the export and requires exit 1, every one of want in the output
// and no check run.
func (f *exportFixture) fails(want ...string) string {
	f.t.Helper()
	code, out := f.export()
	if code != 1 {
		f.t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	for _, s := range want {
		if !strings.Contains(out, s) {
			f.t.Fatalf("output lacks %q:\n%s", s, out)
		}
	}
	if _, err := os.Stat(f.checks); !os.IsNotExist(err) {
		f.t.Fatalf("the checks ran (%v):\n%s", err, out)
	}
	return out
}

func (f *exportFixture) absent(path string) {
	f.t.Helper()
	if _, err := os.Lstat(filepath.Join(f.public, path)); !os.IsNotExist(err) {
		f.t.Errorf("%s is in the public checkout (%v)", path, err)
	}
}

func (f *exportFixture) holds(path, want string) {
	f.t.Helper()
	if got := f.read(filepath.Join(f.public, path)); got != want {
		f.t.Errorf("%s holds %q, want %q", path, got, want)
	}
}

func TestExportRelease(t *testing.T) {
	t.Parallel()
	f := newExportFixture(t)
	head := f.git(f.public, "rev-parse", "HEAD")
	code, out := f.export()
	if code != 0 || !strings.Contains(out, "the scans and the checks passed") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := f.git(f.public, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if got := f.git(f.public, "rev-list", "--all", "--count"); got != "1" {
		t.Errorf("%s commits, want 1", got)
	}
	if got := f.git(f.public, "diff", "--name-only"); got != "" {
		t.Errorf("unstaged changes: %s", got)
	}
	if f.git(f.public, "diff", "--cached", "--name-only") == "" {
		t.Error("nothing is staged")
	}
	if got := f.read(f.checks); got != "one\n" {
		t.Errorf("checks log %q", got)
	}
	f.holds("README.md", "new release\n")
	f.holds("docs/new.md", "added\n")
	f.absent("gone.txt")
	f.absent("old")
	last := len(f.keeps) - 1
	for _, path := range f.keeps[:last] {
		if path == ".brigada/project.yaml" {
			f.holds(path, `repo: "github.com/team/tool"`+"\n")
		} else {
			f.holds(path, "# public "+path+"\n")
		}
	}
	f.absent(f.keeps[last])
	for _, path := range f.omits {
		f.absent(listedFile(path))
		// No object of a left-out file reaches the public repository.
		blob := f.git(f.source, "rev-parse", "HEAD:"+listedFile(path))
		cmd := exec.Command("git", "-C", f.public, "cat-file", "-e", blob)
		cmd.Env = f.env
		if cmd.Run() == nil {
			t.Errorf("the object of %s is in the public repository", path)
		}
	}
}

func TestExportReleaseScanOnly(t *testing.T) {
	t.Parallel()
	f := newExportFixture(t)
	code, out := f.export("--scan-only")
	if code != 0 || !strings.Contains(out, "checks were NOT run") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(f.checks); !os.IsNotExist(err) {
		t.Fatalf("the checks ran (%v)", err)
	}
}

func TestExportReleaseRefusesDirtyCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		dirty func(*exportFixture)
	}{
		{"modified", func(f *exportFixture) { f.pub("README.md", "mine\n") }},
		{"staged", func(f *exportFixture) { f.pub("gone.txt", "mine\n"); f.git(f.public, "add", "gone.txt") }},
		{"untracked", func(f *exportFixture) { f.pub("notes.txt", "mine\n") }},
		{"untracked hidden by config", func(f *exportFixture) {
			f.git(f.public, "config", "status.showUntrackedFiles", "no")
			f.pub("notes.txt", "mine\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newExportFixture(t)
			tc.dirty(f)
			before := f.git(f.public, "status", "--porcelain", "--untracked-files=all")
			f.fails("is not clean")
			if got := f.git(f.public, "status", "--porcelain", "--untracked-files=all"); got != before {
				t.Errorf("status changed from %q to %q", before, got)
			}
		})
	}
}

// An ignored file does not make the checkout dirty, and the export must not
// overwrite or remove it.
func TestExportReleaseKeepsIgnoredFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, ignore, mine string }{
		{"same path", "new.md", "docs/new.md"},
		{"file above", "/docs", "docs"},
		{"directory in the way", "extra", "docs/new.md/extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newExportFixture(t)
			f.write(filepath.Join(f.public, ".git", "info", "exclude"), tc.ignore+"\n")
			f.pub(tc.mine, "mine\n")
			f.fails("has an ignored file where the export puts one: docs/new.md")
			f.holds(tc.mine, "mine\n")
			f.holds("README.md", "old release\n")
		})
	}
}

// A tracked file that the release turns into a directory is not in the way.
func TestExportReleaseFileBecomesDirectory(t *testing.T) {
	t.Parallel()
	f := newExportFixture(t)
	f.pub("docs", "a file\n")
	f.commit(f.public)
	if code, out := f.export("--scan-only"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	f.holds("docs/new.md", "added\n")
}

func TestExportReleasePlanted(t *testing.T) {
	t.Parallel()
	address := exportIP(192, 168, 7, 9)
	for _, tc := range []struct {
		name, path, data string
		want             []string
	}{
		{"private address", "docs/leak.md", "host " + address + "\n",
			[]string{"guard: findings:", "docs/leak.md:1: private-ip"}},
		{"repository name", "docs/leak.md", "one\nsee " + strings.ToUpper(exportPrivateName) + "#1\n",
			[]string{"docs/leak.md:2: private repository name"}},
		{"repository name in a file name", "docs/" + exportPrivateName + ".md", "text\n",
			[]string{"private repository name in the file name"}},
		{"repository address", "docs/leak.md", "git@" + exportPrivateHost + "\n",
			[]string{"docs/leak.md:1: private repository address"}},
		{"address as a pattern", "docs/leak.md", strings.ReplaceAll(exportPrivateHost, ".", `\.`) + "\n",
			[]string{"docs/leak.md:1: private repository address"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newExportFixture(t)
			f.src(tc.path, tc.data)
			// The source's own exceptions do not reach the scans.
			f.src(".guard-allow", tc.path+":.\n")
			f.commit(f.source)
			f.fails(append(tc.want, "did not pass the scans")...)
		})
	}
}

func TestExportReleaseScannerFailure(t *testing.T) {
	t.Parallel()
	reportArg := `while [ $# -gt 0 ]; do [ "$1" = --report-path ] && report=$2; shift; done
`
	for _, tc := range []struct {
		name  string
		setup func(*exportFixture)
		want  string
	}{
		{"gitleaks missing", func(f *exportFixture) { f.removeTool("gitleaks") }, "gitleaks: not installed"},
		{"gitleaks error", func(f *exportFixture) { f.tool("gitleaks", "exit 1") }, "gitleaks: the scan did not complete (exit 1)"},
		{"gitleaks logs an error", func(f *exportFixture) {
			f.tool("gitleaks", gitleaksClean+"\necho '1:00PM ERR skipped a file' >&2")
		}, "gitleaks: the scan did not complete (exit 0)"},
		{"gitleaks writes no report", func(f *exportFixture) { f.tool("gitleaks", "exit 0") }, "gitleaks: the scan did not complete"},
		{"gitleaks leak without report", func(f *exportFixture) {
			f.tool("gitleaks", reportArg+`: >"$report"; exit 42`)
		}, "gitleaks: the scan did not complete (exit 42)"},
		{"gitleaks rules missing", func(f *exportFixture) {
			f.src(".github/gitleaks.toml", "title = \"empty\"\n")
			f.commit(f.source)
		}, "gitleaks: cannot take the rules"},
		{"go missing", func(f *exportFixture) { f.removeTool("go") }, "guard: go is not installed"},
		{"guard does not build", func(f *exportFixture) {
			f.src("internal/tools/guard/main.go", "package main\n\nbroken\n")
			f.commit(f.source)
		}, "guard: cannot build it"},
		{"guard error", func(f *exportFixture) {
			f.src("internal/tools/guard/main.go", "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(2) }\n")
			if err := os.Remove(filepath.Join(f.source, "internal/tools/guard/guard.go")); err != nil {
				f.t.Fatal(err)
			}
			f.commit(f.source)
		}, "guard: the scan did not complete (exit 2)"},
		{"search error", func(f *exportFixture) {
			f.tool("grep", `[ "$1" = -rnaoiF ] && exit 2`+"\nexec '"+systemTool("grep")+`' "$@"`)
		}, "failed (grep exit 2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newExportFixture(t)
			tc.setup(f)
			f.fails(tc.want, "did not pass the scans")
		})
	}
}

func TestExportReleaseCheckFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, check, want string }{
		{"failing", "false", "FAILED: check: false"},
		{"writing", "echo x >stray.txt", "the checks changed the public checkout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newExportFixture(t)
			f.src("AGENTS.md", "## Checks\n\n    "+tc.check+"\n")
			f.commit(f.source)
			if code, out := f.export(); code != 1 || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, want 1 with %q:\n%s", code, tc.want, out)
			}
		})
	}
}

// The submodule is found however long the file list after it is.
func TestExportReleaseRefusesSubmodule(t *testing.T) {
	t.Parallel()
	f := newExportFixture(t)
	blob := f.git(f.source, "rev-parse", "HEAD:README.md")
	var index strings.Builder
	// "!" sorts before every other path of the fixture.
	fmt.Fprintf(&index, "160000 %s\t!sub\n", f.git(f.source, "rev-parse", "HEAD"))
	for i := range 3000 {
		fmt.Fprintf(&index, "100644 %s\tmany/%s-%04d\n", blob, strings.Repeat("n", 60), i)
	}
	cmd := exec.Command("git", "-C", f.source, "update-index", "--index-info")
	cmd.Env = f.env
	cmd.Stdin = strings.NewReader(index.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v\n%s", err, out)
	}
	f.git(f.source, "commit", "-q", "-m", "submodule")
	f.fails("the source commit holds a submodule")
	f.holds("README.md", "old release\n")
}

// With the real gitleaks, where it is installed: a clean export passes and a
// private address is reported by its rule.
func TestExportReleaseGitleaks(t *testing.T) {
	t.Parallel()
	gitleaks, err := exec.LookPath("gitleaks")
	if err != nil {
		t.Skip("gitleaks is unavailable")
	}
	f := newExportFixture(t)
	f.tool("gitleaks", `exec '`+gitleaks+`' "$@"`)
	if code, out := f.export("--scan-only"); code != 0 || !strings.Contains(out, "gitleaks: clean") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	f.git(f.public, "reset", "-q", "--hard")
	f.git(f.public, "clean", "-qfd")
	f.src("docs/leak.md", "host "+exportIP(192, 168, 7, 9)+"\n")
	f.commit(f.source)
	f.fails("gitleaks: findings:", "docs/leak.md:1: private-ipv4")
}
