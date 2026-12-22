package tools

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// staleMarker is what the golden test reports when the checked-in notices
// differ from the regenerated ones. That is a real failure, never a skip.
const staleMarker = "is stale"

// sandboxMarkers are what the generator prints when it cannot start or
// resolve its modules: no network, no module cache, no proxy. They say
// nothing about the notices, so the test skips on them outside CI.
var sandboxMarkers = []string{
	"dial tcp",
	"no such host",
	"network is unreachable",
	"connection refused",
	"i/o timeout",
	"GOPROXY",
	"module lookup disabled",
	"proxy.golang.org",
	"go list -m -json all",
	"cannot find module",
	"operation not permitted",
	"permission denied",
}

// TestThirdPartyNoticesFresh runs the nested licences module's whole
// test set, so the root-module checks catch a THIRD_PARTY_NOTICES.md
// gone stale against go.mod and run the generator's unit tests too: a
// nested module is invisible to the root ./... patterns, and nothing
// else in CI would run its tests.
//
// The generator needs the go tool, the module cache and network. When it
// cannot get them the test skips, except under CI=true, where it fails so
// that CI never passes without checking the notices. A failing unit test
// is never a skip, whatever else the output says.
func TestThirdPartyNoticesFresh(t *testing.T) {
	cmd := exec.Command("go", "test", "-count=1", ".")
	cmd.Dir = "licenses"
	out, err := cmd.CombinedOutput()
	if err == nil {
		return
	}
	if os.Getenv("CI") == "true" || !cannotRunGenerator(err, out) {
		t.Fatalf("third-party notices are stale or the generator failed: %v\n%s", err, out)
	}
	t.Skipf("third-party notices not checked: the generator cannot run here (go tool, module cache or network unavailable): %v", err)
}

// cannotRunGenerator reports whether the failure comes from the generator
// being unable to start or resolve its modules, rather than from the
// notices being stale, a licence being refused or a unit test failing.
func cannotRunGenerator(err error, out []byte) bool {
	if strings.Contains(string(out), staleMarker) {
		return false
	}
	// A failing test other than the golden one is a real failure even
	// when its log also carries a sandbox marker; the golden test's own
	// sandbox failure still skips below.
	for _, line := range strings.Split(string(out), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "--- FAIL: ")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, " ")
		if base, _, _ := strings.Cut(name, "/"); base != "TestThirdPartyNoticesGolden" {
			return false
		}
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	for _, m := range sandboxMarkers {
		if strings.Contains(string(out), m) {
			return true
		}
	}
	return false
}

func TestCannotRunGenerator(t *testing.T) {
	exitErr := errors.New("exit status 1")
	for _, c := range []struct {
		name string
		err  error
		out  string
		want bool
	}{
		{
			"golden sandbox failure skips",
			exitErr,
			"--- FAIL: TestThirdPartyNoticesGolden (0.00s)\n    main_test.go:30: dial tcp: lookup proxy.golang.org: no such host\n",
			true,
		},
		{
			"unit-test failure with a sandbox marker fails",
			exitErr,
			"--- FAIL: TestToolchainEntry (0.00s)\n    main_test.go:56: dial tcp: lookup proxy.golang.org: no such host\n",
			false,
		},
		{
			"unit-test failure beside a golden sandbox failure fails",
			exitErr,
			"--- FAIL: TestThirdPartyNoticesGolden (0.00s)\n    main_test.go:30: dial tcp: no such host\n--- FAIL: TestMPLSourceLine (0.00s)\n",
			false,
		},
		{
			"unit-test failure without markers fails",
			exitErr,
			"--- FAIL: TestToolchainLicenceRefused (0.00s)\n",
			false,
		},
		{
			"stale notices fail",
			exitErr,
			"--- FAIL: TestThirdPartyNoticesGolden (0.00s)\n    main_test.go:43: THIRD_PARTY_NOTICES.md is stale\n",
			false,
		},
		{
			"module resolution failure skips",
			exitErr,
			"go: downloading github.com/google/go-licenses v1.6.0\ndial tcp: lookup proxy.golang.org: no such host\n",
			true,
		},
		{
			"missing go tool skips",
			exec.ErrNotFound,
			"",
			true,
		},
		{
			"unexplained failure fails",
			exitErr,
			"FAIL\n",
			false,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := cannotRunGenerator(c.err, []byte(c.out)); got != c.want {
				t.Errorf("cannotRunGenerator = %v, want %v", got, c.want)
			}
		})
	}
}
