package release

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The floor for every Go the workflows run: go.mod says the same, and
// setup-go sets GOTOOLCHAIN to local, so an older patch fails to build
// instead of fetching a newer one.
const (
	goFloorMinor = 27
	goFloorPatch = 5
)

var (
	setupGoUses  = regexp.MustCompile(`^(\s*)-?\s*uses:\s*actions/setup-go@`)
	goVersionKey = regexp.MustCompile(`^\s*go-version:\s*['"]?([^'"\s#]*)['"]?\s*(#.*)?$`)
	goFileKey    = regexp.MustCompile(`^\s*go-version-file:`)
	checkLatest  = regexp.MustCompile(`^\s*check-latest:\s*['"]?true['"]?\s*(#.*)?$`)
	goExact      = regexp.MustCompile(`^1\.(\d+)\.(\d+)$`)
	goFloating   = regexp.MustCompile(`^1\.(\d+)(\.x)?$`)
)

// setupGoProblems returns one message per setup-go step in the workflow
// text that could accept a Go patch below 1.27.5, and one when it has no
// setup-go step at all. A step is safe with an exact version at or above
// the floor, or with a floating 1.N or 1.N.x of the floor's minor or
// later together with check-latest: true, which makes setup-go take the
// newest release of that line instead of a runner's cached one.
func setupGoProblems(workflow string) []string {
	lines := strings.Split(workflow, "\n")
	var problems []string
	steps := 0
	for i, line := range lines {
		m := setupGoUses.FindStringSubmatch(line)
		if m == nil || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		steps++
		// The step runs to the next line at or left of its own "- " dash.
		dash := strings.Index(line, "-")
		if !strings.HasPrefix(strings.TrimSpace(line), "-") {
			dash = len(m[1])
		}
		version, latest, file := "", false, false
		for _, l := range lines[i+1:] {
			if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") &&
				len(l)-len(strings.TrimLeft(l, " ")) <= dash {
				break
			}
			if v := goVersionKey.FindStringSubmatch(l); v != nil {
				version = v[1]
			}
			if goFileKey.MatchString(l) {
				file = true
			}
			if checkLatest.MatchString(l) {
				latest = true
			}
		}
		where := fmt.Sprintf("setup-go step at line %d", i+1)
		switch {
		case file && version == "":
			problems = append(problems, where+": go-version-file is not pinned to the floor")
		case version == "":
			problems = append(problems, where+": no go-version")
		default:
			if e := goExact.FindStringSubmatch(version); e != nil {
				minor, _ := strconv.Atoi(e[1])
				patch, _ := strconv.Atoi(e[2])
				if minor < goFloorMinor || (minor == goFloorMinor && patch < goFloorPatch) {
					problems = append(problems, where+": exact go-version "+version+" is below 1.27.5")
				}
			} else if f := goFloating.FindStringSubmatch(version); f != nil {
				minor, _ := strconv.Atoi(f[1])
				if minor < goFloorMinor {
					problems = append(problems, where+": go-version "+version+" is below 1.27")
				} else if !latest {
					problems = append(problems, where+": floating go-version "+version+" without check-latest: true")
				}
			} else {
				problems = append(problems, where+": go-version "+version+" is not an exact 1.N.P or a floating 1.N.x")
			}
		}
	}
	if steps == 0 {
		problems = append(problems, "no setup-go step")
	}
	return problems
}

func TestSetupGoProblems(t *testing.T) {
	step := func(with string) string {
		return "jobs:\n  a:\n    steps:\n      - uses: actions/setup-go@abc # v7.1.0\n" + with + "      - run: go build\n"
	}
	cases := []struct {
		name string
		wf   string
		bad  int
	}{
		{"floating with check-latest", step("        with:\n          go-version: 1.27.x\n          check-latest: true\n"), 0},
		{"floating quoted, check-latest after others", step("        with:\n          go-version: '1.27.x'\n          cache: false\n          check-latest: true\n"), 0},
		{"exact at the floor", step("        with:\n          go-version: 1.27.5\n"), 0},
		{"exact above the floor", step("        with:\n          go-version: 1.27.9\n"), 0},
		{"floating without check-latest", step("        with:\n          go-version: 1.27.x\n"), 1},
		{"check-latest false", step("        with:\n          go-version: 1.27.x\n          check-latest: false\n"), 1},
		{"no version", step("        with:\n          cache: true\n"), 1},
		{"no with", step(""), 1},
		{"version file", step("        with:\n          go-version-file: go.mod\n"), 1},
		{"lower exact", step("        with:\n          go-version: 1.27.4\n"), 1},
		{"older minor, exact", step("        with:\n          go-version: 1.26.9\n"), 1},
		{"older minor, floating", step("        with:\n          go-version: 1.26.x\n          check-latest: true\n"), 1},
		{"range", step("        with:\n          go-version: '>=1.20'\n          check-latest: true\n"), 1},
		{"stable alias", step("        with:\n          go-version: stable\n"), 1},
		{"check-latest of another step does not count", step("        with:\n          go-version: 1.27.x\n") +
			"      - uses: actions/cache@x\n        with:\n          check-latest: true\n", 1},
		{"new job with a bad step after a good one", step("        with:\n          go-version: 1.27.x\n          check-latest: true\n") +
			"  b:\n    steps:\n      - uses: actions/setup-go@abc\n        with:\n          go-version: 1.27.x\n", 1},
		{"commented step is ignored", "      # - uses: actions/setup-go@abc\n" + step("        with:\n          go-version: 1.27.5\n"), 0},
		{"no setup-go at all", "jobs:\n  a:\n    steps:\n      - run: go build\n", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := setupGoProblems(c.wf); len(got) != c.bad {
				t.Fatalf("problems = %q, want %d", got, c.bad)
			}
		})
	}
}

// TestWorkflowsPinGoFloor checks every setup-go step of the CI and release
// workflows, so a new job cannot run on a Go patch below the floor.
func TestWorkflowsPinGoFloor(t *testing.T) {
	for _, path := range []string{"../../.github/workflows/ci.yml", releaseWorkflow} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range setupGoProblems(string(raw)) {
			t.Errorf("%s: %s", path, p)
		}
	}
}
