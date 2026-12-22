package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestReleaseRoutesSayTheSessionWasNotStored: the release route answers
// session_not_stored after a change of harness under the chat, and leaves
// the field out when the id was stored; the client carries it.
func TestReleaseRoutesSayTheSessionWasNotStored(t *testing.T) {
	ctx := context.Background()
	const field = "session_not_stored"
	check := func(t *testing.T, e *env, path string, body map[string]any, want bool) {
		t.Helper()
		code, _, data := e.do(http.MethodPost, path, "alice", "", attachBody(body))
		if code != http.StatusOK || decode[answerBody](t, data).Answer != "ok" {
			t.Fatalf("release = %d %s, want ok", code, data)
		}
		if got := strings.Contains(string(data), `"`+field+`":true`); got != want || !want && strings.Contains(string(data), field) {
			t.Errorf("release answered %s; want %s %t, left out when false", data, field, want)
		}
	}

	t.Run("foreman", func(t *testing.T) {
		e := newEnv(t)
		c := e.roleClient("alice")
		attach := func() int64 {
			t.Helper()
			code, data := e.attachAs("alice", repo1, false)
			if code != http.StatusOK {
				t.Fatalf("attach = %d %s", code, data)
			}
			return decode[attachResponse](t, data).HoldID
		}
		choose := func(harness, model string) {
			t.Helper()
			if _, err := e.eng.SetProjectForeman(ctx, repo1, harness, model); err != nil {
				t.Fatal(err)
			}
		}
		check(t, e, "/v1/foreman/release", map[string]any{"hold_id": attach(), "session_id": "chat"}, false)
		hold := attach()
		choose("codex", "default")
		check(t, e, "/v1/foreman/release", map[string]any{"hold_id": hold, "session_id": "chat"}, true)
		hold = attach()
		choose("claude", "sonnet")
		if res, err := c.ReleaseAttach(ctx, hold, "chat", engine.ChatEnd{}); err != nil || res.Answer != engine.AnsOK || !res.NotStored {
			t.Errorf("client release = %+v, %v; want ok, not stored", res, err)
		}
	})
}
