package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachStartsFreshWhenOpencodeLostTheSession: a 2.x would open an
// empty session under the id, so the attach asks first and, told that the
// session is gone, starts a new chat.
func TestAttachStartsFreshWhenOpencodeLostTheSession(t *testing.T) {
	clearAttachEnv(t)
	const (
		lost = "ses_lost"
		used = `[{"id":"ses_new","directory":"DIR","created":9999999999000,"updated":9999999999500}]`
	)
	for _, tc := range []struct {
		name, list, stored string
		oversized          bool // the second prompt is too long to start
	}{
		{name: "sent", list: used, stored: "ses_new"},
		{name: "nothing sent", list: "[]", stored: lost},
		{name: "the fresh CLI cannot start", list: "[]", stored: lost, oversized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatFixture(t)
			if err := f.st.Update(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE sessions SET harness_session_id = ? WHERE key = ?", lost, f.key)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			dir, work := t.TempDir(), t.TempDir()
			script := filepath.Join(dir, "cli")
			body := "#!/bin/sh\ncase \" $* \" in\n*' --version '*) echo 'opencode v2.4.2'; exit 0 ;;\n" +
				"*' api get '*) echo '{\"_tag\":\"SessionNotFoundError\",\"sessionID\":\"" + lost + "\"}'; exit 1 ;;\n" +
				"*' session list '*) echo '" + tc.list + "' | sed \"s|DIR|$(pwd -P)|g\"; exit 0 ;;\nesac\n" +
				"printf '%s|' \"$@\" >> '" + dir + "/chats'; echo >> '" + dir + "/chats'\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			orig := adapterForAttach
			adapterForAttach = func(string) (adapter.Adapter, bool) { return &opencode.Adapter{Binary: script}, true }
			t.Cleanup(func() { adapterForAttach = orig })

			fresh := "second"
			if tc.oversized {
				fresh = strings.Repeat("x", 1<<20)
			}
			var res engine.Released
			unstarted := 0
			stdout, stderr := &syncBuffer{}, &syncBuffer{}
			code := runAttachSession(context.Background(), attachSession{
				harness: "opencode", sessionID: lost, holdID: f.id, token: "t",
				subject: "the foreman", prompt: "first", freshPrompt: fresh,
				banner:  func(id string) string { return "attached to " + id },
				prepare: func(context.Context, string) (string, string, error) { return work, "first\nnote", nil },
				beat:    func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
				releaseUnstarted: func(context.Context, int64) (engine.Answer, error) {
					unstarted++
					return engine.AnsOK, nil
				},
				release: func(ctx context.Context, hold int64, sid string, end engine.ChatEnd) (engine.Released, error) {
					end.Ran = time.Minute
					var err error
					res, err = f.release(ctx, hold, sid, end)
					return res, err
				},
			}, &runtime{stateDir: t.TempDir()}, stdout, stderr)

			line := "the opencode CLI does not know the foreman's last session (" + lost + "); starting a fresh one"
			if !strings.Contains(stderr.String(), line) {
				t.Errorf("stderr = %q, want %q", stderr.String(), line)
			}
			if got := f.read(t, "SELECT harness_session_id FROM sessions WHERE key = ?", f.key); got != tc.stored {
				t.Errorf("stored session = %q, want %q; stderr %q", got, tc.stored, stderr.String())
			}
			chats, err := os.ReadFile(filepath.Join(dir, "chats"))
			if tc.oversized {
				if code == 0 || unstarted != 1 || !os.IsNotExist(err) {
					t.Errorf("exit %d, unstarted releases %d, chats %q", code, unstarted, chats)
				}
				return
			}
			if code != 0 || unstarted != 0 || err != nil {
				t.Fatalf("exit %d, unstarted releases %d, %v: %s", code, unstarted, err, stderr.String())
			}
			prompt := "second\nnote"
			got := strings.ReplaceAll(string(chats), "\n", " ")
			if strings.Count(got, "mini|") != 1 || strings.Contains(got, "|-s|") || strings.Contains(got, lost) ||
				!strings.Contains(got, "--prompt|"+strings.ReplaceAll(prompt, "\n", " ")+"|") {
				t.Errorf("chats = %q, want one new chat with the prompt %q", chats, prompt)
			}
			if strings.Contains(stdout.String(), lost) || !strings.Contains(stdout.String(), "attached to ") {
				t.Errorf("banner = %q, want one without the lost id", stdout.String())
			}
			if kept := tc.stored == lost; res.SessionKept != kept {
				t.Errorf("release = %+v, want kept %t", res, kept)
			} else if kept && res.Returned != 1 {
				t.Errorf("release = %+v, want the message returned", res)
			}
		})
	}
}
