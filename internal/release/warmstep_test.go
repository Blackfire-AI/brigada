package release

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

var (
	warmJobKey  = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*(#.*)?$`)
	warmStepKey = regexp.MustCompile(`^      - `)
	warmCondKey = regexp.MustCompile(`^      (?:  )?(?:- )?(if|continue-on-error):`)
	warmGoRun   = regexp.MustCompile(`\bgo (mod|build|test|vet|install|run|list|tool|generate)\b`)
)

// warmStepJobs are the CI jobs that must warm the module cache before
// their first Go step: race-shard, whose cache step a warm-up must
// follow so the saved copy holds every module, and govulncheck.
var warmStepJobs = []struct {
	name       string
	afterCache bool
}{
	{"race-shard", true},
	{"govulncheck", false},
}

// warmStepProblems returns one message per job that must run
// scripts/warm-modules.sh when the workflow text breaks that rule: the
// warm-up step is missing, conditional (an if or continue-on-error),
// placed after the first step that runs Go (scripts/race-shard.sh
// counts as one), or, in race-shard, placed before the cache step.
func warmStepProblems(workflow string) []string {
	var problems []string
	lines := strings.Split(workflow, "\n")
	for _, j := range warmStepJobs {
		found := false
		var job []string
		for _, l := range lines {
			if m := warmJobKey.FindStringSubmatch(l); m != nil {
				if found {
					break
				}
				found = m[1] == j.name
				continue
			}
			if found {
				job = append(job, l)
			}
		}
		if !found {
			problems = append(problems, "job "+j.name+" not found")
			continue
		}

		var steps []string
		for _, l := range job {
			if warmStepKey.MatchString(l) {
				steps = append(steps, l)
			} else if len(steps) > 0 {
				steps[len(steps)-1] += "\n" + l
			}
		}

		warm := -1
		for i, s := range steps {
			for _, l := range strings.Split(s, "\n") {
				if t := strings.TrimSpace(l); !strings.HasPrefix(t, "#") && strings.Contains(l, "run: scripts/warm-modules.sh") {
					warm = i
				}
			}
			if warm >= 0 {
				break
			}
		}
		if warm < 0 {
			problems = append(problems, "job "+j.name+" has no step running scripts/warm-modules.sh")
			continue
		}
		for _, l := range strings.Split(steps[warm], "\n") {
			if m := warmCondKey.FindStringSubmatch(l); m != nil {
				problems = append(problems, "job "+j.name+": warm modules step has "+m[1]+", so some runs skip it")
			}
		}

		// The warm-up must precede the first step that runs Go, the
		// warm-up's own go invocations aside.
		firstGo := -1
		for i, s := range steps {
			if i == warm {
				continue
			}
			runsGo := strings.Contains(s, "scripts/race-shard.sh")
			for _, l := range strings.Split(s, "\n") {
				if t := strings.TrimSpace(l); !strings.HasPrefix(t, "#") && warmGoRun.MatchString(l) {
					runsGo = true
				}
			}
			if runsGo {
				firstGo = i
				break
			}
		}
		if firstGo >= 0 && warm > firstGo {
			problems = append(problems, "job "+j.name+": warm modules step runs after the first step that runs Go")
		}

		if j.afterCache {
			cache := -1
			for i, s := range steps {
				if strings.Contains(s, "actions/cache@") {
					cache = i
					break
				}
			}
			switch {
			case cache < 0:
				problems = append(problems, "job "+j.name+": no actions/cache step for the warm-up to follow")
			case warm < cache:
				problems = append(problems, "job "+j.name+": warm modules step must follow the cache step, or the saved cache misses the modules")
			}
		}
	}
	return problems
}

func TestWarmStepProblems(t *testing.T) {
	const (
		checkout = "      - uses: actions/checkout@x\n"
		setupgo  = "      - uses: actions/setup-go@x\n"
		cache    = "      - uses: actions/cache@x\n"
		warm     = "      - name: warm modules\n        run: scripts/warm-modules.sh\n"
		vet      = "      - run: go vet ./...\n"
		raceStep = "      - run: scripts/race-shard.sh x\n"
	)
	wf := func(race, vuln string) string {
		return "jobs:\n  race-shard:\n    steps:\n" + race + "  govulncheck:\n    steps:\n" + vuln
	}
	goodRace := checkout + setupgo + cache + warm + raceStep
	goodVuln := checkout + setupgo + warm + vet
	cases := []struct {
		name string
		wf   string
		bad  int
	}{
		{"both jobs warm before go", wf(goodRace, goodVuln), 0},
		{"race-shard warm missing", wf(checkout+setupgo+cache+raceStep, goodVuln), 1},
		{"govulncheck warm missing", wf(goodRace, checkout+setupgo+vet), 1},
		{"both warm missing", wf(checkout+setupgo+cache+raceStep, checkout+setupgo+vet), 2},
		{"warm with if", wf(checkout+setupgo+cache+"      - name: warm modules\n        if: matrix.shard == 'rest'\n        run: scripts/warm-modules.sh\n"+raceStep, goodVuln), 1},
		{"warm with continue-on-error", wf(checkout+setupgo+cache+"      - name: warm modules\n        continue-on-error: true\n        run: scripts/warm-modules.sh\n"+raceStep, goodVuln), 1},
		{"warm with if on the dash line", wf(checkout+setupgo+cache+"      - if: matrix.shard == 'rest'\n        run: scripts/warm-modules.sh\n"+raceStep, goodVuln), 1},
		{"warm with continue-on-error on the dash line", wf(checkout+setupgo+cache+"      - continue-on-error: true\n        run: scripts/warm-modules.sh\n"+raceStep, goodVuln), 1},
		{"commented-out warm run", wf(checkout+setupgo+cache+"      # - name: warm modules\n      #   run: scripts/warm-modules.sh\n"+raceStep, goodVuln), 1},
		{"warm after go step", wf(checkout+setupgo+cache+raceStep+warm, goodVuln), 1},
		{"warm before cache step", wf(checkout+setupgo+warm+cache+raceStep, goodVuln), 1},
		{"govulncheck warm after go install", wf(goodRace, checkout+setupgo+"      - run: go install x@v1\n"+warm+vet), 1},
		{"no go step after warm is fine", wf(checkout+setupgo+cache+warm, checkout+setupgo+warm), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := warmStepProblems(c.wf); len(got) != c.bad {
				t.Fatalf("problems = %q, want %d", got, c.bad)
			}
		})
	}
}

// TestCIWorkflowWarmsModulesBeforeGo checks the real ci.yml.
func TestCIWorkflowWarmsModulesBeforeGo(t *testing.T) {
	path := "../../.github/workflows/ci.yml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range warmStepProblems(string(raw)) {
		t.Error(fmt.Sprintf("%s: %s", path, p))
	}
}
