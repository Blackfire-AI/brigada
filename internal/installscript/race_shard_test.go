package installscript

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// raceShardScript is the script under test. It reads the weights table
// scripts/race-shard.weights beside it, so a test with a table of its
// own runs a copy made by raceShardCopy.
const raceShardScript = "../../scripts/race-shard.sh"

const (
	// raceShardModule is the module path the stand-in go answers with.
	raceShardModule = "example.com/invalid"
	raceShardEngine = raceShardModule + "/internal/engine"
)

// raceShardEngineShards are the script's engine shards, in its order.
var raceShardEngineShards = []string{"engine-1", "engine-2", "engine-3", "engine-4", "engine-5", "engine-6", "engine-7"}

// raceShardGo stands in for the go tool: it notes every call in the file
// STUB_CALLS names, answers the calls the script makes with what the
// test sets in STUB_MODULE, STUB_PACKAGES and STUB_TESTS, fails the -run
// call with status 7 when STUB_FAIL_RUN is yes, and fails any other call.
const raceShardGo = `#!/bin/sh
printf '%s\n' "$*" >>"$STUB_CALLS"
case "${1:-} ${2:-}" in
  'list -m') printf '%s\n' "$STUB_MODULE"; exit 0 ;;
  'list ./...') cat "$STUB_PACKAGES"; exit 0 ;;
esac
case " $* " in
  *" -list "*)
    cat "$STUB_TESTS"
    printf 'ok  \t%s/internal/engine\t0.012s\ngo: warning: a line the go tool may print before the list\n' "$STUB_MODULE"
    exit 0 ;;
  *" -run "*)
    [ "${STUB_FAIL_RUN:-}" != yes ] && exit 0
    echo '--- FAIL: a test (0.01s)' >&2
    exit 7 ;;
esac
echo "stand-in go: unexpected call: $*" >&2
exit 3
`

// raceShardWeights is a synthetic weights table.
const raceShardWeights = `# A synthetic table for the test.
TestSyntheticEight 8.00
TestSyntheticFourA 4.00
TestSyntheticFoura 4.00
TestSyntheticNine 9.00
TestSyntheticSeven 7.00
TestSyntheticSix 6.00
TestSyntheticTen 10.00
`

// raceShardTests is what the stand-in answers go test -list with, as
// unsorted as the go tool prints it: the table's tests, a Fuzz and an
// Example name and TestSyntheticNewlyDiscovered, which no table lists.
const raceShardTests = `TestSyntheticSix
TestSyntheticNewlyDiscovered
TestSyntheticFoura
FuzzSyntheticNew
TestSyntheticTen
ExampleSynthetic
TestSyntheticFourA
TestSyntheticNine
TestSyntheticEight
TestSyntheticSeven
`

// raceShardPackages is what the stand-in answers go list ./... with,
// with a package no shard names besides.
const raceShardPackages = raceShardModule + "/cmd/brigada\n" +
	raceShardModule + "/internal/api\n" +
	raceShardEngine + "\n" +
	raceShardModule + "/internal/newpackage\n" +
	raceShardModule + "/internal/runner\n" +
	raceShardModule + "/internal/store\n"

// raceShardWantList is the --list output the table and the list above
// deal. The five heaviest tests each take the first shard free, and
// FourA takes engine-6 before Foura takes engine-7, since C order puts A
// before a. The three unlisted tests weigh default_weight each and go by
// name to the shard with the least weight: ExampleSynthetic to engine-6,
// the lower of the two tied at 4; FuzzSyntheticNew to engine-7, lighter
// than engine-6; TestSyntheticNewlyDiscovered to engine-6, again the
// lower of the two tied at 4 and default_weight. A default weight lies
// between 0 and 0.5, so engine-6 stays lighter than engine-5 whatever its
// exact value.
const raceShardWantList = `engine-1 example.com/invalid/internal/engine TestSyntheticTen
engine-2 example.com/invalid/internal/engine TestSyntheticNine
engine-3 example.com/invalid/internal/engine TestSyntheticEight
engine-4 example.com/invalid/internal/engine TestSyntheticSeven
engine-5 example.com/invalid/internal/engine TestSyntheticSix
engine-6 example.com/invalid/internal/engine ExampleSynthetic
engine-6 example.com/invalid/internal/engine TestSyntheticFourA
engine-6 example.com/invalid/internal/engine TestSyntheticNewlyDiscovered
engine-7 example.com/invalid/internal/engine FuzzSyntheticNew
engine-7 example.com/invalid/internal/engine TestSyntheticFoura
core example.com/invalid/internal/api
core example.com/invalid/internal/runner
core example.com/invalid/internal/store
cmd example.com/invalid/cmd/brigada
rest example.com/invalid/internal/newpackage
`

