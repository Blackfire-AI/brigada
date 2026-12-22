package engine

import (
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
)

// A kimi monthly limit names no reset: both models of the account cool to
// the cap, and a reset lifts it one model at a time. A 5-hour limit keeps
// the default.
func TestKimiLimitCooling(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		want          time.Duration
	}{
		{"monthly", "You've reached your monthly usage limit for this billing cycle.", limitResetCap},
		{"5-hour", "You've reached your 5-hour usage limit. Upgrade your monthly plan.", defaultLimitCooling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			a1 := e.addAgent(e.runner1, "kimi", "kimi-code/k3", "kimi")
			a2 := e.addAgent(e.runner2, "kimi", "kimi-code/k3.1-pro", "kimi")
			e.exec("UPDATE agents SET quota_scope = 'kimi' WHERE id IN (?, ?)", a1, a2)

			ev, until := kimiLimit(t, e, tc.message)
			e.runPinned(e.runner1, "kimi", Completion{Error: ev.Text, ErrorKind: string(ev.ErrorKind), LimitUntil: until})

			for _, id := range []int64{a1, a2} {
				health, _, cool := e.agentState(id)
				if health != "ready" {
					t.Errorf("agent %d = %s, want ready", id, health)
				}
				wantAhead(t, e, cool, tc.want)
			}
			for i, model := range []string{"kimi-code/k3", "kimi-code/k3.1-pro"} {
				if _, err := e.eng.ResetAgents(e.ctx, "kimi", model); err != nil {
					t.Fatal(err)
				}
				if _, _, cool := e.agentState([]int64{a1, a2}[i]); cool != "" {
					t.Errorf("%s still cooling until %q after its reset", model, cool)
				}
			}
		})
	}
}

// kimiLimit is the error event kimi's adapter makes of a printed limit
// message, and its reset time on the engine's clock: the adapter counts
// from the wall clock, so the distance is carried over.
func kimiLimit(t *testing.T, e *env, message string) (adapter.Event, string) {
	t.Helper()
	ev, ok := (&kimi.Adapter{}).ParseErrEvent([]byte("error: failed to run prompt: " + message))
	if !ok || ev.ErrorKind != adapter.ErrLimit {
		t.Fatalf("event = %+v, %v; want a limit", ev, ok)
	}
	until := ""
	if at, err := time.Parse(time.RFC3339, ev.LimitUntil); err == nil {
		until = e.clock.Now().Add(time.Until(at)).Format(time.RFC3339)
	}
	return ev, until
}

// wantAhead checks that the stored time lies d ahead of the engine's
// clock. It may fall short by what passed between the adapter reading the
// wall clock and the test carrying the time over, so an hour is allowed.
func wantAhead(t *testing.T, e *env, stored string, d time.Duration) {
	t.Helper()
	at, err := parseTime(stored)
	if err != nil {
		t.Fatalf("stored time %q: %v", stored, err)
	}
	if got := at.Sub(e.clock.Now()); got > d || got < d-time.Hour {
		t.Errorf("held for %s, want %s", got, d)
	}
}

const kimiMonthly = "You've reached your monthly usage limit for this billing cycle."

// A foreman turn at kimi's monthly limit is held for eight days, the
// same bound as the account's cooling.
func TestKimiMonthlyLimitHoldsTheForemanEightDays(t *testing.T) {
	e := newEnv(t)
	_, until := kimiLimit(t, e, kimiMonthly)
	e.limitForeman(until)
	wantAhead(t, e, e.limitedState(), 8*24*time.Hour)
}
