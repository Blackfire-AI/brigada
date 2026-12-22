package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestReleaseAttachSaysTheConversationIsNotContinued: the client prints
// one line when the engine withheld the chat's session id, live or late,
// and nothing when it was stored — or when an older engine says nothing.
func TestReleaseAttachSaysTheConversationIsNotContinued(t *testing.T) {
	const line = "brigada: this chat's conversation is not continued: the session was started over while the chat was open (a change of harness, or a rotation)\n"
	for _, tc := range []struct {
		ans       engine.Answer
		notStored bool
		want      string
	}{
		{engine.AnsOK, true, line},
		{engine.AnsExpired, true, line},
		{engine.AnsOK, false, ""},
		{engine.AnsExpired, false, ""},
	} {
		var stderr bytes.Buffer
		releaseAttach(context.Background(), attachSession{holdID: 7, release: func(_ context.Context, hold int64, sid string, _ engine.ChatEnd) (engine.Released, error) {
			if hold != 7 || sid != "chat" {
				t.Errorf("released hold %d with %q, want 7 with chat", hold, sid)
			}
			return engine.Released{Answer: tc.ans, NotStored: tc.notStored}, nil
		}}, "chat", engine.ChatEnd{}, nil, &stderr)
		if stderr.String() != tc.want {
			t.Errorf("%s, not stored %t: stderr = %q, want %q", tc.ans, tc.notStored, stderr.String(), tc.want)
		}
	}
}
