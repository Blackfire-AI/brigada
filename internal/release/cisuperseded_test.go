package release

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	ciSupersededOld   = "1111111111111111111111111111111111111111"
	ciSupersededNew   = "2222222222222222222222222222222222222222"
	ciSupersededMain  = "3333333333333333333333333333333333333333"
	ciSupersededOther = "4444444444444444444444444444444444444444"
)

// ciSupersededGit stands in for git: it notes the call, hangs or fails
// when told to, and otherwise prints the answer the test prepared.
const ciSupersededGit = `#!/bin/sh
echo "$*" >>"$STUB_CALLS"
case "$STUB_MODE" in
hang) exec sleep 600 ;;
fail) exit 128 ;;
fail-once) [ "$(wc -l <"$STUB_CALLS")" -gt 1 ] || exit 128 ;;
esac
cat "$STUB_ANSWER"
`

// ciSupersededTimeout stands in for timeout on a host without it, such as
// macOS: it drops "-k 5 <limit>" and runs the command.
const ciSupersededTimeout = "#!/bin/sh\nshift 3\nexec \"$@\"\n"

func TestCISuperseded(t *testing.T) {
	script, err := filepath.Abs("../../scripts/ci-superseded.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is unavailable")
	}
	_, timeoutErr := exec.LookPath("timeout")

	line := func(id, ref string) string { return id + "\t" + ref + "\n" }
	roles := line(ciSupersededNew, "refs/heads/feat/roles")
	main := line(ciSupersededMain, "refs/heads/main")

	cases := []struct {
		name    string
		sha     string // GITHUB_SHA; unset when empty
		attempt string // GITHUB_RUN_ATTEMPT; unset when empty
		answer  string // what git ls-remote prints
		mode    string // how the git stub misbehaves
		want    string // the value of superseded_by
		reason  string // part of the logged decision
		calls   int    // how often git runs; not checked when it hangs
	}{
		{name: "newest head", sha: ciSupersededNew, attempt: "1", answer: roles + main, reason: "is the head of feat/roles", calls: 1},
		{name: "older commit", sha: ciSupersededOld, attempt: "1", answer: roles + main, want: ciSupersededNew, reason: "no longer the head", calls: 1},
		{name: "head of main, feat/roles moved on", sha: ciSupersededMain, attempt: "1", answer: roles + main, reason: "is the head of main", calls: 1},
		{name: "feat/roles unreadable", sha: ciSupersededOld, attempt: "1", answer: main, reason: "could not read", calls: 3},
		{name: "main unreadable", sha: ciSupersededOld, attempt: "1", answer: roles, reason: "could not read", calls: 3},
		{name: "feat/roles is no commit id", sha: ciSupersededOld, attempt: "1", answer: line("2222222", "refs/heads/feat/roles") + main, reason: "could not read", calls: 3},
		{name: "main is no commit id", sha: ciSupersededOld, attempt: "1", answer: roles + line("not-a-commit", "refs/heads/main"), reason: "could not read", calls: 3},
		{
			name: "other refs with the same tail", sha: ciSupersededOld, attempt: "1",
			answer: line(ciSupersededOld, "refs/heads/a/refs/heads/feat/roles") + roles + line(ciSupersededOther, "refs/heads/z/refs/heads/feat/roles") +
				line(ciSupersededOld, "refs/heads/a/refs/heads/main") + main + line(ciSupersededOld, "refs/heads/z/refs/heads/main"),
			want: ciSupersededNew, reason: "no longer the head", calls: 1,
		},
		{name: "only another ref with the same tail", sha: ciSupersededOld, attempt: "1", answer: line(ciSupersededNew, "refs/heads/a/refs/heads/feat/roles") + main, reason: "could not read", calls: 3},
		{name: "re-run of an older commit", sha: ciSupersededOld, attempt: "2", answer: roles + main, reason: "the run attempt is '2'"},
		{name: "git fails", sha: ciSupersededOld, attempt: "1", answer: roles + main, mode: "fail", reason: "could not read", calls: 3},
		{name: "git fails once", sha: ciSupersededOld, attempt: "1", answer: roles + main, mode: "fail-once", want: ciSupersededNew, reason: "no longer the head", calls: 2},
		{name: "git hangs", sha: ciSupersededOld, attempt: "1", answer: roles + main, mode: "hang", reason: "could not read"},
		{name: "no GITHUB_SHA", attempt: "1", answer: roles + main, reason: "no full commit id"},
		{name: "no GITHUB_RUN_ATTEMPT", sha: ciSupersededOld, answer: roles + main, reason: "the run attempt is ''"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.mode == "hang" && timeoutErr != nil {
				t.Skip("timeout is unavailable")
			}
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			write := func(name, text string, mode os.FileMode) string {
				file := filepath.Join(dir, name)
				if err := os.WriteFile(file, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
				return file
			}
			write("bin/git", ciSupersededGit, 0o755)
			if timeoutErr != nil {
				write("bin/timeout", ciSupersededTimeout, 0o755)
			}
			calls := write("calls", "", 0o644)
			output := write("output", "earlier=kept\n", 0o644)
			env := []string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"STUB_MODE=" + c.mode,
				"STUB_CALLS=" + calls,
				"STUB_ANSWER=" + write("answer", c.answer, 0o644),
				"GITHUB_OUTPUT=" + output,
				"CI_SUPERSEDED_RETRY_DELAY=0",
			}
			if c.mode == "hang" {
				// Only the hung call may meet a short limit: a loaded host
				// must not trip it in the other cases.
				env = append(env, "CI_SUPERSEDED_CALL_TIMEOUT=0.1")
			}
			if c.sha != "" {
				env = append(env, "GITHUB_SHA="+c.sha)
			}
			if c.attempt != "" {
				env = append(env, "GITHUB_RUN_ATTEMPT="+c.attempt)
			}

			cmd := exec.Command(script)
			cmd.Env = env
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if err != nil {
				t.Fatalf("the script failed: %v\n%s%s", err, stdout, stderr.String())
			}

			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if want := "earlier=kept\nsuperseded_by=" + c.want + "\n"; string(got) != want {
				t.Errorf("output file = %q, want %q", got, want)
			}
			if log := string(stdout); strings.Count(log, "\n") != 1 || !strings.Contains(log, c.reason) {
				t.Errorf("log = %q, want one line with %q", log, c.reason)
			}
			made, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			// How far a hung call got before its limit depends on the host.
			if n := strings.Count(string(made), "\n"); c.mode != "hang" && n != c.calls {
				t.Errorf("git ran %d times, want %d", n, c.calls)
			}
			for _, call := range strings.Split(strings.TrimSpace(string(made)), "\n") {
				if call != "" && !strings.HasPrefix(call, "ls-remote origin ") {
					t.Errorf("git ran as %q, want ls-remote on origin", call)
				}
			}
		})
	}
}

