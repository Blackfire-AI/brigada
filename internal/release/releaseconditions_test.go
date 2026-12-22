package release

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// releaseConditions pins each release-workflow job's if: !cancelled() keeps
// the job evaluating when a job it needs was skipped instead of relying on
// GitHub's default success() status check, the result test keeps it off a
// failed or skipped need, and homebrew additionally only runs for a final
// (non-prerelease) tag.
var releaseConditions = map[string]string{
	"release":  "${{ !cancelled() && needs.checks.result == 'success' }}",
	"homebrew": "${{ !cancelled() && needs.release.result == 'success' && !contains(github.ref_name, '-') }}",
	"install":  "${{ !cancelled() && needs.release.result == 'success' }}",
}

// releaseConditionsProblems returns one message per way the workflow text
// breaks the pinned conditions of the release, homebrew and install jobs.
func releaseConditionsProblems(workflow string) []string {
	var problems []string
	report := func(job, format string, args ...any) {
		problems = append(problems, "job "+job+" "+fmt.Sprintf(format, args...))
	}
	jobs := map[string]ciSupersededJob{}
	for _, j := range ciSupersededJobs(workflow) {
		jobs[j.name] = j
	}
	for _, name := range []string{"release", "homebrew", "install"} {
		want := releaseConditions[name]
		j, ok := jobs[name]
		if !ok {
			report(name, "is missing")
			continue
		}
		if j.cond == "" {
			report(name, "has no if")
			continue
		}
		if j.cond != want {
			report(name, "has if %s, want %s", j.cond, want)
		}
	}
	return problems
}

func TestReleaseConditionsProblems(t *testing.T) {
	rel, brew, inst := releaseConditions["release"], releaseConditions["homebrew"], releaseConditions["install"]
	job := func(name, needs, cond string) string {
		return "  " + name + ":\n    needs: " + needs + "\n    if: " + cond + "\n    steps:\n      - run: go build\n"
	}
	good := "jobs:\n" + job("release", "checks", rel) + job("homebrew", "release", brew) + job("install", "release", inst)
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

		{"release without an if", edit("    if: "+rel+"\n", ""), "job release has no if"},
		{"release with success()", edit(rel, "${{ success() && needs.checks.result == 'success' }}"), "job release has if"},
		{"release without !cancelled()", edit(rel, "${{ needs.checks.result == 'success' }}"), "job release has if"},
		{"release with a wrong result test", edit(rel, "${{ !cancelled() && needs.checks.result == 'failure' }}"), "job release has if"},

		{"homebrew without an if", edit("    if: "+brew+"\n", ""), "job homebrew has no if"},
		{"homebrew with success()", edit(brew, "${{ success() && needs.release.result == 'success' && !contains(github.ref_name, '-') }}"), "job homebrew has if"},
		{"homebrew without !cancelled()", edit(brew, "${{ needs.release.result == 'success' && !contains(github.ref_name, '-') }}"), "job homebrew has if"},
		{"homebrew with a wrong result test", edit(brew, "${{ !cancelled() && needs.release.result == 'skipped' && !contains(github.ref_name, '-') }}"), "job homebrew has if"},
		{"homebrew without the tag-name test", edit(brew, inst), "job homebrew has if"},

		{"install without an if", edit("    if: "+inst+"\n", ""), "job install has no if"},
		{"install with success()", edit(inst, "${{ success() && needs.release.result == 'success' }}"), "job install has if"},
		{"install without !cancelled()", edit(inst, "${{ needs.release.result == 'success' }}"), "job install has if"},
		{"install with a wrong result test", edit(inst, "${{ !cancelled() && needs.release.result == 'failure' }}"), "job install has if"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := releaseConditionsProblems(c.wf)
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
}

// TestReleaseConditionsWorkflow checks the real release.yml.
func TestReleaseConditionsWorkflow(t *testing.T) {
	raw, err := os.ReadFile(releaseWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range releaseConditionsProblems(string(raw)) {
		t.Errorf("%s: %s", releaseWorkflow, p)
	}
}
