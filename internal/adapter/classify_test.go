package adapter_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/adapter/dsh"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/adapter/qwencode"
)

func TestPhraseEvent(t *testing.T) {
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	const named, throttled = "2026-12-16T18:00:00Z", "2026-12-16T12:30:00Z"
	table := []adapter.ErrorPhrase{
		{Kind: adapter.ErrResumeFailed, Phrase: "session gone"},
		{Kind: adapter.ErrLimit, Phrase: "throttled", RetryAfter: 30 * time.Minute},
		{Kind: adapter.ErrLimit, Phrase: "limit"},
		{Kind: adapter.ErrAuth, Phrase: "key"},
	}
	reads := func(string, time.Time) string { return named }
	readsNone := func(string, time.Time) string { return "" }
	for _, tc := range []struct {
		text  string
		reset adapter.ResetReader
		kind  adapter.ErrorKind // empty: not an event
		until string
	}{
		{"Session GONE, limit, key", reads, adapter.ErrResumeFailed, ""},
		{"limit on this key", reads, adapter.ErrLimit, named},
		{"limit", readsNone, adapter.ErrLimit, ""},
		{"limit", nil, adapter.ErrLimit, ""},
		{"throttled, limit", reads, adapter.ErrLimit, named},
		{"throttled, limit", readsNone, adapter.ErrLimit, throttled},
		{"throttled", nil, adapter.ErrLimit, throttled},
		{"key", reads, adapter.ErrAuth, ""},
		{"model not found, limit", reads, adapter.ErrModel, ""},
		{"connection refused", reads, adapter.ErrInfra, ""},
		{"key, connection refused", reads, adapter.ErrAuth, ""},
		{"all is well", reads, "", ""},
	} {
		ev, ok := adapter.PhraseEvent(table, tc.text, at, tc.reset)
		want := adapter.Event{}
		if tc.kind != "" {
			want = adapter.Event{Kind: adapter.EvError, ErrorKind: tc.kind, Text: tc.text, LimitUntil: tc.until}
		}
		if ok != (tc.kind != "") || ev != want {
			t.Errorf("PhraseEvent(%q) = %+v, %v; want %+v", tc.text, ev, ok, want)
		}
		wantKind := tc.kind
		if wantKind == "" {
			wantKind = adapter.ErrOther
		}
		if got := adapter.PhraseKind(table, tc.text); got != wantKind {
			t.Errorf("PhraseKind(%q) = %q, want %q", tc.text, got, wantKind)
		}
	}
}

// failure is one failure as a provider states it.
type failure struct {
	text string
	// status is the HTTP status, for a CLI that prints it in a field of
	// its own; 0 when the provider gave none.
	status int
	// code is the CLI's own name for the failure, for one that prints it
	// in a field: dsh's code, opencode's error name.
	code string
}

// classifierHarness is one adapter under the shared cases, with the shape
// its CLI gives a failure.
type classifierHarness struct {
	name    string
	adapter adapter.Adapter
	// verdict is the line in which the CLI reports that the run failed.
	verdict func(failure) string
	// onStderr says the verdict is printed on stderr, not stdout.
	onStderr bool
}

func jsonLine(v any) string {
	line, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(line)
}

type object = map[string]any

