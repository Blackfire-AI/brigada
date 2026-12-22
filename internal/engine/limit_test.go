package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/notify"
)

// weeklyResetOnClock is the time claude's weekly limit message names —
// "resets Monday 12:00am (Europe/Moscow)", the next such instant — read
// on the engine's own clock, as claude's adapter reads it on the wall
// clock (internal/adapter/claude's TestSessionLimit pins that reading).
// The engine cannot import the adapter (the import cycle), so the hold
// tests carry the wording's time in directly.
func weeklyResetOnClock(t *testing.T, now time.Time) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatalf("load Europe/Moscow: %v", err)
	}
	local := now.In(loc)
	days := (int(time.Monday) - int(local.Weekday()) + 7) % 7
	at := time.Date(local.Year(), local.Month(), local.Day()+days, 0, 0, 0, 0, loc)
	if !at.After(now) && now.Sub(at) <= 15*time.Minute {
		return now.Add(2 * time.Minute)
	}
	if !at.After(now) {
		at = at.AddDate(0, 0, 7)
	}
	return at
}

// limitForeman parks a task, leases the foreman turn it woke and
// completes it with a limit error carrying until (RFC3339, "" for
// unknown) — the foreman hitting its subscription limit (§4.4).
func (e *env) limitForeman(until string) {
	e.t.Helper()
	e.park("which file?")
	g := e.leaseForeman()
	if ans := e.complete(g, Completion{Error: "foreman CLI failed (limit): you've hit your usage limit", ErrorKind: "limit", LimitUntil: until}); ans != AnsOK {
		e.t.Fatalf("complete the limited turn: %s", ans)
	}
}

func (e *env) limitedState() string {
	e.t.Helper()
	return e.str("SELECT foreman_limited FROM projects WHERE id = ?", e.project)
}

// TestForemanLimitHitMarksTheProject is §4.4: a limit-kind completion of
// the foreman's turn marks the project limited, appends the
// foreman_limited event, wakes nothing, and the user's notification
// lands through the delivery loop.
func TestForemanLimitHitMarksTheProject(t *testing.T) {
	e := newEnv(t)
	until := e.clock.Now().Add(2 * time.Hour)
	e.limitForeman(until.Format(time.RFC3339))

	if got, want := e.limitedState(), fmtTime(until); got != want {
		t.Errorf("limited state = %q, want %q", got, want)
	}
	if got := e.countEvents(evForemanLimited); got != 1 {
		t.Errorf("foreman_limited events = %d, want 1", got)
	}
	if got := e.foremanJobs(); got != 1 {
		t.Errorf("foreman turns = %d, want 1: a limited foreman is not woken again", got)
	}
	if got := e.inboxStates(); len(got) != 1 || !strings.HasPrefix(got[0], "pending:") {
		t.Errorf("inbox = %v, want the event pending", got)
	}

	fake := &notify.Fake{}
	if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
		t.Fatalf("flush notifications: %v", err)
	}
	var found bool
	for _, n := range fake.Notes() {
		if strings.Contains(n.Body, "foreman hit its limit") && strings.Contains(n.Body, fmtTime(until)) {
			found = true
		}
	}
	if !found {
		t.Errorf("notes %v, want one naming the foreman's limit and its reset", fake.Notes())
	}
}

// TestForemanBalanceMarksTheProjectLimited: a spent balance is a limit
// with no reset clock at all, so the foreman's turn lands in the
// unknown state, which waiting never clears (§4.4).
func TestForemanBalanceMarksTheProjectLimited(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	g := e.leaseForeman()
	if ans := e.complete(g, Completion{Error: "foreman CLI failed (balance): Insufficient Balance", ErrorKind: "balance"}); ans != AnsOK {
		t.Fatalf("complete the balance-failed turn: %s", ans)
	}
	if got := e.limitedState(); got != foremanLimitUnknown {
		t.Errorf("limited state = %q, want %q", got, foremanLimitUnknown)
	}
	if got := e.countEvents(evForemanLimited); got != 1 {
		t.Errorf("foreman_limited events = %d, want 1", got)
	}
}

// TestForemanBalanceWithAResetTimeKeepsIt: a spent balance whose error
// names a reset time ahead limits the project until then, and the
// foreman_limited event carries it.
func TestForemanBalanceWithAResetTimeKeepsIt(t *testing.T) {
	e := newEnv(t)
	until := e.clock.Now().Add(3 * time.Hour)
	e.park("which file?")
	g := e.leaseForeman()
	c := Completion{Error: "foreman CLI failed (balance): insufficient credits", ErrorKind: "balance", LimitUntil: until.Format(time.RFC3339)}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete the balance-failed turn: %s", ans)
	}
	if got, want := e.limitedState(), fmtTime(until); got != want {
		t.Errorf("limited state = %q, want %q", got, want)
	}
	if got := e.countEvents(evForemanLimited); got != 1 {
		t.Errorf("foreman_limited events = %d, want 1", got)
	}
	if got := e.str("SELECT payload FROM events WHERE kind = ?", evForemanLimited); !strings.Contains(got, fmtTime(until)) {
		t.Errorf("event payload %s does not carry %s", got, fmtTime(until))
	}
}

