package kimi

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

var (
	throttledUntil = runStart.Add(30 * time.Minute).Format(time.RFC3339)
	monthlyUntil   = runStart.Add(8 * 24 * time.Hour).Format(time.RFC3339)
)

const namedReset = "2026-12-16T18:00:00Z"

// printed is the event of a failure line that gives message.
func printed(message string) adapter.Event {
	ev, _ := errorFromText("error: failed to run prompt: " + message)
	return ev
}

// recorded is the event of a session file whose failed turn holds these
// fields; an empty code is left out.
func recorded(t *testing.T, code, name string, status int, message string) adapter.Event {
	t.Helper()
	h := newKimiHome(t)
	line := failedTurn(runStart.Add(time.Second), name, status, message)
	field := ""
	if code != "" {
		field = `"code":"` + code + `",`
	}
	h.session("session_a", h.work, strings.Replace(line, `"code":"provider.api_error",`, field, 1))
	ev, err := explain(t, h.run(""))
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func wantEvent(t *testing.T, what string, ev adapter.Event, kind adapter.ErrorKind, until string) {
	t.Helper()
	if ev.ErrorKind != kind || ev.LimitUntil != until {
		t.Errorf("%s: %s until %q, want %s until %q", what, ev.ErrorKind, ev.LimitUntil, kind, until)
	}
}

// A throttle that names no reset lasts half an hour.
func TestThrottleWithoutATimeIsHeldForever(t *testing.T) {
	fixNow(t, runStart)
	for _, message := range []string{"provider.rate_limit", "429 rate limit exceeded", "429", "too many requests"} {
		wantEvent(t, "printed "+message, printed(message), adapter.ErrLimit, throttledUntil)
		for _, status := range []int{0, 429} {
			wantEvent(t, "recorded "+message, recorded(t, "", "APIError", status, message), adapter.ErrLimit, throttledUntil)
		}
	}
}

// The rest of what a throttle's time gives way to, printed and recorded,
// with and without a status of 429.
func TestThrottleGivesWayToTheTextsOwnTime(t *testing.T) {
	fixNow(t, runStart)
	for _, tc := range []struct{ message, until string }{
		// A named reset.
		{"429 rate limit exceeded, resets at " + namedReset, namedReset},
		{"provider.rate_limit: resets at " + namedReset, namedReset},
		{"too many requests, resets at " + namedReset, namedReset},
		// The monthly text.
		{quotaText, monthlyUntil},
		{"429 " + quotaText, monthlyUntil},
		{"provider.rate_limit: " + quotaText, monthlyUntil},
		// A window without the code.
		{"You've reached your 5-hour usage limit.", ""},
		{"429: You've reached your 5-hour usage limit.", ""},
		{"rate limit: your 5 hour window is used up", ""},
		{"429 quota exceeded", ""},
		{"too many requests until the reset window", ""},
		// A window with the code.
		{"provider.rate_limit: You've reached your 5-hour usage limit.", throttledUntil},
	} {
		wantEvent(t, "printed "+tc.message, printed(tc.message), adapter.ErrLimit, tc.until)
		for _, status := range []int{0, 429} {
			wantEvent(t, fmt.Sprintf("recorded %d %s", status, tc.message),
				recorded(t, "", "APIError", status, tc.message), adapter.ErrLimit, tc.until)
		}
	}
}

// What only the session file says: the error's name, status and code.
func TestThrottleReadFromTheSessionsFields(t *testing.T) {
	fixNow(t, runStart)
	const code, busy = "provider.rate_limit", "The engine is currently overloaded, please try again later"
	const window = "You've reached your 5-hour usage limit."
	for _, c := range []string{"", code} {
		ev := recorded(t, c, quotaErrorName, 429, "exhausted")
		wantEvent(t, "spent quota, code "+c, ev, adapter.ErrLimit, "")
	}
	for _, message := range []string{"model not found", "unauthorized: please log in", `Session "ses_gone" not found.`} {
		wantEvent(t, message, recorded(t, "", "APIStatusError", 429, message), adapter.ErrLimit, throttledUntil)
	}
	for _, tc := range []struct{ message, until string }{
		{busy, throttledUntil},
		{window, throttledUntil},
		{busy + ", resets at " + namedReset, namedReset},
		{quotaText, monthlyUntil},
		{"model not found", throttledUntil},
	} {
		ev := recorded(t, code, "APIError", 0, tc.message)
		wantEvent(t, "code: "+tc.message, ev, adapter.ErrLimit, tc.until)
		if strings.Contains(ev.Text, code) {
			t.Errorf("the code left the session file: %s", ev.Text)
		}
	}
	// Another code, or another shape of one, changes nothing.
	for _, c := range []string{"", "provider.api_error", "provider.rate_limit_x"} {
		wantEvent(t, "code "+c, recorded(t, c, "APIError", 0, busy), adapter.ErrOther, "")
	}
	h := newKimiHome(t)
	line := failedTurn(runStart.Add(time.Second), "APIError", 429, window)
	h.session("session_a", h.work, strings.Replace(line, `"provider.api_error"`, "7", 1))
	ev, err := explain(t, h.run(""))
	if err != nil {
		t.Fatal(err)
	}
	wantEvent(t, "a numeric code", ev, adapter.ErrLimit, "")
}

// A status code counts only as a number of its own, at any place it
// stands.
func TestStatusCodeInsideAnotherWord(t *testing.T) {
	fixNow(t, runStart)
	for _, code := range []struct {
		digits, phrase string
		kind           adapter.ErrorKind
		until          string
	}{
		{"429", "Too Many Requests", adapter.ErrLimit, throttledUntil},
		{"401", "Invalid token", adapter.ErrAuth, ""},
	} {
		sorts := func(form string, kind adapter.ErrorKind, until string) {
			t.Helper()
			message := strings.ReplaceAll(form, "N", code.digits)
			wantEvent(t, "printed "+message, printed(message), kind, until)
			wantEvent(t, "recorded "+message, recorded(t, "", "APIError", 0, message), kind, until)
		}
		for _, form := range []string{
			"N " + code.phrase, "status N", "status N.", "status N. retry", "(N)", "N: slow", "failed.N",
			"req_1Nab: N " + code.phrase,
		} {
			sorts(form, code.kind, code.until)
		}
		for _, form := range []string{
			"req_1Nab", "id 7f-N-aa", "took 1.Ns", "took .N", "N.5 tokens", "x_N", "N_x", "a N9",
		} {
			sorts(form, adapter.ErrOther, "")
		}
	}
	// The status session.go puts in front of the message.
	wantEvent(t, "status 401", recorded(t, "", "APIStatusError", 401, "Invalid token"), adapter.ErrAuth, "")
	wantEvent(t, "status 429", recorded(t, "", "APIStatusError", 429, "slow down"), adapter.ErrLimit, throttledUntil)
}
