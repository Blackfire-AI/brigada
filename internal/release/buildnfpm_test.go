package release

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// buildJobStep is the name, uses target and single-line run command of a
// step in ci.yml's build job.
type buildJobStep struct {
	name string
	uses string
	run  string
}

var (
	buildJobKey    = regexp.MustCompile(`(?m)^  build:\s*$`)
	buildJobNext   = regexp.MustCompile(`(?m)^  [A-Za-z0-9_-]+:\s*$`)
	buildStepStart = regexp.MustCompile(`^      - `)
	stepKeyLine    = regexp.MustCompile(`^(name|uses|run):\s*(.*)$`)
)

// yamlBlock returns the body of a `key: |` block, with its common
// indentation removed.
func yamlBlock(yaml, key string) string {
	lines := strings.Split(yaml, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t != key+": |" && t != key+": |-" {
			continue
		}
		col := len(l) - len(strings.TrimLeft(l, " "))
		var out []string
		for _, next := range lines[i+1:] {
			nt := strings.TrimLeft(next, " ")
			if nt != "" && len(next)-len(nt) <= col {
				break
			}
			if nt == "" {
				out = append(out, "")
			} else {
				out = append(out, next[col+2:])
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// stepEnvValue returns the value of a `KEY: value` line in a workflow or
// composite action step.
func stepEnvValue(yaml, key string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `:\s*['"]?([^'"\s#]+)['"]?\s*$`)
	if m := re.FindStringSubmatch(yaml); m != nil {
		return m[1]
	}
	return ""
}

// scriptAssign returns the unquoted value assigned to key in a shell script.
func scriptAssign(script, key string) string {
	for _, l := range strings.Split(script, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "#") || !strings.HasPrefix(l, key+"=") {
			continue
		}
		v := strings.TrimPrefix(l, key+"=")
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			return v[1 : len(v)-1]
		}
		return v
	}
	return ""
}

// buildJobSteps reads the steps of ci.yml's build job.
func buildJobSteps(workflow string) []buildJobStep {
	m := buildJobKey.FindStringIndex(workflow)
	if m == nil {
		return nil
	}
	rest := workflow[m[1]:]
	if n := buildJobNext.FindStringIndex(rest); n != nil {
		rest = rest[:n[0]]
	}
	var steps []buildJobStep
	for _, l := range strings.Split(rest, "\n") {
		if buildStepStart.MatchString(l) {
			steps = append(steps, buildJobStep{})
			l = "        " + strings.TrimPrefix(l, "      - ")
		}
		if len(steps) == 0 {
			continue
		}
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") {
			continue
		}
		kv := stepKeyLine.FindStringSubmatch(t)
		if kv == nil || len(l)-len(strings.TrimLeft(l, " ")) != 8 {
			continue
		}
		last := &steps[len(steps)-1]
		switch kv[1] {
		case "name":
			last.name = kv[2]
		case "uses":
			last.uses = kv[2]
		case "run":
			last.run = kv[2]
		}
	}
	return steps
}

// releaseNfpmStep returns release.yml's install nfpm step.
func releaseNfpmStep(release string) string {
	const head = "      - name: install nfpm\n"
	i := strings.Index(release, head)
	if i < 0 {
		return ""
	}
	rest := release[i+len(head):]
	if j := strings.Index(rest, "      - name: "); j >= 0 {
		rest = rest[:j]
	}
	return head + rest
}

// nfpmActionProblems returns one message per way the install-nfpm composite
// action breaks the release workflow's pinned-download contract.
func nfpmActionProblems(action, release string) []string {
	var problems []string
	rel := releaseNfpmStep(release)
	if rel == "" {
		return []string{"release.yml has no install nfpm step"}
	}
	wantVersion := stepEnvValue(rel, "NFPM_VERSION")
	wantBase := scriptAssign(yamlBlock(rel, "run"), "base")
	wantArchive := scriptAssign(yamlBlock(rel, "run"), "archive")

	if !strings.Contains(action, "using: composite") {
		problems = append(problems, "install-nfpm action is not composite")
	}
	if !strings.Contains(action, "shell: bash") {
		problems = append(problems, "install-nfpm action must run its step with shell: bash")
	}
	if got := stepEnvValue(action, "NFPM_VERSION"); got == "" || got != wantVersion {
		problems = append(problems, "action NFPM_VERSION must pin the same value as release.yml")
	}
	script := yamlBlock(action, "run")
	if got := scriptAssign(script, "base"); got == "" || got != wantBase {
		problems = append(problems, "action base URL differs from release.yml's")
	}
	if got := scriptAssign(script, "archive"); got == "" || got != wantArchive {
		problems = append(problems, "action archive name differs from release.yml's")
	}
	for _, url := range []string{`"$base/$archive"`, `"$base/checksums.txt"`} {
		if !strings.Contains(script, "curl ") || !strings.Contains(script, url) {
			problems = append(problems, "action must download "+url+" from base")
		}
	}
	verify := strings.Index(script, "sha256sum -c")
	unpack := strings.Index(script, "tar -xzf")
	switch {
	case verify < 0 || !strings.Contains(script, "checksums.txt"):
		problems = append(problems, "action must verify checksums.txt with sha256sum -c")
	case unpack < 0 || verify > unpack:
		problems = append(problems, "action must verify checksums before unpacking the archive")
	}
	if !strings.Contains(script, "/usr/local/bin/nfpm") {
		problems = append(problems, "action must install nfpm to /usr/local/bin/nfpm")
	}
	if !strings.Contains(script, `if [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null`) {
		problems = append(problems, "action must use sudo only when not root and sudo exists")
	}
	if !strings.HasSuffix(strings.TrimSpace(script), "nfpm --version") {
		problems = append(problems, "action must end by printing nfpm --version")
	}
	return problems
}