// TestForemanLimitUnknownUntil: a limit error with no usable reset time
// is limited(unknown), and the event carries no until.
func TestForemanLimitUnknownUntil(t *testing.T) {
	for name, until := range map[string]string{
		"empty":     "",
		"malformed": "tomorrow-ish",
		"passed":    time.Date(2026, 10, 12, 11, 0, 0, 0, time.UTC).Format(time.RFC3339),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.limitForeman(until)
			if got := e.limitedState(); got != foremanLimitUnknown {
				t.Errorf("limited state = %q, want %q", got, foremanLimitUnknown)
			}
			if got := e.str("SELECT payload FROM events WHERE kind = ?", evForemanLimited); strings.Contains(got, "until") {
				t.Errorf("event payload %s names an until, want none", got)
			}
			if got := e.foremanJobs(); got != 1 {
				t.Errorf("foreman turns = %d, want 1", got)
			}
		})
	}
}

// TestTaskJobLimitMarksNothing: only the foreman's key marks the
// project; a task worker's limit-kind completion is an ordinary failure.
func TestTaskJobLimitMarksNothing(t *testing.T) {
	e := newEnv(t)
	e.submit(e.work())
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("the work job was not leased")
	}
	e.complete(g, Completion{Error: "worker CLI failed (limit): quota", ErrorKind: "limit"})
	if got := e.limitedState(); got != "" {
		t.Errorf("limited state = %q, want none", got)
	}
	if got := e.countEvents(evForemanLimited); got != 0 {
		t.Errorf("foreman_limited events = %d, want 0", got)
	}
}

// TestLimitedWakeLeavesTheInboxAndExpiresLazily: wakeOutcomeTx returns
// limited and leaves the inbox pending; once until passes, the next wake
// clears it and goes through.
func TestLimitedWakeLeavesTheInboxAndExpiresLazily(t *testing.T) {
	e := newEnv(t)
	until := e.clock.Now().Add(time.Hour)
	e.limitForeman(until.Format(time.RFC3339))

	var out WakeOutcome
	wake := func() WakeOutcome {
		t.Helper()
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			var err error
			out, err = e.eng.wakeOutcomeTx(tx, e.project, e.clock.Now())
			return err
		}); err != nil {
			t.Fatalf("wake: %v", err)
		}
		return out
	}
	if got := wake(); got != WakeLimited {
		t.Fatalf("wake outcome = %s, want %s", got, WakeLimited)
	}
	if got := e.foremanJobs(); got != 1 {
		t.Errorf("foreman turns = %d, want 1", got)
	}

	e.clock.Advance(2 * time.Hour)
	if got := wake(); got != WakeWoken {
		t.Fatalf("wake outcome after the reset = %s, want %s", got, WakeWoken)
	}
	if got := e.limitedState(); got != "" {
		t.Errorf("limited state after the reset = %q, want it cleared", got)
	}
	if got := e.foremanJobs(); got != 2 {
		t.Errorf("foreman turns after the reset = %d, want 2", got)
	}
}

// inboxAttempts reads the highest attempt count in the project's inbox.
func (e *env) inboxAttempts() int64 {
	e.t.Helper()
	return e.int("SELECT COALESCE(MAX(attempts), 0) FROM foreman_inbox WHERE project_id = ?", e.project)
}

// wakeOutcome evaluates the project's wake at the fake clock's now.
func (e *env) wakeOutcome() WakeOutcome {
	e.t.Helper()
	var out WakeOutcome
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		var err error
		out, err = e.eng.wakeOutcomeTx(tx, e.project, e.clock.Now())
		return err
	}); err != nil {
		e.t.Fatalf("wake: %v", err)
	}
	return out
}