// TestCISupersededNoOutputFile checks that a missing GITHUB_OUTPUT, which
// leaves the output empty, is a full run and no failure.
func TestCISupersededNoOutputFile(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is unavailable")
	}
	cmd := exec.Command("../../scripts/ci-superseded.sh")
	// The attempt keeps the script from calling git.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_RUN_ATTEMPT=2", "GITHUB_SHA=" + ciSupersededOld}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the script failed: %v\n%s", err, out)
	}
	if want := "ci-superseded: full run: cannot write to the file GITHUB_OUTPUT names\n"; string(out) != want {
		t.Errorf("log = %q, want %q", out, want)
	}
}

const (
	ciSupersededEmpty = "needs.newest.outputs.superseded_by == ''"
	ciSupersededSet   = "needs.newest.outputs.superseded_by != ''"
)

var (
	ciSupersededKey    = regexp.MustCompile(`^    ([a-z-]+):\s*(.*?)\s*$`)
	ciSupersededOutput = regexp.MustCompile(`^      superseded_by: \$\{\{ steps\.([\w-]+)\.outputs\.superseded_by \}\}$`)
	ciSupersededScript = regexp.MustCompile(`^\s+(?:- )?run: scripts/ci-superseded\.sh \|\| echo `)
	ciSupersededStatus = regexp.MustCompile(`\b(success|failure)\(`)
)

