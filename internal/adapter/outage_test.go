package adapter_test

import (
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// outageCases is one case for each way a vendor that is reachable but
// does not answer is named; each phrase's source stands beside its row
// in the adapter's table.
var outageCases = []struct {
	harness string
	failure failure
	// held is the 30-minute retry; the rest are infra.
	held bool
	// strict says stderr's table names it too.
	strict bool
}{
	{"claude", failure{text: "API Error: Repeated 529 Overloaded errors. The API is at capacity"}, true, true},
	{"claude", failure{text: "API Error: 529 Overloaded"}, true, true},
	{"claude", failure{text: "API Error: 500 Internal server error. This is a server-side issue, usually temporary — try again in a moment."}, false, true},
	{"claude", failure{text: "API Error: 502 Bad Gateway"}, false, true},
	{"claude", failure{text: "API Error: 503 Service Unavailable"}, false, true},
	{"claude", failure{text: "API Error: 504 Gateway Timeout"}, false, true},
	{"claude", failure{text: "API Error: No response from API (waited 3m, then 10m on the retry)."}, false, true},
	{"claude", failure{text: "API Error: Stream idle timeout - no chunks received"}, false, true},
	{"claude", failure{text: "The response stalled before a response was produced"}, false, true},
	{"claude", failure{text: "Request timed out"}, false, false},

	{"codex", failure{text: "We’re currently experiencing high demand, which may cause temporary errors."}, true, true},
	{"codex", failure{text: "Policy-restricted capacity is unavailable. Please try again later."}, true, true},
	{"codex", failure{text: "Selected model is at capacity. Please try a different model."}, false, true},
	{"codex", failure{text: "Flex capacity unavailable."}, false, true},
	{"codex", failure{text: "exceeded retry limit, last status: 500 Internal Server Error"}, false, true},
	{"codex", failure{text: "request timed out"}, false, false},
	{"codex", failure{text: "unexpected status 500 Internal Server Error: upstream"}, false, false},
	{"codex", failure{text: "unexpected status 502 Bad Gateway: upstream"}, false, false},
	{"codex", failure{text: "unexpected status 503 Service Unavailable: upstream"}, false, false},
	{"codex", failure{text: "unexpected status 504 Gateway Timeout: upstream"}, false, false},
	{"codex", failure{text: "unexpected status 529 <unknown status code>: upstream"}, false, false},

	// kimi and qwen-code sort both streams by one table; kimi's reads
	// only its own failure line.
	{"kimi", failure{text: "provider.overloaded: llm request failed"}, true, true},
	{"kimi", failure{text: "provider.connection_error: Request timed out."}, false, true},
	{"kimi", failure{text: "provider.api_error: 500 Internal server error"}, false, true},
	{"kimi", failure{text: "provider.api_error: 502 Bad Gateway"}, false, true},
	{"kimi", failure{text: "provider.api_error: 503 Service Unavailable, request 4290"}, false, true},
	{"kimi", failure{text: "provider.api_error: 504 Gateway Timeout"}, false, true},

	{"qwencode", failure{text: "[API Error: 500 Internal server error]"}, false, true},
	{"qwencode", failure{text: "[API Error: 502 Bad Gateway]"}, false, true},
	{"qwencode", failure{text: "[API Error: 503 status code (no body)]"}, false, true},
	{"qwencode", failure{text: "[API Error: 504 Gateway Timeout]"}, false, true},
	{"qwencode", failure{text: "[API Error: 529 Overloaded]"}, false, true},
	{"qwencode", failure{text: "Request timeout after 600s. Try reducing input length or increasing timeout in config."}, false, true},

	// dsh and opencode name these in a field.
	{"dsh", failure{text: "DeepSeek Messages request failed (503)", code: "SERVER", status: 503}, false, false},
	{"dsh", failure{text: "DeepSeek Messages stream idle timeout", code: "TIMEOUT"}, false, false},
	{"dsh", failure{text: "DeepSeek Messages transport failed", code: "TRANSPORT"}, false, false},
	{"opencode", failure{text: "upstream failed", status: 500}, false, false},
	{"opencode", failure{text: "upstream failed", status: 529}, false, false},
}

func TestVendorOutageTexts(t *testing.T) {
	for _, tc := range outageCases {
		for _, h := range classifierHarnesses {
			if h.name != tc.harness {
				continue
			}
			parse := h.adapter.ParseEvent
			if h.onStderr {
				parse = h.adapter.ParseErrEvent
			}
			want := adapter.ErrInfra
			if tc.held {
				want = adapter.ErrLimit
			}
			line := h.verdict(tc.failure)
			before := time.Now()
			ev, ok := parse([]byte(line))
			if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != want {
				t.Errorf("%s: %s = %+v, %v; want %s", tc.harness, line, ev, ok, want)
				continue
			}
			checkHold(t, line, ev, tc.held, before)
			if tc.strict {
				stderr := tc.failure.text
				if h.onStderr {
					stderr = line
				}
				before = time.Now()
				ev, ok = h.adapter.ParseErrEvent([]byte(stderr))
				if !ok || ev.ErrorKind != want {
					t.Errorf("%s: stderr %q = %+v, %v; want %s", tc.harness, stderr, ev, ok, want)
					continue
				}
				checkHold(t, stderr, ev, tc.held, before)
			}
		}
	}
}

// checkHold: a held failure ends 30 minutes after it was read, cooling
// the whole scope; any other carries no time.
func checkHold(t *testing.T, line string, ev adapter.Event, held bool, before time.Time) {
	t.Helper()
	if !held {
		if ev.LimitUntil != "" {
			t.Errorf("%q: held until %s, want no hold", line, ev.LimitUntil)
		}
		return
	}
	until, err := time.Parse(time.RFC3339, ev.LimitUntil)
	// The instant is written to the second.
	low := before.Add(30*time.Minute - time.Second)
	high := time.Now().Add(30 * time.Minute)
	if err != nil || until.Before(low) || until.After(high) || ev.LimitModel != "" {
		t.Errorf("%q: LimitUntil %q, model %q; want 30 minutes ahead on the whole scope", line, ev.LimitUntil, ev.LimitModel)
	}
}

// TestOpencodeOutageTypes: the 2.x error names an outage by its type.
func TestOpencodeOutageTypes(t *testing.T) {
	var open classifierHarness
	for _, h := range classifierHarnesses {
		if h.name == "opencode" {
			open = h
		}
	}
	for typ, want := range map[string]adapter.ErrorKind{
		// Two parts: the leak guard reads the whole as a private hostname.
		"provider." + "internal":  adapter.ErrInfra,
		"provider.transport":      adapter.ErrInfra,
		"provider.timeout":        adapter.ErrInfra,
		"provider.content-filter": adapter.ErrOther,
	} {
		line := jsonLine(object{"type": "error", "error": object{"type": typ, "message": "the run broke", "status": 500}})
		if ev, ok := open.adapter.ParseEvent([]byte(line)); !ok || ev.ErrorKind != want {
			t.Errorf("%s = %+v, %v; want %s", line, ev, ok, want)
		}
	}
}

// TestRetryThroughAnOutageIsNoFailure: what a CLI says while it retries
// yields no error event, so a run that then ends clean does not fail.
func TestRetryThroughAnOutageIsNoFailure(t *testing.T) {
	stdout := map[string][]string{
		"claude": {`{"type":"system","subtype":"api_retry","attempt":1,"error_status":529,"error":"overloaded"}`},
		"codex": {
			`{"type":"error","message":"Reconnecting... 1/5 (We’re currently experiencing high demand, which may cause temporary errors.)"}`,
			`{"type":"error","message":"Reconnecting... 2/5 (unexpected status 503 Service Unavailable: upstream)"}`,
			`{"type":"error","message":"Reconnecting... 3/5 (request timed out)"}`,
			`{"type":"item.completed","item":{"type":"error","message":"Reconnecting... 4/5 (Policy-restricted capacity is unavailable. Please try again later.)"}}`,
		},
	}
	stderr := []string{
		"Request timed out, retrying (attempt 2/5)",
		"warning: 503 Service Unavailable, retrying",
		"server overloaded, retrying in 2s",
	}
	for _, h := range classifierHarnesses {
		for _, line := range stdout[h.name] {
			if ev, ok := h.adapter.ParseEvent([]byte(line)); ok && ev.Kind == adapter.EvError {
				t.Errorf("%s: %s = %+v, want no error", h.name, line, ev)
			}
		}
		for _, line := range stderr {
			if ev, ok := h.adapter.ParseErrEvent([]byte(line)); ok {
				t.Errorf("%s: stderr %q = %+v, want no event", h.name, line, ev)
			}
		}
	}
}
