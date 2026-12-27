package claude

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestSourcedErrorPhrases pins one case per phrase from the Claude Code
// error reference (https://code.claude.com/docs/en/errors, read
// 2026-12-16), on both the broad table (the error result) and the strict
// table (plain stderr).
func TestSourcedErrorPhrases(t *testing.T) {
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	fixResetClock(t, at)
	const throttled = "2026-12-16T12:30:00Z"
	a := &Adapter{}
	for _, tc := range []struct {
		name, text string
		kind       adapter.ErrorKind
		until      string
	}{
		// "Your Console organization has run out of prepaid credits":
		// only adding credits brings the account back.
		{"credit balance is too low", "Credit balance is too low", adapter.ErrBalance, ""},
		{"credit balance too low", "Credit balance too low · Add funds: https://platform.claude.com/settings/billing", adapter.ErrBalance, ""},
		// The spend-limit and pooled-budget texts: "When one of your plan's
		// windows is what ran out, the message also says when that window
		// resets ... and access returns then without anyone raising the
		// limit", so a window reset also brings the account back.
		{"monthly spend limit", "You've hit your monthly spend limit · raise it at https://claude.ai/settings/usage", adapter.ErrLimit, ""},
		{"individual spend limit", "You've hit your individual spend limit · ask your admin for a higher limit", adapter.ErrLimit, ""},
		{"org monthly spend limit", "You've hit your org's monthly spend limit · visit https://claude.ai/admin-settings/usage to raise it", adapter.ErrLimit, ""},
		{"channel monthly spend limit", "You've hit your channel's monthly spend limit · an org owner or channel manager can raise it", adapter.ErrLimit, ""},
		{"individual usage limit", "You've hit your individual usage limit", adapter.ErrLimit, ""},
		{"team shared budget", "You've hit your team's shared budget · ask your admin to raise it", adapter.ErrLimit, ""},
		{"group budget", "This request exceeds your group's budget. Ask your organization's admins to raise it, or try again after it resets.", adapter.ErrLimit, ""},
		{"usage credits ran out", "Usage credits ran out before the response was finished.", adapter.ErrLimit, ""},
		// "The gateway blocks your requests until the operator raises the
		// cap, or until the cap resets if it's above $0."
		{"spend limit reached", "spend limit reached", adapter.ErrLimit, ""},
		{"spend limit reached with date", "spend limit reached · resets Dec 20", adapter.ErrLimit, "2026-12-20T00:00:00+03:00"},
		{"monthly spend limit with window reset", "You've hit your monthly spend limit · your session limit resets 6:40pm (Europe/Moscow)", adapter.ErrLimit, "2026-12-16T18:40:00+03:00"},
		// Shown after automatic retries are exhausted (the final error).
		{"server throttle", "API Error: Server is temporarily limiting requests (not your usage limit)", adapter.ErrLimit, throttled},
		{"request rejected 429", "API Error: Request rejected (429) · this may be a temporary capacity issue. If it persists, check https://status.claude.com.", adapter.ErrLimit, throttled},
		// "This is an entitlement check, not a quota exhaustion."
		{"1M context entitlement", "API Error: Usage credits required for 1M context · run /usage-credits to turn them on", adapter.ErrModel, ""},
		{"model now requires usage credits", "Claude stopped here because Fable 5.1 now requires usage credits.", adapter.ErrModel, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			verdict := `{"type":"result","subtype":"error_during_execution","is_error":true,"result":` + string(raw) + `}`
			for _, stream := range []struct {
				name, line string
				parse      func([]byte) (adapter.Event, bool)
			}{
				{"broad", verdict, a.ParseEvent},
				{"strict", tc.text, a.ParseErrEvent},
			} {
				ev, ok := stream.parse([]byte(stream.line))
				if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != tc.kind || ev.LimitUntil != tc.until {
					t.Errorf("%s: event = %+v, ok = %v; want kind %q, until %q", stream.name, ev, ok, tc.kind, tc.until)
				}
			}
		})
	}

	// "spend limit unavailable" is a precautionary block while the gateway
	// cannot read its spend records, not a spent balance or a quota window.
	raw, _ := json.Marshal("spend limit unavailable")
	if ev, ok := a.ParseEvent([]byte(`{"type":"result","is_error":true,"result":` + string(raw) + `}`)); !ok || ev.ErrorKind != adapter.ErrOther {
		t.Errorf("broad spend limit unavailable = %+v, %v; want other", ev, ok)
	}
	if ev, ok := a.ParseErrEvent([]byte("spend limit unavailable")); ok {
		t.Errorf("strict spend limit unavailable = %+v, %v; want no event", ev, ok)
	}
}

// TestRefusedSignInPhrases pins which sign-in failures break the agent: a
// refused login does, a refresh another process held back is retried, and
// a 5xx, limit or balance text keeps its kind after "Failed to
// authenticate".
func TestRefusedSignInPhrases(t *testing.T) {
	a := &Adapter{}
	for _, tc := range []struct {
		name, text string
		kind       adapter.ErrorKind
	}{
		{"session expired", "Failed to authenticate: OAuth session expired and could not be refreshed", adapter.ErrAuth},
		{"token revoked", "Failed to authenticate: OAuth token revoked. Please log in again or contact your administrator.", adapter.ErrAuth},
		{"401", "Failed to authenticate. API Error: 401 Invalid bearer token", adapter.ErrAuth},
		{"login time limit", "Failed to authenticate: this login reached its time limit", adapter.ErrAuth},
		{"refresh by another process", "Could not refresh your login because another Claude Code process is refreshing it (or exited mid-refresh) · Try again in a minute; if it keeps happening, close other Claude Code windows or sign in again with /login", adapter.ErrInfra},
		{"refresh by another process, -p", "Failed to refresh OAuth token: another Claude Code process is refreshing it or exited mid-refresh. This is usually transient; retry in a minute, and if it persists close other Claude Code processes or sign in again", adapter.ErrInfra},
		{"refresh lock held", "OAuth access token could not be refreshed: another Claude Code process is holding the refresh lock", adapter.ErrInfra},
		{"refresh lock after the prefix", "Failed to authenticate: OAuth access token could not be refreshed: another Claude Code process is holding the refresh lock", adapter.ErrInfra},
		{"5xx after the prefix", "Failed to authenticate. API Error: 500 Internal server error", adapter.ErrInfra},
		{"limit after the prefix", "Failed to authenticate. API Error: Request rejected (429)", adapter.ErrLimit},
		{"balance after the prefix", "Failed to authenticate: Credit balance is too low", adapter.ErrBalance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			verdict := `{"type":"result","subtype":"success","is_error":true,"result":` + string(raw) + `}`
			for _, stream := range []struct {
				name, line string
				parse      func([]byte) (adapter.Event, bool)
			}{
				{"result", verdict, a.ParseEvent},
				{"result on stderr", verdict, a.ParseErrEvent},
				{"stderr", tc.text, a.ParseErrEvent},
			} {
				ev, ok := stream.parse([]byte(stream.line))
				if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != tc.kind {
					t.Errorf("%s: event = %+v, ok %v; want error kind %q", stream.name, ev, ok, tc.kind)
				}
			}
		})
	}
}