// raceShardNeedBash skips the test when bash, which the script needs, is
// missing.
func raceShardNeedBash(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is unavailable")
	}
}

// raceShardCopy copies the script into a temp scripts/ directory beside a
// weights table, since the script reads the table there, and returns the
// copy's path. No table is written when table is empty.
func raceShardCopy(t *testing.T, table string) string {
	t.Helper()
	raw, err := os.ReadFile(raceShardScript)
	if err != nil {
		t.Fatal(err)
	}
	scripts := filepath.Join(t.TempDir(), "scripts")
	if err := os.Mkdir(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(scripts, "race-shard.sh")
	if err := testsupport.WriteExecutable(script, raw); err != nil {
		t.Fatal(err)
	}
	if table != "" {
		if err := os.WriteFile(filepath.Join(scripts, "race-shard.weights"), []byte(table), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return script
}

// raceShardResult is one run of the script: its output, its exit status
// and the calls the stand-in go took, one per line, in order.
type raceShardResult struct {
	out   string
	code  int
	calls []string
}

// raceShardRun runs the script with the stand-in go first on PATH, with
// pkgs and tests as what it answers go list ./... and go test -list with,
// from the module root, the directory above scripts/.
func raceShardRun(t *testing.T, script, pkgs, tests string, failRun bool, args ...string) raceShardResult {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testsupport.WriteExecutable(filepath.Join(dir, "bin", "go"), []byte(raceShardGo)); err != nil {
		t.Fatal(err)
	}
	file := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	calls := file("calls", "")
	env := append(os.Environ(),
		"PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_CALLS="+calls,
		"STUB_MODULE="+raceShardModule,
		"STUB_PACKAGES="+file("packages", pkgs),
		"STUB_TESTS="+file("tests", tests),
	)
	if failRun {
		env = append(env, "STUB_FAIL_RUN=yes")
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = filepath.Dir(filepath.Dir(script))
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	made, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if len(made) > 0 {
		got = strings.Split(strings.TrimSuffix(string(made), "\n"), "\n")
	}
	return raceShardResult{out: string(out), code: code, calls: got}
}

// raceShardPlan splits a --list output into each shard's engine tests, in
// order, and each package shard's packages.
func raceShardPlan(t *testing.T, out string) (engine, pkgs map[string][]string) {
	t.Helper()
	engine, pkgs = map[string][]string{}, map[string][]string{}
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		f := strings.Fields(l)
		want := 2
		if len(f) > 1 && f[1] == raceShardEngine {
			want = 3
		}
		if len(f) != want {
			t.Fatalf("line %q: want a shard and a package, and a test for an engine shard", l)
		}
		if f[1] == raceShardEngine {
			engine[f[0]] = append(engine[f[0]], f[2])
		} else {
			pkgs[f[0]] = append(pkgs[f[0]], f[1])
		}
	}
	return engine, pkgs
}

// TestRaceShardList checks --list against the deal the synthetic table
// and test list give, and the three rules it must keep: every listed
// test, and nothing else, in exactly one engine shard; the two heaviest
// on different shards; and every package but the engine's in exactly one
// of core, cmd and rest.
func TestRaceShardList(t *testing.T) {
	raceShardNeedBash(t)
	got := raceShardRun(t, raceShardCopy(t, raceShardWeights), raceShardPackages, raceShardTests, false, "--list")
	if got.code != 0 {
		t.Fatalf("the script failed: %d\n%s", got.code, got.out)
	}
	if got.out != raceShardWantList {
		t.Fatalf("list =\n%swant\n%s", got.out, raceShardWantList)
	}
	engine, pkgs := raceShardPlan(t, got.out)

	var dealt, placed []string
	shardOf := map[string]string{}
	for _, shard := range raceShardEngineShards {
		dealt = append(dealt, engine[shard]...)
		for _, name := range engine[shard] {
			shardOf[name] = shard
		}
	}
	for _, shard := range []string{"core", "cmd", "rest"} {
		placed = append(placed, pkgs[shard]...)
	}
	listed := strings.Fields(raceShardTests)
	slices.Sort(dealt)
	slices.Sort(listed)
	if !slices.Equal(dealt, listed) {
		t.Errorf("the engine shards hold %v, want exactly the listed tests %v", dealt, listed)
	}
	if shardOf["TestSyntheticTen"] == shardOf["TestSyntheticNine"] {
		t.Errorf("the two heaviest tests both land on shard %q", shardOf["TestSyntheticTen"])
	}
	var want []string
	for _, pkg := range strings.Fields(raceShardPackages) {
		if pkg != raceShardEngine {
			want = append(want, pkg)
		}
	}
	slices.Sort(placed)
	if !slices.Equal(placed, want) {
		t.Errorf("core, cmd and rest hold %v, want every package but the engine's, each once: %v", placed, want)
	}
}

// TestRaceShardRun checks each engine shard's run: one go test -list,
// one go test with the race flags and a -run pattern of exactly the
// tests --list gives that shard, in that order, the engine package last;
// and a count line with the shard's share of the weighted time.
func TestRaceShardRun(t *testing.T) {
	raceShardNeedBash(t)
	script := raceShardCopy(t, raceShardWeights)
	list := raceShardRun(t, script, raceShardPackages, raceShardTests, false, "--list")
	engine, _ := raceShardPlan(t, list.out)
	count := regexp.MustCompile(`^` + regexp.QuoteMeta(raceShardEngine) + `: (\d+) tests \((\d+\.\d)% of the weighted time\)$`)
	var shares []float64
	for _, shard := range raceShardEngineShards {
		t.Run(shard, func(t *testing.T) {
			got := raceShardRun(t, script, raceShardPackages, raceShardTests, false, shard)
			if got.code != 0 {
				t.Fatalf("the script failed: %d\n%s", got.code, got.out)
			}
			var lists, runs int
			for _, call := range got.calls {
				switch {
				case strings.Contains(call, " -list "):
					lists++
				case strings.Contains(call, " -run "):
					runs++
					want := "test -race -count=1 -timeout 40m -run ^(" + strings.Join(engine[shard], "|") + ")$ " + raceShardEngine
					if call != want {
						t.Errorf("go ran as %q, want %q", call, want)
					}
				}
			}
			if lists != 1 || runs != 1 {
				t.Errorf("go took %d -list calls and %d -run calls, want one of each: %q", lists, runs, got.calls)
			}
			first, _, _ := strings.Cut(got.out, "\n")
			m := count.FindStringSubmatch(first)
			if m == nil {
				t.Fatalf("first line %q, want the count line", first)
			}
			if n, err := strconv.Atoi(m[1]); err != nil || n != len(engine[shard]) {
				t.Errorf("count line says %s tests, want the %d of %s in --list", m[1], len(engine[shard]), shard)
			}
			share, err := strconv.ParseFloat(m[2], 64)
			if err != nil {
				t.Fatal(err)
			}
			shares = append(shares, share)
		})
	}
	if t.Failed() {
		return
	}
	// The weights fall from engine-1 to engine-7, so do the shares, and
	// the seven share the whole weighted time.
	seventh := 100.0 / float64(len(raceShardEngineShards))
	if shares[0] <= seventh || shares[len(shares)-1] >= seventh {
		t.Errorf("shares %v do not run from above to below one seventh, %.1f", shares, seventh)
	}
	var sum float64
	for i, share := range shares {
		if i > 0 && shares[i-1] < share {
			t.Errorf("shares %v do not follow the weights: engine-%d outweighs engine-%d", shares, i, i+1)
		}
		sum += share
	}
	if sum < 99 || sum > 101 {
		t.Errorf("the shares %v sum to %.1f, want about 100", shares, sum)
	}
}

// TestRaceShardFewerTestsThanShards checks the deal with two tests: each
// of the first two shards runs one, and the third fails for having none.
func TestRaceShardFewerTestsThanShards(t *testing.T) {
	raceShardNeedBash(t)
	const tests = "TestSyntheticTwo\nTestSyntheticOne\n"
	script := raceShardCopy(t, raceShardWeights)
	cases := []struct {
		shard string
		code  int
		call  string // the go test the shard runs; none when it fails
	}{
		{"engine-1", 0, "test -race -count=1 -timeout 40m -run ^(TestSyntheticOne)$ " + raceShardEngine},
		{"engine-2", 0, "test -race -count=1 -timeout 40m -run ^(TestSyntheticTwo)$ " + raceShardEngine},
		{"engine-3", 1, ""},
	}
	for _, c := range cases {
		got := raceShardRun(t, script, raceShardPackages, tests, false, c.shard)
		if got.code != c.code {
			t.Errorf("%s: got exit %d, want %d\n%s", c.shard, got.code, c.code, got.out)
			continue
		}
		if c.call == "" {
			if !strings.Contains(got.out, "shard "+c.shard+" has no tests") {
				t.Errorf("%s: got %q, want the message that the shard has no tests", c.shard, got.out)
			}
		} else if !slices.Contains(got.calls, c.call) {
			t.Errorf("%s: go ran as %q, want a call %q", c.shard, got.calls, c.call)
		}
	}
}

// TestRaceShardFailures checks that each way the script cannot run ends
// with a message and the right status, go test's own included.
func TestRaceShardFailures(t *testing.T) {
	raceShardNeedBash(t)
	cases := []struct {
		name  string
		table string // beside the copy; raceShardWeights when empty, none when "-"
		fail  bool
		shard string
		code  int
		want  string // part of the message
	}{
		{name: "unknown engine shard", shard: "engine-8", code: 1, want: "unknown shard engine-8"},
		{name: "unknown shard", shard: "core-2", code: 1, want: "unknown shard core-2"},
		{name: "malformed table line", table: raceShardWeights + "TestSyntheticTen ten\n", shard: "engine-1", code: 1, want: "not a test name and its seconds: TestSyntheticTen ten"},
		{name: "missing table", table: "-", shard: "engine-1", code: 1, want: "weights table not found"},
		{name: "go test fails", fail: true, shard: "engine-1", code: 7, want: "--- FAIL: a test"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			table := c.table
			if table == "" {
				table = raceShardWeights
			}
			if table == "-" {
				table = ""
			}
			got := raceShardRun(t, raceShardCopy(t, table), raceShardPackages, raceShardTests, c.fail, c.shard)
			if got.code != c.code || !strings.Contains(got.out, c.want) {
				t.Fatalf("got exit %d and %q, want exit %d and %q", got.code, got.out, c.code, c.want)
			}
		})
	}
}

// TestRaceShardRealTable checks that the real weights table loads: the
// script in place, with a list naming the table's first test, lists that
// test once.
func TestRaceShardRealTable(t *testing.T) {
	raceShardNeedBash(t)
	raw, err := os.ReadFile("../../scripts/race-shard.weights")
	if err != nil {
		t.Fatal(err)
	}
	first := ""
	for _, l := range strings.Split(string(raw), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			first, _, _ = strings.Cut(l, " ")
			break
		}
	}
	if first == "" {
		t.Fatal("scripts/race-shard.weights lists no test")
	}
	script, err := filepath.Abs(raceShardScript)
	if err != nil {
		t.Fatal(err)
	}
	got := raceShardRun(t, script, raceShardPackages, first+"\n", false, "--list")
	if got.code != 0 {
		t.Fatalf("the script failed: %d\n%s", got.code, got.out)
	}
	engine, _ := raceShardPlan(t, got.out)
	n := 0
	for _, tests := range engine {
		for _, name := range tests {
			if name != first {
				t.Errorf("--list lists %q, want only the table's first test %q", name, first)
			}
			n++
		}
	}
	if n != 1 {
		t.Errorf("--list lists %d engine tests, want %q once", n, first)
	}
}
