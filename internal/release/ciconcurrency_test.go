package release

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

var (
	topKey          = regexp.MustCompile(`^([A-Za-z_-]+):\s*(#.*)?$`)
	cancelKey       = regexp.MustCompile(`^\s+cancel-in-progress:\s*(.*?)\s*(#.*)?$`)
	groupKey        = regexp.MustCompile(`^\s+group:\s*(.*?)\s*$`)
	jobKey          = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*(#.*)?$`)
	timeoutKey      = regexp.MustCompile(`^    timeout-minutes:\s*\S`)
	branchItem      = regexp.MustCompile(`^\s+-\s*['"]?([^'"\s#]+)['"]?\s*(#.*)?$`)
	refLiteral      = regexp.MustCompile(`refs/heads/[^'"\s)]*`)
	refTest         = regexp.MustCompile(`github\.ref\b`)
	eventPush       = "github.event_name == 'push'"
	rolesRefTest    = "github.ref == 'refs/heads/feat/roles'"
	ciRolesBranch   = "feat/roles"
	ciReleaseBranch = "brigada/release/**"
)

// topBlock returns the lines under a top-level key, up to the next
// top-level line, and whether the key exists.
func topBlock(lines []string, key string) ([]string, bool) {
	for i, l := range lines {
		if m := topKey.FindStringSubmatch(l); m != nil && m[1] == key {
			var out []string
			for _, n := range lines[i+1:] {
				if n != "" && !strings.HasPrefix(n, " ") && !strings.HasPrefix(n, "#") {
					break
				}
				out = append(out, n)
			}
			return out, true
		}
	}
	return nil, false
}

// ciConcurrencyProblems returns one message per way the workflow text
// breaks the CI queue rule: pushes to feat/roles share one fixed group and
// queue, every other event has a group of its own by run id, and
// cancel-in-progress is a literal false. Pushes to main, feat/roles and
// brigada/release/** must all be listed, with no other branch glob: a
// missing release branch would end every release as ci_timeout. It also
// reports a job without timeout-minutes, since a stuck run holds up the
// queue.
func ciConcurrencyProblems(workflow string) []string {
	lines := strings.Split(workflow, "\n")
	var problems []string

	on, ok := topBlock(lines, "on")
	pushBranches := map[string]bool{}
	if !ok {
		problems = append(problems, "no on block")
	} else {
		inPush, inBranches := false, false
		for _, l := range on {
			t := strings.TrimSpace(l)
			ind := len(l) - len(strings.TrimLeft(l, " "))
			switch {
			case t == "" || strings.HasPrefix(t, "#"):
			case ind == 2:
				inPush, inBranches = strings.HasPrefix(t, "push:"), false
			case inPush && ind == 4:
				inBranches = strings.HasPrefix(t, "branches:")
			case inPush && inBranches:
				if m := branchItem.FindStringSubmatch(l); m != nil {
					pushBranches[m[1]] = true
				}
			}
		}
		for _, want := range []string{"main", ciRolesBranch, ciReleaseBranch} {
			if !pushBranches[want] {
				problems = append(problems, "push branches lack "+want)
			}
		}
		for b := range pushBranches {
			if b != ciReleaseBranch && strings.ContainsAny(b, "*?[") {
				problems = append(problems, "push branch pattern "+b+" is wider than feat/roles and brigada/release/**")
			}
		}
	}

	block, ok := topBlock(lines, "concurrency")
	if !ok {
		problems = append(problems, "no top-level concurrency block")
	} else {
		group, cancel, haveCancel := "", "", false
		for _, l := range block {
			if m := groupKey.FindStringSubmatch(l); m != nil {
				group = m[1]
			}
			if m := cancelKey.FindStringSubmatch(l); m != nil {
				cancel, haveCancel = m[1], true
			}
		}
		switch {
		case !haveCancel:
			problems = append(problems, "cancel-in-progress is missing")
		case cancel != "false":
			problems = append(problems, "cancel-in-progress is "+cancel+", not the literal false")
		}
		switch {
		case group == "":
			problems = append(problems, "concurrency has no group")
		default:
			if !strings.Contains(group, eventPush) {
				problems = append(problems, "group does not test the event name: a pull request or a manual run can share the feat/roles group")
			}
			if !strings.Contains(group, rolesRefTest) {
				problems = append(problems, "group does not test the ref against exactly refs/heads/feat/roles")
			}
			if len(refTest.FindAllString(group, -1)) != 1 || strings.Contains(group, "startsWith") || strings.Contains(group, "contains(") {
				problems = append(problems, "group tests the ref in a way wider than one equality")
			}
			for _, r := range refLiteral.FindAllString(group, -1) {
				if r != "refs/heads/feat/roles" {
					problems = append(problems, "group names the ref "+r+", wider than feat/roles")
				}
			}
			if !strings.Contains(group, "github.run_id") {
				problems = append(problems, "no group with github.run_id: other events share one group")
			}
		}
	}

	jobs, ok := topBlock(lines, "jobs")
	if !ok {
		problems = append(problems, "no jobs")
	}
	name, has := "", false
	flush := func() {
		if name != "" && !has {
			problems = append(problems, "job "+name+" has no timeout-minutes")
		}
	}
	for _, l := range jobs {
		if m := jobKey.FindStringSubmatch(l); m != nil {
			flush()
			name, has = m[1], false
		} else if timeoutKey.MatchString(l) {
			has = true
		}
	}
	flush()
	return problems
}

func TestCIConcurrencyProblems(t *testing.T) {
	const jobs = "jobs:\n  a:\n    runs-on: x\n    timeout-minutes: 5\n    steps:\n      - run: go build\n"
	const group = "${{ github.event_name == 'push' && github.ref == 'refs/heads/feat/roles' && 'ci-queue-feat-roles' || format('ci-run-{0}', github.run_id) }}"
	build := func(branches, conc, jobs string) string {
		return "name: ci\non:\n  push:\n    branches:\n" + branches + "  pull_request:\n  workflow_call:\n  workflow_dispatch:\n" + conc + jobs
	}
	const both = "      - main\n      - feat/roles\n      - brigada/release/**\n"
	conc := func(group, cancel string) string {
		s := "concurrency:\n  group: " + group + "\n"
		if cancel != "" {
			s += "  cancel-in-progress: " + cancel + "\n"
		}
		return s
	}
	cases := []struct {
		name string
		wf   string
		bad  bool
	}{
		{"good", build(both, conc(group, "false"), jobs), false},
		{"cancel-in-progress missing", build(both, conc(group, ""), jobs), true},
		{"cancel-in-progress true", build(both, conc(group, "true"), jobs), true},
		{"cancel-in-progress an expression", build(both, conc(group, "${{ github.ref != 'refs/heads/feat/roles' }}"), jobs), true},
		{"ref pattern wider, startsWith", build(both, conc(strings.Replace(group, rolesRefTest, "startsWith(github.ref, 'refs/heads/feat/')", 1), "false"), jobs), true},
		{"ref pattern wider, release refs added", build(both, conc(strings.Replace(group, rolesRefTest, rolesRefTest+" || github.ref == 'refs/heads/brigada/release/x'", 1), "false"), jobs), true},
		{"ref pattern wider, release startsWith added", build(both, conc(strings.Replace(group, rolesRefTest, rolesRefTest+" || startsWith(github.ref, 'refs/heads/brigada/release/')", 1), "false"), jobs), true},
		{"ref pattern wider, branch glob", build("      - main\n      - feat/**\n      - brigada/release/**\n", conc(group, "false"), jobs), true},
		{"ref pattern wider, brigada glob", build("      - main\n      - feat/roles\n      - brigada/**\n      - brigada/release/**\n", conc(group, "false"), jobs), true},
		{"ref pattern wider, release star glob", build("      - main\n      - feat/roles\n      - brigada/release*\n      - brigada/release/**\n", conc(group, "false"), jobs), true},
		{"main shares a group", build(both, conc("ci-queue-feat-roles", "false"), jobs), true},
		{"main shares a group, ref not tested", build(both, conc("${{ github.event_name == 'push' && 'ci-queue' || format('ci-run-{0}', github.run_id) }}", "false"), jobs), true},
		{"pull request shares the feat/roles group", build(both, conc("${{ github.ref == 'refs/heads/feat/roles' && 'ci-queue-feat-roles' || format('ci-run-{0}', github.run_id) }}", "false"), jobs), true},
		{"manual run shares the feat/roles group", build(both, conc("${{ github.event_name != 'pull_request' && github.ref == 'refs/heads/feat/roles' && 'ci-queue-feat-roles' || format('ci-run-{0}', github.run_id) }}", "false"), jobs), true},
		{"no concurrency block", build(both, "", jobs), true},
		{"feat/roles missing from push branches", build("      - main\n      - brigada/release/**\n", conc(group, "false"), jobs), true},
		{"brigada/release/** missing from push branches", build("      - main\n      - feat/roles\n", conc(group, "false"), jobs), true},
		{"a job without timeout-minutes", build(both, conc(group, "false"), jobs+"  b:\n    runs-on: x\n    steps:\n      - run: go vet\n"), true},
		{"first job without timeout-minutes", build(both, conc(group, "false"), "jobs:\n  b:\n    runs-on: x\n  a:\n    timeout-minutes: 5\n"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ciConcurrencyProblems(c.wf)
			if c.bad && len(got) == 0 {
				t.Fatal("no problem reported")
			}
			if !c.bad && len(got) != 0 {
				t.Fatalf("problems = %q, want none", got)
			}
		})
	}
}

// TestCIWorkflowQueuesFeatRoles checks the real ci.yml.
func TestCIWorkflowQueuesFeatRoles(t *testing.T) {
	path := "../../.github/workflows/ci.yml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ciConcurrencyProblems(string(raw)) {
		t.Error(fmt.Sprintf("%s: %s", path, p))
	}
}