// ciSupersededJob is one job of a workflow, read as text.
type ciSupersededJob struct {
	name  string
	needs []string
	cond  string   // the if as written, on one line
	lines []string // the job's lines without comment and blank lines
}

func ciSupersededJobs(workflow string) []ciSupersededJob {
	block, _ := topBlock(strings.Split(workflow, "\n"), "jobs")
	var jobs []ciSupersededJob
	key := ""
	for _, l := range block {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if m := jobKey.FindStringSubmatch(l); m != nil {
			jobs, key = append(jobs, ciSupersededJob{name: m[1]}), ""
			continue
		}
		if len(jobs) == 0 {
			continue
		}
		j := &jobs[len(jobs)-1]
		j.lines = append(j.lines, l)
		value := t
		if m := ciSupersededKey.FindStringSubmatch(l); m != nil {
			key, value = m[1], m[2]
		}
		switch key {
		case "needs":
			j.needs = append(j.needs, strings.FieldsFunc(strings.TrimPrefix(value, "- "), func(r rune) bool { return strings.ContainsRune("[], '\"", r) })...)
		case "if":
			j.cond = strings.TrimSpace(j.cond + " " + value)
		}
	}
	return jobs
}

// ciSupersededTerms splits a condition into the terms its outermost &&
// joins. It fails on a condition that is no such chain: an || outside
// parentheses would let a job run whatever the other terms say.
func ciSupersededTerms(cond string) ([]string, error) {
	if strings.HasPrefix(cond, "!") {
		return nil, fmt.Errorf("begins with !, which YAML reads as a tag")
	}
	if inner, ok := strings.CutPrefix(cond, "${{"); ok {
		if cond, ok = strings.CutSuffix(inner, "}}"); !ok {
			return nil, fmt.Errorf("is not one whole expression")
		}
	}
	if strings.Contains(cond, "${{") {
		return nil, fmt.Errorf("is not one whole expression")
	}
	var terms []string
	depth, start, quoted := 0, 0, false
	for i := 0; i < len(cond); i++ {
		switch c := cond[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(cond[i:], "||"):
			return nil, fmt.Errorf("has an || outside parentheses")
		case depth == 0 && strings.HasPrefix(cond[i:], "&&"):
			terms = append(terms, strings.TrimSpace(cond[start:i]))
			i++
			start = i + 1
		}
	}
	return append(terms, strings.TrimSpace(cond[start:])), nil
}

