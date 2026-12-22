package release

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ciRaceWorkflow is the CI workflow, read as text: the race shards'
// rules are about its text, not YAML.
const ciRaceWorkflow = "../../.github/workflows/ci.yml"

// ciRaceRunStep is the line of the step that runs one race shard.
const ciRaceRunStep = `run: scripts/race-shard.sh "${{ matrix.shard }}"`

var (
	ciRaceShardsLine = regexp.MustCompile(`(?m)^shards="([^"]*)"$`)
	ciRaceMatrixLine = regexp.MustCompile(`^\s+shard:\s*\[([^]]*)\]\s*$`)
)

// ciRaceShards returns the shards scripts/race-shard.sh defines, in its
// order.
func ciRaceShards(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../scripts/race-shard.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := ciRaceShardsLine.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("scripts/race-shard.sh does not set shards")
	}
	return strings.Fields(m[1])
}

// ciRaceShardProblems returns one message per way the workflow text
// breaks the rule for the race shards: the race-shard job's matrix lists
// exactly the shards the script defines, in its order, and the job has
// fail-fast: false and runs the script with the matrix's shard; and the
// job race, the required check, needs race-shard.
func ciRaceShardProblems(workflow string, shards []string) []string {
	var problems []string
	report := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	found := map[string]bool{}
	for _, j := range ciSupersededJobs(workflow) {
		found[j.name] = true
		switch j.name {
		case "race":
			if !slices.Contains(j.needs, "race-shard") {
				report("job race does not need race-shard: needs %v", j.needs)
			}
		case "race-shard":
			var matrix []string
			failFast, runs := false, false
			for _, l := range j.lines {
				if m := ciRaceMatrixLine.FindStringSubmatch(l); m != nil {
					matrix = strings.FieldsFunc(m[1], func(r rune) bool { return strings.ContainsRune("[], '\"", r) })
				}
				switch strings.TrimSpace(l) {
				case "fail-fast: false":
					failFast = true
				case ciRaceRunStep:
					runs = true
				}
			}
			if len(matrix) == 0 {
				report("job race-shard has no matrix list of shards")
			} else if !slices.Equal(matrix, shards) {
				before := len(problems)
				for _, s := range shards {
					if !slices.Contains(matrix, s) {
						report("job race-shard's matrix lacks %s", s)
					}
				}
				for _, s := range matrix {
					if !slices.Contains(shards, s) {
						report("job race-shard's matrix adds %s, which the script has no shard for", s)
					}
				}
				if len(problems) == before {
					report("job race-shard's matrix lists the shards as %v, not in the script's order %v", matrix, shards)
				}
			}
			if !failFast {
				report("job race-shard has no fail-fast: false, so one failed shard cancels the others")
			}
			if !runs {
				report("job race-shard has no step with " + ciRaceRunStep)
			}
		}
	}
	for _, name := range []string{"race", "race-shard"} {
		if !found[name] {
			report("job %s is missing", name)
		}
	}
	return problems
}

func TestCIRaceShardProblems(t *testing.T) {
	raw, err := os.ReadFile(ciRaceWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	wf := string(raw)
	shards := ciRaceShards(t)
	matrix := "shard: [" + strings.Join(shards, ", ") + "]"
	run := "- name: race\n        " + ciRaceRunStep + "\n"
	// edit replaces one text that stands in the real workflow.
	edit := func(old, new string) string {
		if strings.Count(wf, old) != 1 {
			t.Fatalf("%q stands %d times in the real workflow, want once", old, strings.Count(wf, old))
		}
		return strings.Replace(wf, old, new, 1)
	}
	list := func(s ...[]string) string {
		return "shard: [" + strings.Join(slices.Concat(s...), ", ") + "]"
	}
	cases := []struct {
		name string
		wf   string
		want string // part of the one problem; none when empty
	}{
		{"good", wf, ""},
		{"matrix lacks a shard", edit(matrix, list(shards[:6], shards[7:])), "matrix lacks " + shards[6]},
		{"matrix adds a shard", edit(matrix, list(shards, []string{"engine-8"})), "matrix adds engine-8"},
		{"matrix reordered", edit(matrix, list([]string{shards[1], shards[0]}, shards[2:])), "not in the script's order"},
		{"race without race-shard", edit("needs: [newest, race-shard]", "needs: [newest]"), "job race does not need race-shard"},
		{"fail-fast missing", edit("      fail-fast: false\n", ""), "has no fail-fast: false"},
		{"fail-fast true", edit("fail-fast: false", "fail-fast: true"), "has no fail-fast: false"},
		{"the step runs the script without the shard", edit(ciRaceRunStep, "run: scripts/race-shard.sh"), "has no step with"},
		{"no step runs the script", edit(run, ""), "has no step with"},
		{"race missing", edit("  race:\n    name: race\n", ""), "job race is missing"},
		{"race-shard missing", edit("  race-shard:\n", ""), "job race-shard is missing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ciRaceShardProblems(c.wf, shards)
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

// TestCIRaceShardWorkflow checks the real ci.yml against the real script.
func TestCIRaceShardWorkflow(t *testing.T) {
	raw, err := os.ReadFile(ciRaceWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ciRaceShardProblems(string(raw), ciRaceShards(t)) {
		t.Errorf("%s: %s", ciRaceWorkflow, p)
	}
}