// TestForemanLimitsNeverStallTheWake is §4.4: a turn stopped by a usage
// limit or a spent balance returns its events with no attempt counted,
// so as many limits in a row as the stall takes failures leave the event
// deliverable — after each reset, or after the switch that releases a
// limit with no known reset.
func TestForemanLimitsNeverStallTheWake(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		reset      bool
	}{
		{"limit with a known reset", "limit", true},
		{"limit with no known reset", "limit", false},
		{"balance with a known reset", "balance", true},
		{"balance with no known reset", "balance", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.park("which file?")
			models := []string{"opus", "sonnet"}
			for i := 0; i < foremanWakeStallThreshold; i++ {
				g := e.leaseForeman()
				c := Completion{Error: "foreman CLI failed (" + tc.kind + ")", ErrorKind: tc.kind}
				if tc.reset {
					c.LimitUntil = e.clock.Now().Add(time.Hour).Format(time.RFC3339)
				}
				if ans := e.complete(g, c); ans != AnsOK {
					t.Fatalf("complete limited turn %d: %s", i+1, ans)
				}
				if got := e.inboxAttempts(); got != 0 {
					t.Errorf("attempts after limited turn %d = %d, want 0", i+1, got)
				}
				if got := e.wakeOutcome(); got != WakeLimited {
					t.Errorf("wake outcome after limited turn %d = %s, want %s", i+1, got, WakeLimited)
				}
				if tc.reset {
					e.clock.Advance(2 * time.Hour)
					if got := e.wakeOutcome(); got != WakeWoken {
						t.Errorf("wake outcome after reset %d = %s, want %s", i+1, got, WakeWoken)
					}
				} else if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "claude", models[i%2]); err != nil {
					t.Fatalf("switch the foreman: %v", err)
				}
				if got, want := e.foremanJobs(), int64(i+2); got != want {
					t.Fatalf("foreman turns after release %d = %d, want %d", i+1, got, want)
				}
				// A counted attempt would delay the next lease; none is
				// counted, so this moves nothing.
				e.clock.Advance(retryDelayFor(int(e.inboxAttempts())))
			}
			last := e.int("SELECT id FROM jobs WHERE kind = 'foreman' AND status = 'queued'")
			if got, want := e.inboxStates(), []string{fmt.Sprintf("delivered:%d", last)}; !equalStrings(got, want) {
				t.Errorf("inbox after the last release = %v, want %v", got, want)
			}
			if got := e.countEvents(evForemanLimited); got != foremanWakeStallThreshold {
				t.Errorf("foreman_limited events = %d, want %d", got, foremanWakeStallThreshold)
			}
			if got := e.countEvents(evForemanWakeStalled); got != 0 {
				t.Errorf("foreman_wake_stalled events = %d, want none", got)
			}
		})
	}
}

// TestForemanLimitKeepsTheAttemptsOfOrdinaryFailures: a limit neither
// adds to nor clears the attempts ordinary failures counted, so the
// third ordinary failure still stalls the wake (§4.2).
func TestForemanLimitKeepsTheAttemptsOfOrdinaryFailures(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	for i := 1; i <= 2; i++ {
		e.complete(e.leaseForeman(), Completion{Error: fmt.Sprintf("boom %d", i)})
		if got := e.inboxAttempts(); got != int64(i) {
			t.Fatalf("attempts after failure %d = %d, want %d", i, got, i)
		}
		e.clock.Advance(retryDelayFor(i))
	}
	e.complete(e.leaseForeman(), Completion{Error: "foreman CLI failed (limit)", ErrorKind: "limit",
		LimitUntil: e.clock.Now().Add(time.Hour).Format(time.RFC3339)})
	if got := e.inboxAttempts(); got != 2 {
		t.Errorf("attempts after the limit = %d, want 2", got)
	}

	e.clock.Advance(2 * time.Hour)
	if got := e.wakeOutcome(); got != WakeWoken {
		t.Fatalf("wake outcome after the reset = %s, want %s", got, WakeWoken)
	}
	e.clock.Advance(retryDelayFor(2))
	e.complete(e.leaseForeman(), Completion{Error: "boom 3"})
	if got := e.inboxAttempts(); got != 3 {
		t.Errorf("attempts after the third failure = %d, want 3", got)
	}
	if got := e.countEvents(evForemanWakeStalled); got != 1 {
		t.Errorf("foreman_wake_stalled events = %d, want 1", got)
	}
	if got := e.liveForeman(); got != 0 {
		t.Errorf("live foreman turns after the stall = %d, want none", got)
	}
}

// TestRecoverForemanWakesTakesTheLazyExpiry: the start-of-engine
// recovery skips a limited foreman and wakes one whose limit lapsed.
func TestRecoverForemanWakesTakesTheLazyExpiry(t *testing.T) {
	e := newEnv(t)
	e.limitForeman(e.clock.Now().Add(time.Hour).Format(time.RFC3339))
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if got := e.foremanJobs(); got != 1 {
		t.Fatalf("foreman turns while limited = %d, want 1", got)
	}
	e.clock.Advance(2 * time.Hour)
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		t.Fatalf("recover after the reset: %v", err)
	}
	if got := e.foremanJobs(); got != 2 {
		t.Errorf("foreman turns after the reset = %d, want 2", got)
	}
}