// ciSupersededProblems returns one message per way the workflow text
// breaks the rule for superseded runs: the job newest runs for pushes to
// feat/roles alone and hands on the script's output; every other job needs
// it, runs only when the output is empty, and also when newest was skipped
// or failed; and the job superseded runs when the output is set and fails.
func ciSupersededProblems(workflow string) []string {
	var problems []string
	report := func(job, format string, args ...any) {
		problems = append(problems, "job "+job+" "+fmt.Sprintf(format, args...))
	}
	found := map[string]bool{}
	for _, j := range ciSupersededJobs(workflow) {
		found[j.name] = true
		text := strings.Join(j.lines, "\n")
		terms, err := ciSupersededTerms(j.cond)
		if err != nil {
			report(j.name, "has an if that %v: %s", err, j.cond)
			continue
		}

		if j.name == "newest" {
			slices.Sort(terms)
			if !slices.Equal(terms, []string{eventPush, rolesRefTest}) {
				report(j.name, "does not run for exactly the pushes to feat/roles: %s", j.cond)
			}
			step, script := "", false
			for _, l := range j.lines {
				if m := ciSupersededOutput.FindStringSubmatch(l); m != nil {
					step = m[1]
				}
				script = script || ciSupersededScript.MatchString(l)
			}
			if step == "" || !strings.Contains(text, " id: "+step+"\n") {
				report(j.name, "does not hand on the output superseded_by of one of its steps")
			}
			if !script {
				report(j.name, "does not run scripts/ci-superseded.sh in a way that survives its absence")
			}
			// continue-on-error must sit on the checkout step itself: on
			// another step it does not keep a failed checkout from failing
			// the job.
			checkoutOK := false
			var stepLines []string
			flush := func() {
				s := strings.Join(stepLines, "\n")
				if strings.Contains(s, "uses: actions/checkout@") && strings.Contains(s, "continue-on-error: true") {
					checkoutOK = true
				}
			}
			for _, l := range j.lines {
				if strings.HasPrefix(l, "      - ") {
					flush()
					stepLines = []string{l}
				} else if len(stepLines) > 0 {
					stepLines = append(stepLines, l)
				}
			}
			flush()
			if !checkoutOK {
				report(j.name, "fails with its checkout")
			}
			continue
		}

		if !slices.Contains(j.needs, "newest") {
			report(j.name, "does not need newest")
		}
		want := ciSupersededEmpty
		if j.name == "superseded" {
			want = ciSupersededSet
		}
		if !slices.Contains(terms, want) {
			report(j.name, "lacks the condition %s", want)
		}
		runs := slices.Contains(terms, "!cancelled()") || slices.Contains(terms, "always()")
		for _, term := range terms {
			// Such a term brings the result of newest back in.
			if ciSupersededStatus.MatchString(term) || strings.Contains(term, "needs.newest.result") {
				runs = false
			}
		}
		if !runs {
			report(j.name, "does not run when newest was skipped or failed: %s", j.cond)
		}
		if j.name == "superseded" {
			last := strings.TrimSpace(j.lines[len(j.lines)-1])
			if strings.TrimPrefix(strings.TrimPrefix(last, "- "), "run: ") != "exit 1" || strings.Contains(text, "continue-on-error") {
				report(j.name, "does not end in a failure")
			}
		}
	}
	for _, name := range []string{"newest", "superseded"} {
		if !found[name] {
			report(name, "is missing")
		}
	}
	return problems
}

