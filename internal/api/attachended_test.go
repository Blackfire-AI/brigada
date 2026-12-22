package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestReleaseRoutesKnowWhetherTheHoldWasUsed: a request with the hold's
// own token other than whoami is the sign that the chat's model worked;
// the release route applies it to a failed chat and answers what was
// kept. A release without the new fields behaves as before.
func TestReleaseRoutesKnowWhetherTheHoldWasUsed(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		for _, tc := range []struct{ name, call, want string }{
			{"tool call", "/v1/status", `{"answer":"ok"}`},
			{"whoami only", "/v1/whoami", `{"answer":"ok","returned":1,"session_kept":true}`},
			{"no call", "", `{"answer":"ok","returned":1,"session_kept":true}`},
			{"an older client", "old", `{"answer":"ok"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newEnv(t)
				e.parkNeedsHelp("which file?")
				code, data := e.attachAs("alice", repo1, true)
				if code != http.StatusOK {
					t.Fatalf("attach = %d %s", code, data)
				}
				res := decode[attachResponse](t, data)
				body := map[string]any{"hold_id": res.HoldID, "session_id": "chat", "failed": true, "ran_ms": 5}
				switch tc.call {
				case "":
				case "old":
					delete(body, "failed")
					delete(body, "ran_ms")
				default:
					if code, data := e.withToken(res.ForemanToken, http.MethodGet, tc.call); code != http.StatusOK {
						t.Fatalf("%s = %d %s", tc.call, code, data)
					}
				}
				code, _, data = e.do(http.MethodPost, "/v1/foreman/release", "alice", "", attachBody(body))
				if got := strings.TrimSpace(string(data)); code != http.StatusOK || got != tc.want {
					t.Errorf("release answered %d %s, want %s", code, got, tc.want)
				}
			})
		}
	})
}

// TestReleaseRoutesCarryTheChatProof: the release route takes the proof
// and applies it to what reached the hold's token.
func TestReleaseRoutesCarryTheChatProof(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, call    string
		returns, kept bool
	}{
		{"no request", "", true, true},
		{"whoami only", "/v1/whoami", false, false},
		{"another request", "/v1/status", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			c := e.roleClient("alice")
			call := func(token string) {
				t.Helper()
				if tc.call == "" {
					return
				}
				if code, data := e.withToken(token, http.MethodGet, tc.call); code != http.StatusOK {
					t.Fatalf("%s = %d %s", tc.call, code, data)
				}
			}
			// Long enough that whoami alone counts as the chat.
			end := engine.ChatEnd{Ran: 2 * time.Minute, Proof: adapter.ProofBridge}

			e.parkNeedsHelp("which file?")
			code, data := e.attachAs("alice", repo1, true)
			if code != http.StatusOK {
				t.Fatalf("attach = %d %s", code, data)
			}
			held := decode[attachResponse](t, data)
			call(held.ForemanToken)
			want := engine.Released{Answer: engine.AnsOK, SessionKept: tc.kept}
			if tc.returns {
				want.Returned = 1
			}
			if got, err := c.ReleaseAttach(ctx, held.HoldID, "chat", end); err != nil || got != want {
				t.Errorf("foreman release = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}