// buildNfpmStepProblems returns one message per way the build job's
// install nfpm step breaks the local-action contract.
func buildNfpmStepProblems(workflow string) []string {
	steps := buildJobSteps(workflow)
	var problems []string
	install, warm, test := -1, -1, -1
	for i, s := range steps {
		switch s.name {
		case "install nfpm":
			install = i
		case "warm modules":
			warm = i
		case "test":
			test = i
		}
	}
	if install < 0 {
		return []string{"build job has no install nfpm step"}
	}
	if warm >= 0 && install < warm {
		problems = append(problems, "install nfpm step must run after warm modules")
	}
	if test >= 0 && install > test {
		problems = append(problems, "install nfpm step must run before test")
	}
	if steps[install].uses != "./.github/actions/install-nfpm" || steps[install].run != "" {
		problems = append(problems, "install nfpm step must use ./.github/actions/install-nfpm, not a run step")
	}
	return problems
}

// buildVetNoticesStepProblems returns one message per way the build job's
// vet notices module step breaks its command or position.
func buildVetNoticesStepProblems(workflow string) []string {
	steps := buildJobSteps(workflow)
	var problems []string
	vet, notices, test := -1, -1, -1
	for i, s := range steps {
		switch s.name {
		case "vet":
			vet = i
		case "vet notices module":
			notices = i
		case "test":
			test = i
		}
	}
	if notices < 0 {
		return []string{"build job has no vet notices module step"}
	}
	if steps[notices].run != "go -C internal/tools/licenses vet ./..." {
		problems = append(problems, "vet notices module step must run go -C internal/tools/licenses vet ./...")
	}
	if vet >= 0 && notices != vet+1 {
		problems = append(problems, "vet notices module step must run right after vet")
	}
	if test >= 0 && notices > test {
		problems = append(problems, "vet notices module step must run before test")
	}
	return problems
}

func TestNfpmActionProblems(t *testing.T) {
	const goodAction = `name: install nfpm
runs:
  using: composite
  steps:
    - env:
        NFPM_VERSION: 2.49.0
      run: |
        set -euo pipefail
        dir="$(mktemp -d)"
        base="https://github.com/goreleaser/nfpm/releases/download/v${NFPM_VERSION}"
        archive="nfpm_${NFPM_VERSION}_Linux_x86_64.tar.gz"
        curl -fsSL --retry 5 --retry-all-errors -o "$dir/$archive" "$base/$archive"
        curl -fsSL --retry 5 --retry-all-errors -o "$dir/checksums.txt" "$base/checksums.txt"
        (cd "$dir" && grep " $archive\$" checksums.txt | sha256sum -c -)
        tar -xzf "$dir/$archive" -C "$dir" nfpm
        sudo=()
        if [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null; then
          sudo=(sudo)
        fi
        "${sudo[@]}" install "$dir/nfpm" /usr/local/bin/nfpm
        nfpm --version
      shell: bash
`
	const goodRelease = `jobs:
  release:
    steps:
      - name: install nfpm
        env:
          NFPM_VERSION: 2.49.0
        run: |
          set -euo pipefail
          dir="$(mktemp -d)"
          base="https://github.com/goreleaser/nfpm/releases/download/v${NFPM_VERSION}"
          archive="nfpm_${NFPM_VERSION}_Linux_x86_64.tar.gz"
          curl -fsSL -o "$dir/$archive" "$base/$archive"
          curl -fsSL -o "$dir/checksums.txt" "$base/checksums.txt"
          (cd "$dir" && grep " $archive\$" checksums.txt | sha256sum -c -)
          tar -xzf "$dir/$archive" -C "$dir" nfpm
          sudo install "$dir/nfpm" /usr/local/bin/nfpm
      - name: packages
        run: nfpm package
`
	cases := []struct {
		name   string
		action string
		bad    int
	}{
		{"good action", goodAction, 0},
		{"version differs from release", strings.Replace(goodAction, "NFPM_VERSION: 2.49.0", "NFPM_VERSION: 2.48.0", 1), 1},
		{"unpinned base URL", strings.Replace(goodAction, "v${NFPM_VERSION}", "latest", 1), 1},
		{"archive name differs", strings.Replace(goodAction, `archive="nfpm_${NFPM_VERSION}_Linux_x86_64.tar.gz"`, `archive="nfpm.tar.gz"`, 1), 1},
		{"missing verification", strings.Replace(goodAction, `        (cd "$dir" && grep " $archive\$" checksums.txt | sha256sum -c -)`+"\n", "", 1), 1},
		{"verification after unpack", strings.Replace(goodAction,
			`        (cd "$dir" && grep " $archive\$" checksums.txt | sha256sum -c -)`+"\n"+`        tar -xzf "$dir/$archive" -C "$dir" nfpm`,
			`        tar -xzf "$dir/$archive" -C "$dir" nfpm`+"\n"+`        (cd "$dir" && grep " $archive\$" checksums.txt | sha256sum -c -)`, 1), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := nfpmActionProblems(c.action, goodRelease); len(got) != c.bad {
				t.Fatalf("problems = %q, want %d", got, c.bad)
			}
		})
	}
}