var classifierHarnesses = []classifierHarness{
	{name: "claude", adapter: &claude.Adapter{}, verdict: func(f failure) string {
		return jsonLine(object{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": f.text})
	}},
	{name: "codex", adapter: &codex.Adapter{}, verdict: func(f failure) string {
		return jsonLine(object{"type": "turn.failed", "error": object{"message": f.text}})
	}},
	{name: "qwencode", adapter: &qwencode.Adapter{}, verdict: func(f failure) string {
		return jsonLine(object{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []string{f.text}})
	}},
	{name: "kimi", adapter: &kimi.Adapter{}, onStderr: true, verdict: func(f failure) string {
		return "error: failed to run prompt: " + f.text
	}},
	{name: "dsh", adapter: &dsh.Adapter{}, verdict: func(f failure) string {
		return jsonLine(object{"type": "status", "phase": "turn_end",
			"reason": object{"kind": "error", "error": object{"message": f.text, "code": f.code, "status": f.status}}})
	}},
	{name: "opencode", adapter: &opencode.Adapter{}, verdict: func(f failure) string {
		name := f.code
		if name == "" {
			name = "APIError"
		}
		return jsonLine(object{"type": "error", "error": object{"name": name, "data": object{"message": f.text, "statusCode": f.status}}})
	}},
}

// answer is what one adapter makes of a case when that is not the common
// answer, or when its CLI states the failure in other words.
type answer struct {
	// own replaces the case's failure with the CLI's own wording.
	own *failure
	// kind is the adapter's answer; empty means the common one.
	kind adapter.ErrorKind
	// until says the answer carries a time the limit ends.
	until bool
	// why is the reason for the difference; every answer gives one.
	why string
}

const (
	noStatusRow = "its table has no row for a bare status code, and the text names nothing else"
	noMoneyRow  = "its table has no row for an account out of money"
)

// kimiThrottle is why kimi's answer to a throttle carries a time.
const kimiThrottle = "its throttle rows last a short fixed time when the text names no reset"

// classifierCases run against every adapter. An adapter without an entry
// in differs gives the common answer, with no reset time. An answer whose
// reason says "gap" is what the adapter does, not what it should do.
var classifierCases = []struct {
	name    string
	failure failure
	want    adapter.ErrorKind
	differs map[string]answer
}{
	{
		name:    "rate limit",
		failure: failure{text: "Rate limit reached for requests"},
		want:    adapter.ErrLimit,
		differs: map[string]answer{
			"kimi": {until: true, why: kimiThrottle},
		},
	},
	{
		name:    "429",
		failure: failure{text: "unexpected status 429 Too Many Requests", status: 429},
		want:    adapter.ErrLimit,
		differs: map[string]answer{
			"claude": {kind: adapter.ErrOther, why: "gap: its only 429 row is the CLI's own wording, the case below"},
			"codex":  {kind: adapter.ErrOther, why: "gap: " + noStatusRow},
			"kimi":   {until: true, why: kimiThrottle},
		},
	},
	{
		name:    "429 in claude's words",
		failure: failure{text: "API Error: Request rejected (429)", status: 429},
		want:    adapter.ErrLimit,
		differs: map[string]answer{
			"claude":   {until: true, why: "the row is a throttle's, which lasts a short fixed time"},
			"codex":    {kind: adapter.ErrOther, why: "another CLI's wording, and " + noStatusRow},
			"qwencode": {kind: adapter.ErrOther, why: "another CLI's wording, and " + noStatusRow},
			"kimi":     {until: true, why: kimiThrottle},
		},
	},
	{
		name:    "spent balance",
		failure: failure{text: "HTTP 402: Insufficient Balance", status: 402},
		want:    adapter.ErrBalance,
		differs: map[string]answer{
			"claude": {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
			"codex":  {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
			"kimi":   {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
		},
	},
	{
		name:    "spent balance without a status",
		failure: failure{text: "Insufficient Balance"},
		want:    adapter.ErrBalance,
		differs: map[string]answer{
			"claude":   {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
			"codex":    {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
			"kimi":     {kind: adapter.ErrOther, why: "gap: " + noMoneyRow},
			"qwencode": {kind: adapter.ErrOther, why: "its provider says insufficient credits, under an HTTP 402 its text carries"},
		},
	},
	{
		name:    "login refused",
		failure: failure{text: "401 Unauthorized: invalid API key", status: 401},
		want:    adapter.ErrAuth,
	},
	{
		name:    "not logged in",
		failure: failure{text: "Not logged in"},
		want:    adapter.ErrAuth,
		differs: map[string]answer{
			"codex": {kind: adapter.ErrOther, why: "gap: its broad table looks for \"log in\", which the bare text lacks; its strict table has the row"},
			"kimi": {own: &failure{text: "provider managed:kimi-code has no credential configured"},
				why: "the CLI's own wording; its table has no row for the common one"},
			"dsh": {own: &failure{text: "no API key for provider route", code: "MISSING_CREDENTIAL"},
				why: "the CLI names a missing login by its code; its table has no login row"},
			"opencode": {own: &failure{text: "No credentials configured", code: "ProviderAuthError"},
				why: "the CLI names a missing login by the error's name"},
		},
	},
	{
		name:    "resume",
		failure: failure{text: "Session not found: ses_gone"},
		want:    adapter.ErrResumeFailed,
		differs: map[string]answer{
			"kimi": {own: &failure{text: `Session "ses_gone" not found.`}, why: "the CLI's own wording, and the only one its row matches"},
			"dsh":  {kind: adapter.ErrOther, why: "gap: its table has no resume row"},
			"opencode": {own: &failure{text: "Expected a string starting with \"ses\"\n  at [\"sessionID\"]"},
				why: "the CLI's own wording, for an id that is not of its form"},
		},
	},
	{
		name:    "model refused",
		failure: failure{text: "The model `example-model` does not exist or you do not have access to it", status: 400},
		want:    adapter.ErrModel,
	},
	{
		name:    "network",
		failure: failure{text: "connect tcp 192.0.2.10:443: connection refused"},
		want:    adapter.ErrInfra,
	},
	{
		name:    "kimi's monthly limit",
		failure: failure{text: "You've reached your monthly usage limit for this billing cycle"},
		want:    adapter.ErrLimit,
		differs: map[string]answer{
			"kimi": {until: true, why: "a monthly limit that names no reset is held for a fixed time"},
			"dsh":  {kind: adapter.ErrOther, why: "gap: its table has no usage-limit row"},
		},
	},
	{
		name:    "retry note as the verdict",
		failure: failure{text: "Rate limited, retrying in 2s"},
		want:    adapter.ErrLimit,
		differs: map[string]answer{
			"qwencode": {kind: adapter.ErrOther, why: "one strict table sorts its verdict and its stderr, so a bare \"rate limit\" has no row"},
			"kimi":     {until: true, why: kimiThrottle},
		},
	},
}

// TestSharedClassifierCases gives every adapter the same failures, each in
// its CLI's own verdict line.
func TestSharedClassifierCases(t *testing.T) {
	for _, tc := range classifierCases {
		known := map[string]bool{}
		for _, h := range classifierHarnesses {
			known[h.name] = true
			t.Run(tc.name+"/"+h.name, func(t *testing.T) {
				f, want := tc.failure, tc.want
				diff, differs := tc.differs[h.name]
				if differs && diff.why == "" {
					t.Error("the difference gives no reason")
				}
				if diff.own != nil {
					f = *diff.own
				}
				if diff.kind != "" {
					want = diff.kind
				}
				parse := h.adapter.ParseEvent
				if h.onStderr {
					parse = h.adapter.ParseErrEvent
				}
				line := h.verdict(f)
				ev, ok := parse([]byte(line))
				if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != want || (ev.LimitUntil != "") != diff.until {
					t.Errorf("%s = %+v, %v; want %s, with a reset time: %v", line, ev, ok, want, diff.until)
				}
			})
		}
		for name := range tc.differs {
			if !known[name] {
				t.Errorf("%s: an answer for %s, which no adapter here is", tc.name, name)
			}
		}
	}
}

// TestStderrIsStricterThanTheVerdict: loose words in stderr prose fail no
// run, whatever the same words mean in the CLI's verdict.
func TestStderrIsStricterThanTheVerdict(t *testing.T) {
	for _, h := range classifierHarnesses {
		for _, line := range []string{
			"Rate limited, retrying in 2s (attempt 2/5)",
			"Warning: MCP server example: 401, requires authorization",
		} {
			if ev, ok := h.adapter.ParseErrEvent([]byte(line)); ok {
				t.Errorf("%s: stderr %q = %+v, want no event", h.name, line, ev)
			}
		}
	}
	// What the strict tables do name is an event there too.
	for _, tc := range []struct {
		name, line string
		want       adapter.ErrorKind
	}{
		{"claude", "Usage limit reached", adapter.ErrLimit},
		{"codex", "Usage limit reached", adapter.ErrLimit},
		{"codex", "Not logged in", adapter.ErrAuth},
		{"qwencode", "Usage limit reached", adapter.ErrLimit},
	} {
		for _, h := range classifierHarnesses {
			if h.name != tc.name {
				continue
			}
			if ev, ok := h.adapter.ParseErrEvent([]byte(tc.line)); !ok || ev.ErrorKind != tc.want {
				t.Errorf("%s: stderr %q = %+v, %v; want %s", tc.name, tc.line, ev, ok, tc.want)
			}
		}
	}
}