func TestCISupersededProblems(t *testing.T) {
	const newest = `  newest:
    if: github.event_name == 'push' && github.ref == 'refs/heads/feat/roles'
    outputs:
      superseded_by: ${{ steps.decide.outputs.superseded_by }}
    steps:
      - uses: actions/checkout@x
        continue-on-error: true
      - name: decide
        id: decide
        run: scripts/ci-superseded.sh || echo "full run"
`
	const superseded = `  superseded:
    needs: [newest]
    if: ${{ !cancelled() && needs.newest.outputs.superseded_by != '' }}
    steps:
      - run: |
          echo "not tested"
          exit 1
`
	const build = `  # A comment.
  build:
    needs: [newest]
    if: ${{ !cancelled() && needs.newest.outputs.superseded_by == '' }}
    steps:
      - run: go build
`
	const good = "on:\n  push:\njobs:\n" + newest + superseded + build
	const buildIf = "${{ !cancelled() && needs.newest.outputs.superseded_by == '' }}"
	job := func(needs, cond string) string {
		return good + "  later:\n" + needs + cond + "    steps:\n      - run: go vet\n"
	}
	const needs = "    needs: [newest]\n"
	// edit replaces one text that stands in the good workflow.
	edit := func(old, new string) string {
		if strings.Count(good, old) != 1 {
			t.Fatalf("%q stands %d times in the good workflow, want once", old, strings.Count(good, old))
		}
		return strings.Replace(good, old, new, 1)
	}
	cases := []struct {
		name string
		wf   string
		want string // part of the one problem; none when empty
	}{
		{"good", good, ""},
		{"good, always() in a plain value", job(needs, "    if: always() && "+ciSupersededEmpty+"\n"), ""},
		{"good, needs as one name", job("    needs: newest\n", "    if: "+buildIf+"\n"), ""},
		{"good, needs as a block list", job("    needs:\n      - build\n      - newest\n", "    if: "+buildIf+"\n"), ""},
		{"good, an || in parentheses", job(needs, "    if: ${{ !cancelled() && "+ciSupersededEmpty+" && (a || b) }}\n"), ""},

		{"newest missing", edit(newest, ""), "job newest is missing"},
		{"newest for another event", edit(eventPush, "github.event_name == 'pull_request'"), "job newest does not run for exactly"},
		{"newest for another ref", edit(rolesRefTest, "github.ref == 'refs/heads/main'"), "job newest does not run for exactly"},
		{"newest for a wider ref", edit(rolesRefTest, "startsWith(github.ref, 'refs/heads/')"), "job newest does not run for exactly"},
		{"newest without the event test", edit(eventPush+" && ", ""), "job newest does not run for exactly"},
		{"newest without the ref test", edit(" && "+rolesRefTest, ""), "job newest does not run for exactly"},
		{"newest for one ref more", edit(rolesRefTest, rolesRefTest+" || github.ref == 'refs/heads/main'"), "job newest has an if that has an ||"},
		{"newest without its output", edit("superseded_by: ${{ steps.decide.", "superseded_by: ${{ steps.other."), "job newest does not hand on"},
		{"newest red without the script", edit(` || echo "full run"`, ""), "job newest does not run scripts/ci-superseded.sh"},
		{"newest red without a checkout", edit("        continue-on-error: true\n", ""), "job newest fails with its checkout"},
		{"newest continue-on-error on another step", edit("        continue-on-error: true\n      - name: decide\n", "      - name: decide\n        continue-on-error: true\n"), "job newest fails with its checkout"},

		{"a job that does not need newest", job("    needs: [build]\n", "    if: "+buildIf+"\n"), "job later does not need newest"},
		{"a job without the condition", job(needs, "    if: ${{ !cancelled() }}\n"), "job later lacks the condition"},
		{"a job with the opposite condition", job(needs, "    if: ${{ !cancelled() && "+ciSupersededSet+" }}\n"), "job later lacks the condition"},
		{"a job with no status function", job(needs, "    if: "+ciSupersededEmpty+"\n"), "job later does not run when newest was skipped or failed"},
		{"a job with success()", job(needs, "    if: ${{ !cancelled() && success() && "+ciSupersededEmpty+" }}\n"), "job later does not run when newest was skipped or failed"},
		{"a job that tests the result of newest", job(needs, "    if: ${{ !cancelled() && needs.newest.result == 'success' && "+ciSupersededEmpty+" }}\n"), "job later does not run when newest was skipped or failed"},
		{"an || without parentheses", job(needs, "    if: ${{ !cancelled() && "+ciSupersededEmpty+" && a || b }}\n"), "job later has an if that has an ||"},
		{"an if that is a YAML tag", job(needs, "    if: !cancelled() && "+ciSupersededEmpty+"\n"), "job later has an if that begins with !"},

		{"superseded missing", edit(superseded, ""), "job superseded is missing"},
		{"superseded does not fail", edit("          exit 1\n", ""), "job superseded does not end in a failure"},
		{"superseded passes", edit("exit 1", "exit 0"), "job superseded does not end in a failure"},
		{"superseded in every run", edit(" && "+ciSupersededSet, ""), "job superseded lacks the condition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ciSupersededProblems(c.wf)
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("problems = %q, want none", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], c.want) {
				t.Fatalf("problems = %q, want one with %q", got, c.want)
			}
		})
	}

	t.Run("a later job with neither needs nor if", func(t *testing.T) {
		got := ciSupersededProblems(job("", ""))
		if len(got) != 3 {
			t.Fatalf("problems = %q, want three", got)
		}
		for _, p := range got {
			if !strings.HasPrefix(p, "job later ") {
				t.Errorf("problem %q is not about the later job", p)
			}
		}
	})
}

// TestCISupersededWorkflow checks the real ci.yml.
func TestCISupersededWorkflow(t *testing.T) {
	path := "../../.github/workflows/ci.yml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ciSupersededProblems(string(raw)) {
		t.Errorf("%s: %s", path, p)
	}
}