// TestAskNamesTheLimit: ask's result carries the limited outcome and the
// reset time, empty for unknown.
func TestAskNamesTheLimit(t *testing.T) {
	e := newEnv(t)
	until := e.clock.Now().Add(time.Hour)
	e.limitForeman(until.Format(time.RFC3339))
	res, err := e.eng.AskForeman(e.ctx, "", "status?", "cli")
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if res.Outcome != WakeLimited || res.LimitedUntil != fmtTime(until) {
		t.Errorf("ask = %+v, want limited until %s", res, fmtTime(until))
	}

	e.exec("UPDATE projects SET foreman_limited = ? WHERE id = ?", foremanLimitUnknown, e.project)
	res, err = e.eng.AskForeman(e.ctx, "", "status again?", "cli")
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if res.Outcome != WakeLimited || res.LimitedUntil != "" {
		t.Errorf("ask = %+v, want limited with no reset time", res)
	}
}

// TestStatusNeedsYouListsTheLimitedForeman: the limited project shows in
// the needs-you view with its reason, until it expires.
func TestStatusNeedsYouListsTheLimitedForeman(t *testing.T) {
	e := newEnv(t)
	e.limitForeman("")
	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var found bool
	for _, n := range st.NeedsYou {
		if n.Kind == "foreman" && n.ID == e.project && n.State == "limited" && strings.Contains(n.Reason, "reset time unknown") {
			found = true
		}
	}
	if !found {
		t.Errorf("needs you = %+v, want the limited foreman with its reason", st.NeedsYou)
	}
}

// TestSwitchingTheForemanClearsTheLimit: a model switch clears the
// limited state and wakes the held events; the session survives it.
func TestSwitchingTheModelClearsTheLimit(t *testing.T) {
	e := newEnv(t)
	e.limitForeman("")
	if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "claude", "opus"); err != nil {
		t.Fatalf("set foreman: %v", err)
	}
	if got := e.limitedState(); got != "" {
		t.Errorf("limited state after a model switch = %q, want cleared", got)
	}
	if got := e.foremanJobs(); got != 2 {
		t.Errorf("foreman turns after the switch = %d, want 2: the held events wake", got)
	}
}

// TestSameForemanSettingKeepsTheLimit: re-stating the same harness and
// model is no switch.
func TestSameForemanSettingKeepsTheLimit(t *testing.T) {
	e := newEnv(t)
	e.limitForeman("")
	if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "claude", "sonnet"); err != nil {
		t.Fatalf("set foreman: %v", err)
	}
	if got := e.limitedState(); got != foremanLimitUnknown {
		t.Errorf("limited state = %q, want it kept", got)
	}
}

// TestHarnessSwitchNeverResumesTheOldSession: the foreman key's session
// id belongs to the old harness's CLI; after a harness switch the next
// turn starts fresh, while a model switch on the same harness resumes.
func TestHarnessSwitchNeverResumesTheOldSession(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	g := e.leaseForeman()
	e.complete(g, Completion{Result: "judged", SessionID: "claude-sess-1"})

	if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "claude", "opus"); err != nil {
		t.Fatalf("switch the model: %v", err)
	}
	e.park("again?")
	g = e.leaseForeman()
	if g.ResumeSessionID != "claude-sess-1" {
		t.Fatalf("resume after a model switch = %q, want the session kept", g.ResumeSessionID)
	}
	e.complete(g, Completion{Result: "judged", SessionID: "claude-sess-2"})

	if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "fake", "scripted"); err != nil {
		t.Fatalf("switch the harness: %v", err)
	}
	e.park("a third?")
	g = e.leaseForeman() // the helper offers the project's current pair: fake/scripted
	if g.ResumeSessionID != "" {
		t.Errorf("resume after a harness switch = %q, want a fresh session", g.ResumeSessionID)
	}
}

// TestForemanWeeklyLimitHeldUntilReset: a foreman turn at claude's
// weekly limit — the errors page's "resets Monday 12:00am" wording, its
// time read on the engine's clock — is held until that reset, and the
// hold ends by itself once the time passes: no switch, no performer
// change.
func TestForemanWeeklyLimitHeldUntilReset(t *testing.T) {
	e := newEnv(t)
	at := weeklyResetOnClock(t, e.clock.Now())
	e.limitForeman(at.Format(time.RFC3339))
	if got, want := e.limitedState(), fmtTime(at); got != want {
		t.Errorf("limited state = %q, want the reset %q", got, want)
	}
	if got := e.countEvents(evForemanLimited); got != 1 {
		t.Errorf("foreman_limited events = %d, want 1", got)
	}
	if got := e.wakeOutcome(); got != WakeLimited {
		t.Fatalf("wake under the hold = %s, want %s", got, WakeLimited)
	}
	e.clock.Advance(at.Sub(e.clock.Now()) + time.Hour)
	if got := e.wakeOutcome(); got != WakeWoken {
		t.Fatalf("wake after the reset = %s, want %s", got, WakeWoken)
	}
	if got := e.limitedState(); got != "" {
		t.Errorf("limited state after the reset = %q, want it cleared", got)
	}
	if got := e.foremanJobs(); got != 2 {
		t.Errorf("foreman turns after the reset = %d, want 2", got)
	}
}

