package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// farFail prints a failing test, then more noise than the kept tail holds.
const farFail = `printf -- '--- FAIL: TestLost (0.00s)\n    lost_test.go:9: the frobnicator was off\n'; ` +
	`i=0; while [ $i -lt 1500 ]; do echo "2026/01/01 noise noise noise noise noise noise $i"; i=$((i+1)); done; echo FAIL; exit 1`

// A failed check names the test whose line lies far above the kept tail.
func TestFailedCheckNamesTestAboveTheTail(t *testing.T) {
	res := runCheckIn(context.Background(), t.TempDir(), farFail, time.Minute, checkEnv())
	if len(res.Log) <= 60<<10 || strings.Contains(res.Output, "TestLost") {
		t.Fatalf("the output is %d bytes, want the failing line outside the tail", len(res.Log))
	}
	if !strings.Contains(res.JSON(), "TestLost") || !strings.Contains(res.JSON(), "frobnicator") {
		t.Errorf("the check result does not name the failing test: %.200s", res.JSON())
	}
}

// A passing check may print FAIL lines: it reports no failing test.
func TestPassingCheckNamesNoTest(t *testing.T) {
	res := runCheckIn(context.Background(), t.TempDir(), "echo '--- FAIL: TestExample'", time.Minute, checkEnv())
	if res.Failed() || res.Failures != nil {
		t.Errorf("result = %s", res.JSON())
	}
}

// withScope's recut loses a name from the tail but not from the result,
// and keeps the line naming a timed-out check's bound.
func TestScopeRecutKeepsNamesAndTimeoutLine(t *testing.T) {
	line := "--- FAIL: TestCut\n"
	out := line + strings.Repeat("n\n", (checkTailBytes-len(line))/2)
	check := noteTimeout(CheckResult{ExitCode: -1, TimedOut: true, Output: tailOf(out, checkTailBytes),
		Failures: engine.ExtractCheckFailures(out)}, time.Minute)
	got := withScope(CheckResult{Output: scopePassed}, check)
	if !strings.HasPrefix(got.Output, scopePassed+"timed out after 1m\n") || len(got.Output) > checkTailBytes {
		t.Errorf("output = %.120q (%d bytes)", got.Output, len(got.Output))
	}
	if strings.Contains(got.Output, "TestCut") || got.Failures == nil || got.Failures.Names[0] != "TestCut" {
		t.Errorf("result = %.200s", got.JSON())
	}
}