func TestBuildNfpmStepProblems(t *testing.T) {
	const goodNfpm = "      - name: install nfpm\n        uses: ./.github/actions/install-nfpm\n"
	const tail = "      - name: guard\n        run: go run ./internal/tools/guard\n" +
		"      - name: vet\n        run: go vet ./...\n" +
		"      - name: vet notices module\n        run: go -C internal/tools/licenses vet ./...\n" +
		"      - name: test\n        run: go test -timeout 20m ./...\n"
	ci := func(nfpm string) string {
		return "jobs:\n  build:\n    steps:\n" +
			"      - name: warm modules\n        uses: ./.github/actions/warm-modules\n" +
			nfpm + tail
	}
	cases := []struct {
		name string
		ci   string
		bad  int
	}{
		{"good build step", ci(goodNfpm), 0},
		{"build step missing", ci(""), 1},
		{"build step after test", ci("") + goodNfpm, 1},
		{"build step replaced by run", ci("      - name: install nfpm\n        run: scripts/install-nfpm.sh\n"), 1},
		{"build step before warm modules", "jobs:\n  build:\n    steps:\n" + goodNfpm +
			"      - name: warm modules\n        uses: ./.github/actions/warm-modules\n" + tail, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := buildNfpmStepProblems(c.ci); len(got) != c.bad {
				t.Fatalf("problems = %q, want %d", got, c.bad)
			}
		})
	}
}

func TestBuildVetNoticesStepProblems(t *testing.T) {
	ci := func(steps string) string {
		return "jobs:\n  build:\n    steps:\n" +
			"      - name: guard\n        run: go run ./internal/tools/guard\n" +
			"      - name: vet\n        run: go vet ./...\n" +
			steps +
			"      - name: test\n        run: go test -timeout 20m ./...\n"
	}
	const notices = "      - name: vet notices module\n        run: go -C internal/tools/licenses vet ./...\n"
	cases := []struct {
		name string
		ci   string
		bad  int
	}{
		{"good", ci(notices), 0},
		{"missing", ci(""), 1},
		{"moved before vet", "jobs:\n  build:\n    steps:\n" + notices +
			"      - name: vet\n        run: go vet ./...\n" +
			"      - name: test\n        run: go test -timeout 20m ./...\n", 1},
		{"moved after test", ci("") + notices, 2},
		{"altered command", ci("      - name: vet notices module\n        run: go -C internal/tools/licenses vet ./internal/...\n"), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := buildVetNoticesStepProblems(c.ci); len(got) != c.bad {
				t.Fatalf("problems = %q, want %d", got, c.bad)
			}
		})
	}
}

// TestCIBuildJobInstallsNfpmAndVetsNotices checks the real ci.yml,
// release.yml and the install-nfpm composite action.
func TestCIBuildJobInstallsNfpmAndVetsNotices(t *testing.T) {
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	const (
		ciPath      = "../../.github/workflows/ci.yml"
		releasePath = "../../.github/workflows/release.yml"
		actionPath  = "../../.github/actions/install-nfpm/action.yml"
	)
	ci, release, action := read(ciPath), read(releasePath), read(actionPath)
	for _, p := range nfpmActionProblems(action, release) {
		t.Errorf("%s: %s", actionPath, p)
	}
	for _, p := range buildNfpmStepProblems(ci) {
		t.Errorf("%s: %s", ciPath, p)
	}
	for _, p := range buildVetNoticesStepProblems(ci) {
		t.Errorf("%s: %s", ciPath, p)
	}
}
