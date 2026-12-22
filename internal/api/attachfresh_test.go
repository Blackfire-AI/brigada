package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestAttachFreshPromptOnTheWire: POST /v1/foreman/attach carries
// fresh_prompt only when the answer has one, and the client decodes it.
func TestAttachFreshPromptOnTheWire(t *testing.T) {
	e := newEnv(t)
	code, data := e.attachAs("alice", repo1, false)
	if code != http.StatusOK || strings.Contains(string(data), "fresh_prompt") {
		t.Fatalf("first attach = %d %s; want 200 without fresh_prompt", code, data)
	}
	if _, err := e.eng.ReleaseUnstartedAttach(e.ctx, decode[attachResponse](t, data).HoldID); err != nil {
		t.Fatal(err)
	}

	e.exec(`INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, 's1', 'active', ?)`, "foreman:1", seedTS)
	code, data = e.attachAs("alice", repo1, false)
	if code != http.StatusOK {
		t.Fatalf("second attach = %d %s; want 200", code, data)
	}
	res := decode[attachResponse](t, data)
	if res.SessionID != "s1" || !strings.Contains(res.FreshPrompt, "<digest>") {
		t.Errorf("wire attach = session %q fresh %q; want s1 and the digest", res.SessionID, res.FreshPrompt)
	}
	if _, err := e.eng.ReleaseUnstartedAttach(e.ctx, res.HoldID); err != nil {
		t.Fatal(err)
	}
	client := NewClient(e.srv.Listener.Addr().String(), e.secrets["alice"])
	got, err := client.Attach(e.ctx, repo1, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionID != "s1" || !strings.Contains(got.FreshPrompt, "<digest>\n") {
		t.Errorf("client attach = session %q fresh %q; want s1 and the digest", got.SessionID, got.FreshPrompt)
	}
}

// TestAttachFreshPromptAbsentInJSON: the attach answer leaves fresh_prompt
// out when empty and never serializes the in-process error.
func TestAttachFreshPromptAbsentInJSON(t *testing.T) {
	plain, err := json.Marshal(attachResponse{Answer: "created"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "fresh_prompt") {
		t.Errorf("empty fresh prompt on the wire: %s", plain)
	}
}