// TestForemanThrottleHeldThirtyMinutes: a foreman turn at either of the
// errors page's server-side throttle wordings — "Server is temporarily
// limiting requests" and "Request rejected (429)" — is held thirty
// minutes, the LimitUntil claude's adapter gives those texts (pinned in
// internal/adapter/claude's TestThrottleLimit).
func TestForemanThrottleHeldThirtyMinutes(t *testing.T) {
	for _, name := range []string{"temporarily limiting", "rejected 429"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			at := e.clock.Now().Add(30 * time.Minute)
			e.limitForeman(at.Format(time.RFC3339))
			if got, want := e.limitedState(), fmtTime(at); got != want {
				t.Errorf("limited state = %q, want %q", got, want)
			}
			if got := e.wakeOutcome(); got != WakeLimited {
				t.Fatalf("wake under the hold = %s, want %s", got, WakeLimited)
			}
			e.clock.Advance(31 * time.Minute)
			if got := e.wakeOutcome(); got != WakeWoken {
				t.Fatalf("wake thirty minutes on = %s, want %s", got, WakeWoken)
			}
		})
	}
}

// TestForemanLimitNineDaysAheadCappedAtEight: a reset time further out
// than eight days is a suspicious parse, and the foreman's hold is
// capped there as the account's cooling is.
func TestForemanLimitNineDaysAheadCappedAtEight(t *testing.T) {
	e := newEnv(t)
	e.limitForeman(e.clock.Now().Add(9 * 24 * time.Hour).Format(time.RFC3339))
	want := fmtTime(e.clock.Now().Add(8 * 24 * time.Hour))
	if got := e.limitedState(); got != want {
		t.Errorf("limited state = %q, want now+8d = %q", got, want)
	}
	if got := e.str("SELECT payload FROM events WHERE kind = ?", evForemanLimited); !strings.Contains(got, want) {
		t.Errorf("event payload %s does not carry the capped %s", got, want)
	}
}

// kimiFiveHourText is kimi's five-hour window message: the two
// sentences its CLI prints behind the provider's code and status, and
// its session file records, for a limit that names no clock.
const kimiFiveHourText = "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."

// kimiFiveHourMessage is the message whole, as the capture holds it.
const kimiFiveHourMessage = kimiFiveHourText + " To continue now, purchase extra usage or upgrade"

const (
	// kimiFiveHourPrinted is the line kimi's CLI prints for it.
	kimiFiveHourPrinted = "error: failed to run prompt: provider.auth_error: 403 " + kimiFiveHourMessage
	// kimiFiveHourRecorded is the text the runner hands over when the
	// CLI named no cause and the adapter read the error from the session
	// file: the generic line, then the recorded error's name, its
	// status and the message.
	kimiFiveHourRecorded = "error: failed to run prompt: Prompt turn ended with reason: failed: APIStatusError 403: " + kimiFiveHourMessage
	// kimiForemanModel is the model the tests put the fixture's foreman
	// on kimi with.
	kimiForemanModel = "kimi-code/k3"
)

// kimiFiveHourPrintedLine is the printed line through kimi's adapter and
// the reset its event supplies: none, for the message names no clock.
func kimiFiveHourPrintedLine(t *testing.T, e *env) (string, string) {
	t.Helper()
	ev, until := kimiLimit(t, e, "provider.auth_error: 403 "+kimiFiveHourMessage)
	if ev.Text != kimiFiveHourPrinted {
		t.Errorf("the adapter's text = %q, want the captured line %q", ev.Text, kimiFiveHourPrinted)
	}
	return ev.Text, until
}

// kimiFiveHourLines are the message as the runner hands a kimi CLI
// failure to the engine: the printed line, and the session file's text.
var kimiFiveHourLines = []struct {
	name string
	line func(t *testing.T, e *env) (line, until string)
}{
	{"printed", kimiFiveHourPrintedLine},
	{"session file", func(*testing.T, *env) (string, string) { return kimiFiveHourRecorded, "" }},
}

