package mcp

import (
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestAskOutcomeLine: each outcome of an ask reads as one line naming the
// message and the project, and a limited foreman names its reset time
// when the engine knows it.
func TestAskOutcomeLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  engine.AskResult
		want string
	}{
		{"woken", engine.AskResult{EventID: 7, ProjectID: 2, Outcome: engine.WakeWoken},
			"message #7 sent to the foreman of project 2: it is waking up to act on it"},
		{"attached", engine.AskResult{EventID: 7, ProjectID: 2, Outcome: engine.WakeAttached, HoldID: 3},
			"message #7 queued for the foreman of project 2: a chat is attached (hold 3)"},
		{"duplicate", engine.AskResult{EventID: 7, ProjectID: 2, Outcome: engine.WakeDuplicate},
			"message #7 is the same message sent to the foreman of project 2 moments ago"},
		{"no foreman", engine.AskResult{EventID: 7, ProjectID: 2, Outcome: engine.WakeNoForeman},
			"message #7 queued for project 2, which has no foreman yet"},
		{"budget spent", engine.AskResult{EventID: 7, ProjectID: 2, Outcome: engine.WakeBudgetSpent},
			"message #7 queued for the foreman of project 2: today's wake budget is spent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AskOutcomeLine(tc.res); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("AskOutcomeLine = %q, want prefix %q", got, tc.want)
			}
		})
	}
}

// TestAskOutcomeLineNamesTheLimitReset: a limited foreman's line offers the
// wait when the engine knows the reset time, and otherwise says that the
// work does not resume by itself and names the command that frees it.
func TestAskOutcomeLineNamesTheLimitReset(t *testing.T) {
	known := AskOutcomeLine(engine.AskResult{EventID: 1, ProjectID: 4, Outcome: engine.WakeLimited, LimitedUntil: "14:00 UTC"})
	if want := " queued for the foreman of project 4: the foreman is limited until 14:00 UTC; wait, or switch it with `brigada project foreman`"; !strings.HasSuffix(known, want) {
		t.Errorf("known reset line = %q, want it to end with %q", known, want)
	}
	unknown := AskOutcomeLine(engine.AskResult{EventID: 1, ProjectID: 4, Outcome: engine.WakeLimited})
	for _, want := range []string{"the foreman is limited, reset time unknown", "does not resume by itself", "`brigada project foreman`"} {
		if !strings.Contains(unknown, want) {
			t.Errorf("unknown reset line = %q, want %q in it", unknown, want)
		}
	}
	if strings.Contains(unknown, "wait,") {
		t.Errorf("unknown reset line = %q offers a wait that never ends", unknown)
	}
}

// TestAskOutcomeLineNamesThePromptHold: a foreman held for its prompt's
// size says so and why, and the line promises no answer.
func TestAskOutcomeLineNamesThePromptHold(t *testing.T) {
	got := AskOutcomeLine(engine.AskResult{EventID: 1, ProjectID: 4, Outcome: engine.WakePromptTooBig, Held: "the prompt is too big; switch it"})
	if want := " queued for the foreman of project 4: the foreman is held, and the message does not resume by itself: the prompt is too big; switch it"; !strings.HasSuffix(got, want) {
		t.Errorf("held line = %q, want it to end with %q", got, want)
	}
}
