package codex

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestSourcedErrorPhrases pins one case per phrase from codex's protocol
// error definitions (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/protocol/src/error.rs,
// read 2026-12-16), on both the broad table (turn.failed) and the strict
// table (plain stderr).
func TestSourcedErrorPhrases(t *testing.T) {
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	oldNow, oldZone := now, localZone
	t.Cleanup(func() { now, localZone = oldNow, oldZone })
	now = func() time.Time { return at }
	localZone = time.UTC

	const throttled = "2026-12-16T12:30:00Z"
	a := &Adapter{}
	for _, tc := range []struct {
		name, text string
		kind       adapter.ErrorKind
		until      string
	}{
		// QuotaExceeded has RetryPolicy::Never and names no window: only a
		// plan or billing change brings the account back.
		{"quota exceeded", "Quota exceeded. Check your plan and billing details.", adapter.ErrBalance, ""},
		// APISpendLimitExceeded has RetryPolicy::Never and no reset window.
		{"api key spend limit", "Your API key has reached its spend limit.", adapter.ErrBalance, ""},
		{"api project spend limit", "Your API project has reached its spend limit.", adapter.ErrBalance, ""},
		{"api organization spend limit", "Your API organization has reached its spend limit.", adapter.ErrBalance, ""},
		// RetryLimit is a server-directed retry exhaustion on a 429.
		{"retry limit 429", "exceeded retry limit, last status: 429 Too Many Requests", adapter.ErrLimit, throttled},
		{"retry limit 429 with request id", "exceeded retry limit, last status: 429 Too Many Requests, request id: req-1", adapter.ErrLimit, throttled},
		// UsageLimitReachedError's workspace branches name no window reset
		// and the source does not rule one out.
		{"workspace owner out of credits", "Your workspace is out of credits. Add credits to continue.", adapter.ErrLimit, ""},
		{"workspace member out of credits", "Your workspace is out of credits. Ask your workspace owner to refill in order to continue.", adapter.ErrLimit, ""},
		{"workspace owner spend cap", "You hit your spend cap set in your workspace. Increase your spend cap to continue.", adapter.ErrLimit, ""},
		{"workspace member spend cap", "You hit your spend cap set by the owner of your workspace. Ask an owner to increase your spend cap to continue.", adapter.ErrLimit, ""},
		// UsageLimitReachedError writes U+2019 in "You’ve"; both spellings match.
		{"usage limit curly apostrophe", "You’ve hit your usage limit. or try again at Dec 20th, 2026 6:40 PM.", adapter.ErrLimit, "2026-12-20T18:40:00Z"},
		{"usage limit straight apostrophe", "You've hit your usage limit. Try again later.", adapter.ErrLimit, ""},
		// UsageNotIncluded is a plan entitlement, not a spent balance.
		{"chatgpt plan entitlement", "To use Codex with your ChatGPT plan, upgrade to Plus: https://chatgpt.com/explore/plus.", adapter.ErrModel, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			verdict := `{"type":"turn.failed","error":{"message":` + string(raw) + `}}`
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
}