// kimiForeman parks the fixture's event with the project's row naming
// kimi as its foreman, so the turn the park wakes is recorded on kimi,
// and leases that turn. The row is written directly, where setForeman
// goes through SetProjectForeman: the engine refuses kimi as a foreman
// harness (adapter.ResumeCapableHarnesses), so a store that names it is
// the one way a foreman turn is recorded on kimi.
func (e *env) kimiForeman() *LeaseGrant {
	e.t.Helper()
	e.exec("UPDATE projects SET foreman_harness = 'kimi', foreman_model = ? WHERE id = ?", kimiForemanModel, e.project)
	e.park("which file?")
	g := e.leaseForeman()
	if on := e.str("SELECT harness FROM jobs WHERE id = ?", g.JobID); on != "kimi" {
		e.t.Fatalf("the turn is recorded on %q, want kimi", on)
	}
	return g
}

// kimiLimitCompletion is the completion of a foreman turn whose kimi CLI
// failed with line: a limit whose reset is until, "" for none.
func kimiLimitCompletion(line, until string) Completion {
	return Completion{Error: "foreman CLI failed (limit): " + line, ErrorKind: "limit", LimitUntil: until}
}

// newestLimitPayload is the payload of the project's newest
// foreman_limited event.
func (e *env) newestLimitPayload() string {
	e.t.Helper()
	return e.str("SELECT payload FROM events WHERE kind = ? AND project_id = ? ORDER BY id DESC LIMIT 1", evForemanLimited, e.project)
}

// TestKimiFiveHourWindowHoldsTheForemanForTheCooling: a foreman turn on
// kimi that ends at the five-hour window message names no clock, so the
// foreman is held for the limit cooling, as a known reset holds it
// (§4.4), and the resume round wakes it once that has passed: no
// switch, no new inbox row, one turn.
func TestKimiFiveHourWindowHoldsTheForemanForTheCooling(t *testing.T) {
	for _, tc := range kimiFiveHourLines {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			line, until := tc.line(t, e)
			e.completeOK(e.kimiForeman(), kimiLimitCompletion(line, until))

			end := e.clock.Now().Add(defaultLimitCooling)
			if got, want := e.limitedState(), fmtTime(end); got != want {
				t.Errorf("limited state = %q, want the cooling's end %q", got, want)
			}
			if got := e.newestLimitPayload(); !strings.Contains(got, `"until":"`+fmtTime(end)+`"`) {
				t.Errorf("event payload %s does not carry %s", got, fmtTime(end))
			}
			e.sweepQuietly("under the hold", 3)
			e.eng.resumeForemen(e.ctx)
			if got := e.foremanJobs(); got != 1 {
				t.Fatalf("foreman turns under the hold = %d, want 1", got)
			}
			if got := e.inboxStates(); len(got) != 1 || !strings.HasPrefix(got[0], "pending:") {
				t.Errorf("inbox under the hold = %v, want the one event pending", got)
			}

			e.advanceTo(end.Add(-time.Second))
			e.eng.resumeForemen(e.ctx)
			if got := e.foremanJobs(); got != 1 {
				t.Fatalf("foreman turns a second before the cooling ends = %d, want 1", got)
			}
			e.sweepQuietly("a second before the end", 1)
			if got := e.foremanJobs(); got != 1 {
				t.Fatalf("foreman turns a second before the cooling ends = %d, want 1", got)
			}

			e.mustSweep()
			e.wantCarried("once the cooling has passed", 2)
			if on := e.str("SELECT harness FROM jobs WHERE kind = 'foreman' AND status = 'queued'"); on != "kimi" {
				t.Errorf("the resumed turn is recorded on %q, want kimi", on)
			}
			e.sweepQuietly("after the turn was queued", 3)
			e.eng.resumeForemen(e.ctx)
			if got := e.foremanJobs(); got != 2 {
				t.Errorf("foreman turns after a second resume round = %d, want 2", got)
			}
		})
	}
}

