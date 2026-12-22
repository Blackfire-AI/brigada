package engine

import (
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// What reached the engine with the hold's token during a chat.
const (
	noRequest    = "none"
	onlyWhoami   = "whoami"
	otherRequest = "other"
)

func (c *genChat) request(hold int64, what string) {
	switch what {
	case onlyWhoami:
		c.eng.MarkHoldUsed(hold, true)
	case otherRequest:
		c.eng.MarkHoldUsed(hold, true)
		c.eng.MarkHoldUsed(hold, false)
		c.eng.MarkHoldUsed(hold, true) // a lower level never replaces it
	}
}

// restart puts a new engine over the same store: the signs are gone.
func (c *genChat) restart() { c.eng = New(c.st, c.eng.cfg) }

// checkForemanEnd releases a foreman's chat that has one waiting row and
// checks the answer, the rows, the session and the detach's never_ran.
func (c *genChat) checkForemanEnd(hold int64, end ChatEnd, returns, kept bool) {
	c.t.Helper()
	res := c.endChat(hold, "minted", end)
	want := Released{Answer: AnsOK, SessionKept: kept}
	session, consumed := "minted", int64(1)
	if returns {
		want.Returned, consumed = 1, 0
	}
	if kept {
		session = "before"
	}
	if res != want {
		c.t.Errorf("release = %+v, want %+v", res, want)
	}
	if got := c.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed'"); got != consumed {
		c.t.Errorf("consumed rows = %d, want %d", got, consumed)
	}
	if got := c.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed' OR attempts != 0"); got != consumed {
		c.t.Errorf("consumed or counted rows = %d, want %d", got, consumed)
	}
	if got := c.session(); got != session {
		c.t.Errorf("session = %q, want %q", got, session)
	}
	neverRan := c.int("SELECT COUNT(*) FROM events WHERE kind = 'foreman_detached' AND json_extract(payload, '$.never_ran')")
	if (neverRan == 1) != returns {
		c.t.Errorf("never_ran detaches = %d, want one exactly when the rows return (%t)", neverRan, returns)
	}
}

func waitingForemanChat(t *testing.T) (*genChat, int64) {
	c := foremanChat(t)
	c.setForemanSession("before")
	c.parkPending("which file?")
	return c, c.attach()
}

// TestChatEndByProof: what a release does with the waiting rows and the
// session, by the proof the client names.
func TestChatEndByProof(t *testing.T) {
	const s, quick, long = time.Second, 10 * time.Second, 2 * time.Minute
	clean := func(p adapter.ChatProof, ran time.Duration) ChatEnd { return ChatEnd{Ran: ran, Proof: p} }
	failed := func(p adapter.ChatProof, ran time.Duration) ChatEnd { return ChatEnd{Failed: true, Ran: ran, Proof: p} }
	const bridge, quickP, tool, none = adapter.ProofBridge, adapter.ProofQuick, adapter.ProofTool, adapter.ProofNone
	for _, tc := range []struct {
		name          string
		request       string
		end           ChatEnd
		returns, kept bool
	}{
		{"bridge, no request, 1 s", noRequest, clean(bridge, s), true, true},
		{"bridge, no request, long", noRequest, clean(bridge, long), true, true},
		{"bridge, whoami, 9999 ms", onlyWhoami, clean(bridge, quick-time.Millisecond), true, true},
		{"bridge, whoami, 10000 ms", onlyWhoami, clean(bridge, quick), false, false},
		{"bridge, another request", otherRequest, clean(bridge, s), false, false},
		{"bridge, error, no request, long", noRequest, failed(bridge, long), true, true},
		{"bridge, error, no request, short", noRequest, failed(bridge, s), true, true},
		{"bridge, error, whoami, long", onlyWhoami, failed(bridge, long), true, false},
		{"bridge, error, whoami, short", onlyWhoami, failed(bridge, s), true, true},
		{"bridge, error, another request", otherRequest, failed(bridge, s), false, false},
		{"quick, no request, 9999 ms", noRequest, clean(quickP, quick-time.Millisecond), true, true},
		{"quick, whoami, 9999 ms", onlyWhoami, clean(quickP, quick-time.Millisecond), true, true},
		{"quick, no request, 10000 ms", noRequest, clean(quickP, quick), false, false},
		{"quick, another request", otherRequest, clean(quickP, s), false, false},
		{"tool, no request, long", noRequest, clean(tool, long), true, false},
		{"tool, whoami, long", onlyWhoami, clean(tool, long), true, false},
		{"tool, another request", otherRequest, clean(tool, long), false, false},
		{"none, clean", otherRequest, clean(none, long), true, true},
		{"none, error, long", noRequest, failed(none, long), true, true},
		{"none, error, another request", otherRequest, failed(none, long), false, true},
		{"missing, clean", noRequest, clean("", s), false, false},
		{"unknown, clean", noRequest, clean("guess", s), false, false},
		{"unknown, error, long", noRequest, failed("guess", long), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, hold := waitingForemanChat(t)
			c.request(hold, tc.request)
			c.checkForemanEnd(hold, tc.end, tc.returns, tc.kept)
		})
	}
}

// TestBridgeChatEndAfterAnEngineRestart: a new engine knows no sign, so
// the rows return and only a short chat keeps the session. A second attach
// answered busy must not look like a hold this engine created.
func TestBridgeChatEndAfterAnEngineRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		whoami    bool
		busy      bool
		ran       time.Duration
		keptAfter bool
	}{
		{"long", false, false, 2 * time.Minute, false},
		{"short", false, false, 59 * time.Second, true},
		{"whoami before, long", true, false, 2 * time.Minute, false},
		{"whoami before, short", true, false, time.Second, true},
		{"a busy attach after, long", false, true, 2 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, hold := waitingForemanChat(t)
			if tc.whoami {
				c.request(hold, onlyWhoami)
			}
			c.restart()
			if tc.busy {
				if res := c.env.attach(false); res.Answer != AnsBusy || res.HoldID != hold {
					t.Fatalf("second attach = %+v, want busy with hold %d", res, hold)
				}
			}
			c.checkForemanEnd(hold, ChatEnd{Ran: tc.ran, Proof: adapter.ProofBridge}, true, tc.keptAfter)
		})
	}
}

// TestLateForemanReleaseByProof: a release after the expiry follows the
// same session rule.
func TestLateForemanReleaseByProof(t *testing.T) {
	for _, request := range []string{noRequest, otherRequest} {
		c := foremanChat(t)
		c.turn("before", 10)
		hold := c.attach()
		c.request(hold, request)
		c.expire(hold)
		res := c.endChat(hold, "minted", ChatEnd{Ran: 2 * time.Minute, Proof: adapter.ProofBridge})
		want, session := Released{Answer: AnsExpired}, "minted"
		if request == noRequest {
			want.SessionKept, session = true, "before"
		}
		if res != want || c.session() != session {
			t.Errorf("%s: release = %+v, session %q; want %+v, %q", request, res, c.session(), want, session)
		}
	}
}