// TestKimiFiveHourWindowHoldsTheResumedForemanAgain: the turn the end of
// the cooling woke meets the same limit, and the foreman is held again
// for the cooling from that turn: two turns until it passes, three
// after.
func TestKimiFiveHourWindowHoldsTheResumedForemanAgain(t *testing.T) {
	e := newEnv(t)
	line, until := kimiFiveHourPrintedLine(t, e)
	e.completeOK(e.kimiForeman(), kimiLimitCompletion(line, until))
	e.advanceTo(e.clock.Now().Add(defaultLimitCooling))
	e.mustSweep()
	e.wantCarried("at the end of the first cooling", 2)

	e.completeOK(e.leaseForeman(), kimiLimitCompletion(line, until))
	end := e.clock.Now().Add(defaultLimitCooling)
	if got, want := e.limitedState(), fmtTime(end); got != want {
		t.Errorf("limited state = %q, want the cooling's end %q", got, want)
	}
	if got := e.newestLimitPayload(); !strings.Contains(got, `"until":"`+fmtTime(end)+`"`) {
		t.Errorf("event payload %s does not carry %s", got, fmtTime(end))
	}
	if got := e.countEvents(evForemanLimited); got != 2 {
		t.Errorf("foreman_limited events = %d, want 2", got)
	}
	e.sweepQuietly("under the second hold", 2)
	e.eng.resumeForemen(e.ctx)
	if got := e.foremanJobs(); got != 2 {
		t.Fatalf("foreman turns under the second hold = %d, want 2", got)
	}

	e.advanceTo(end.Add(-time.Second))
	e.eng.resumeForemen(e.ctx)
	if got := e.foremanJobs(); got != 2 {
		t.Fatalf("foreman turns a second before the second cooling ends = %d, want 2", got)
	}
	e.sweepQuietly("a second before the second end", 1)
	if got := e.foremanJobs(); got != 2 {
		t.Fatalf("foreman turns a second before the second cooling ends = %d, want 2", got)
	}

	e.mustSweep()
	e.wantCarried("at the end of the second cooling", 3)
	e.sweepQuietly("after the turn was queued", 3)
}

// TestKimiFiveHourWindowFollowsTheLimitCooling: the hold lasts the
// configured LimitCooling, and so does the cooling of a worker's agent
// at the same message — thirty minutes by default, five when set.
func TestKimiFiveHourWindowFollowsTheLimitCooling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cooling time.Duration
	}{
		{"thirty minutes by default", 0},
		{"five minutes configured", 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := defaultLimitCooling
			if tc.cooling > 0 {
				want = tc.cooling
			}
			cfg := func(c *Config) { c.LimitCooling = tc.cooling }

			e := newEnvCfg(t, cfg)
			line, until := kimiFiveHourPrintedLine(t, e)
			e.completeOK(e.kimiForeman(), kimiLimitCompletion(line, until))
			if got, end := e.limitedState(), fmtTime(e.clock.Now().Add(want)); got != end {
				t.Errorf("foreman hold = %q, want %q", got, end)
			}

			// A worker's agent at the same message cools as long.
			e = newEnvCfg(t, cfg)
			ev, until := kimiLimit(t, e, "provider.auth_error: 403 "+kimiFiveHourMessage)
			a := e.addAgent(e.runner1, "kimi", kimiForemanModel, "kimi")
			e.runPinned(e.runner1, "kimi", Completion{Error: "worker CLI failed (limit): " + ev.Text,
				ErrorKind: string(ev.ErrorKind), LimitUntil: until})
			if _, _, cool := e.agentState(a); cool != fmtTime(e.clock.Now().Add(want)) {
				t.Errorf("worker cooling = %q, want %q", cool, fmtTime(e.clock.Now().Add(want)))
			}
		})
	}
}

// TestKimiForemanLimitKeepsItsOtherCases: only the five-hour window
// message with no reset at all is timed by the cooling. Every other
// completion of a foreman on kimi holds as it did — one with no usable
// reset still waits for the switch — and a worker's holds nothing. The
// cooling is set to five minutes, so a case that must keep another time,
// the throttle's thirty, cannot pass on the cooling's.
func TestKimiForemanLimitKeepsItsOtherCases(t *testing.T) {
	ahead := func(d time.Duration) func(*env, Completion) string {
		return func(e *env, _ Completion) string { return fmtTime(e.clock.Now().Add(d)) }
	}
	unknown := func(*env, Completion) string { return foremanLimitUnknown }
	none := func(*env, Completion) string { return "" }
	theReset := func(_ *env, c Completion) string {
		at, err := time.Parse(time.RFC3339, c.LimitUntil)
		if err != nil {
			return "no parseable reset in " + c.LimitUntil
		}
		return fmtTime(at)
	}
	const onKimi, onClaude, aWorker = "kimi", "claude", "worker"
	for _, tc := range []struct {
		name     string
		on       string
		complete func(e *env) Completion
		want     func(e *env, c Completion) string // the limited state wanted; "" for none
		about    time.Duration                     // the adapter's own window, which the hold must lie at
	}{
		{name: "a future reset", on: onKimi, complete: func(e *env) Completion {
			return Completion{Error: "foreman CLI failed (limit): " + kimiFiveHourPrinted, ErrorKind: "limit",
				LimitUntil: e.clock.Now().Add(2 * time.Hour).Format(time.RFC3339)}
		}, want: ahead(2 * time.Hour)},
		{name: "a malformed reset", on: onKimi, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (limit): " + kimiFiveHourPrinted, ErrorKind: "limit", LimitUntil: "tomorrow-ish"}
		}, want: unknown},
		{name: "a passed reset", on: onKimi, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (limit): " + kimiFiveHourPrinted, ErrorKind: "limit",
				LimitUntil: time.Date(2026, 10, 12, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)}
		}, want: unknown},
		{name: "the shorter sentence", on: onKimi, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (limit): error: failed to run prompt: provider.auth_error: 403 You've reached your 5-hour usage limit.",
				ErrorKind: "limit"}
		}, want: unknown},
		{name: "a throttle before the sentences", on: onKimi, complete: func(e *env) Completion {
			ev, until := kimiLimit(e.t, e, "provider.rate_limit: "+kimiFiveHourMessage)
			return Completion{Error: "foreman CLI failed (limit): " + ev.Text, ErrorKind: string(ev.ErrorKind), LimitUntil: until}
		}, want: theReset, about: 30 * time.Minute},
		{name: "a spent quota read from the session file", on: onKimi, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (limit): error: failed to run prompt: Prompt turn ended with reason: failed: " +
				"APIProviderQuotaExhaustedError 429: exhausted", ErrorKind: "limit"}
		}, want: unknown},
		{name: "a spent balance", on: onKimi, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (balance): " + kimiFiveHourPrinted, ErrorKind: "balance"}
		}, want: unknown},
		{name: "the fixture's claude foreman", on: onClaude, complete: func(*env) Completion {
			return Completion{Error: "foreman CLI failed (limit): " + kimiFiveHourPrinted, ErrorKind: "limit"}
		}, want: unknown},
		{name: "a worker on kimi", on: aWorker, complete: func(*env) Completion {
			return Completion{Error: "worker CLI failed (limit): " + kimiFiveHourPrinted, ErrorKind: "limit"}
		}, want: none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) { c.LimitCooling = 5 * time.Minute })
			c := tc.complete(e)
			if tc.on == aWorker {
				e.addAgent(e.runner1, "kimi", kimiForemanModel, "kimi")
				e.runPinned(e.runner1, "kimi", c)
			} else if tc.on == onKimi {
				e.completeOK(e.kimiForeman(), c)
			} else {
				e.park("which file?")
				e.completeOK(e.leaseForeman(), c)
			}
			want := tc.want(e, c)
			if got := e.limitedState(); got != want {
				t.Errorf("limited state = %q, want %q", got, want)
			}
			switch want {
			case "":
				if got := e.countEvents(evForemanLimited); got != 0 {
					t.Errorf("foreman_limited events = %d, want none", got)
				}
			case foremanLimitUnknown:
				if got := e.newestLimitPayload(); strings.Contains(got, "until") {
					t.Errorf("event payload %s names an until, want none", got)
				}
				// The unknown state never ends by time (§4.4).
				e.clock.Advance(10 * 24 * time.Hour)
				e.sweepQuietly("ten days on", 3)
				if got := e.foremanJobs(); got != 1 {
					t.Errorf("foreman turns ten days on = %d, want 1", got)
				}
			default:
				if got := e.newestLimitPayload(); !strings.Contains(got, `"until":"`+want+`"`) {
					t.Errorf("event payload %s does not carry %s", got, want)
				}
			}
			if tc.about > 0 {
				wantAhead(t, e, e.limitedState(), tc.about)
			}
		})
	}
}

// TestKimiFiveHourWindowIsWordedAsAKnownReset: while the hold stands,
// status names its end and so does the notification — the words of a
// known reset's, not the unknown state's.
func TestKimiFiveHourWindowIsWordedAsAKnownReset(t *testing.T) {
	e := newEnv(t)
	line, until := kimiFiveHourPrintedLine(t, e)
	e.completeOK(e.kimiForeman(), kimiLimitCompletion(line, until))
	end := fmtTime(e.clock.Now().Add(defaultLimitCooling))

	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var found bool
	for _, n := range st.NeedsYou {
		if n.Kind == "foreman" && n.ID == e.project && n.State == "limited" {
			found = true
			if n.Reason != "limited until "+end {
				t.Errorf("needs-you entry = %q, want %q", n.Reason, "limited until "+end)
			}
		}
	}
	if !found {
		t.Errorf("needs you = %+v, want the limited foreman", st.NeedsYou)
	}

	fake := &notify.Fake{}
	if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
		t.Fatalf("flush notifications: %v", err)
	}
	var noted bool
	for _, n := range fake.Notes() {
		if strings.Contains(n.Body, "reset time unknown") {
			t.Errorf("note %q says the reset time is unknown", n.Body)
		}
		noted = noted || strings.Contains(n.Body, "the foreman hit its limit (until "+end+")")
	}
	if !noted {
		t.Errorf("notes %v, want one naming the limit and its end %s", fake.Notes(), end)
	}
}
