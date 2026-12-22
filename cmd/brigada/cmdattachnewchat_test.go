package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

const newChatRepo = "https://example.invalid/brigada.git"

// newChatHold is an attach hold of an engine in the test process over a
// temporary store, whose key's stored session is "before": the foreman's,
// with one waiting row.
type newChatHold struct {
	st      *store.Store
	eng     *engine.Engine
	id      int64
	key     string
	release func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error)
}

func newChatFixture(t *testing.T) *newChatHold {
	t.Helper()
	ctx := context.Background()
	f := &newChatHold{st: testsupport.OpenStore(t)}
	f.eng = engine.New(f.st, engine.Config{})
	const ts = "2026-01-01T00:00:00Z"
	exec := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := f.st.Update(ctx, func(tx *sql.Tx) error {
			res, err := tx.Exec(query, args...)
			if err != nil {
				return err
			}
			id, err = res.LastInsertId()
			return err
		}); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
		return id
	}
	project := exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES (?, 'main', '{}', 'claude', 'sonnet', ?, ?)`, newChatRepo, ts, ts)
	if _, err := f.eng.AskForeman(ctx, newChatRepo, "please look", "phone"); err != nil {
		t.Fatal(err)
	}
	res, err := f.eng.Attach(ctx, project, true)
	if err != nil || res.Answer != engine.AnsCreated {
		t.Fatalf("attach = %+v, %v", res, err)
	}
	f.id, f.key = res.HoldID, fmt.Sprintf("foreman:%d", project)
	f.release = f.eng.ReleaseAttach
	exec(`INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, 'before', 'active', ?)
		ON CONFLICT (key) DO UPDATE SET harness_session_id = excluded.harness_session_id`, f.key, ts)
	return f
}

func (f *newChatHold) read(t *testing.T, query string, args ...any) string {
	t.Helper()
	var got string
	if err := f.st.View(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(query, args...).Scan(&got)
	}); err != nil {
		t.Fatalf("read %q: %v", query, err)
	}
	return got
}

// TestAttachProvesANewOpencodeChatByTheSessionList: what the engine does
// with the waiting row and the stored session, by the CLI's session list.
// The engine runs in the test process, and the CLI is a script.
func TestAttachProvesANewOpencodeChatByTheSessionList(t *testing.T) {
	const (
		// Times of the list, as a script sees the directory it runs in.
		empty = `{"id":"ses_empty","directory":"DIR","created":9999999999999,"updated":9999999999999}`
		older = `{"id":"ses_older","directory":"DIR","created":5,"updated":10}`
		used  = `{"id":"ses_used","directory":"DIR","created":9999999999000,"updated":9999999999500}`
	)
	for _, tc := range []struct {
		name, list    string
		fails         bool // the list exits 1
		sent          bool // a request other than whoami came
		ran           time.Duration
		returns, kept bool
		stored        string // the session stored when it is not kept; "minted" is the client's id
		warns         bool
	}{
		{name: "only a new empty session", list: "[" + empty + "]", returns: true, kept: true},
		{name: "only an older session", list: "[" + older + "]", returns: true, kept: true},
		{name: "zero bytes", returns: true, kept: true},
		{name: "a new used one", list: "[" + used + "]", ran: time.Minute, stored: "ses_used"},
		{name: "a used one beside a newer empty one", list: "[" + empty + "," + used + "]", ran: time.Minute, stored: "ses_used"},
		{name: "sent, 9999 ms", list: "[" + used + "]", ran: 9999 * time.Millisecond, returns: true, kept: true},
		{name: "sent, 10000 ms", list: "[" + used + "]", ran: 10000 * time.Millisecond, stored: "ses_used"},
		{name: "the list fails", fails: true, ran: time.Minute, returns: true, stored: "minted", warns: true},
		{name: "the list fails, one read", fails: true, sent: true, ran: time.Second, stored: "minted", warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatFixture(t)
			if tc.sent {
				f.eng.MarkHoldUsed(f.id, false)
			}
			list := "exit 1"
			if !tc.fails {
				list = "printf '%s' '" + tc.list + `' | sed "s|DIR|$(pwd -P)|g"; exit 0`
			}
			var released string
			var res engine.Released
			stderr := runNewChat(t, f.id, "", list, "exit 0",
				func(ctx context.Context, hold int64, sid string, end engine.ChatEnd) (engine.Released, error) {
					if tc.ran != 0 {
						end.Ran = tc.ran
					}
					released = sid
					var err error
					res, err = f.release(ctx, hold, sid, end)
					return res, err
				})
			stored := tc.stored
			if tc.kept {
				stored = "before"
			} else if stored == "minted" {
				stored = released
			}
			if got := f.read(t, "SELECT harness_session_id FROM sessions WHERE key = ?", f.key); got != stored {
				t.Errorf("stored session = %q, want %q; stderr %q", got, stored, stderr)
			}
			if res.SessionKept != tc.kept {
				t.Errorf("release = %+v, want kept %t", res, tc.kept)
			}
			// A returned row may already be in the next turn, which
			// the release woke.
			returned := int64(0)
			if tc.returns {
				returned = 1
			}
			state := f.read(t, "SELECT state FROM foreman_inbox")
			if res.Returned != returned || (state == "consumed") == tc.returns {
				t.Errorf("returned %d rows, the row is %s, want %d returned; stderr %q", res.Returned, state, returned, stderr)
			}
			if got := strings.Contains(stderr, "the release writes the minted id"); got != tc.warns {
				t.Errorf("warned %t, want %t: %q", got, tc.warns, stderr)
			}
		})
	}
}

// TestAttachCountsFromTheFreshCLIAfterARefusedResume: a session updated
// while the refused resume ran is not the fresh chat's.
func TestAttachCountsFromTheFreshCLIAfterARefusedResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		after   time.Duration // the session's updated, from before the attach
		nothing bool
	}{
		{"updated before the fresh start", time.Second, true},
		{"updated after it", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := fmt.Sprintf(`printf '[{"id":"ses_new","directory":"%%s","created":1,"updated":%d}]' "$(pwd -P)"; exit 0`,
				time.Now().Add(tc.after).UnixMilli())
			// The refused resume outlives the session's updated time.
			chat := `case " $* " in
*" -s "*) sleep 2; echo 'InvalidRequestError: Expected a string starting with "ses"' >&2; exit 1 ;;
esac`
			var end engine.ChatEnd
			var released string
			runNewChat(t, 7, "ses_1", list, chat, func(_ context.Context, _ int64, sid string, e engine.ChatEnd) (engine.Released, error) {
				released, end = sid, e
				return engine.Released{Answer: engine.AnsOK}, nil
			})
			want := adapter.ProofQuick
			if tc.nothing {
				want = adapter.ProofNone
			}
			if end.Proof != want || (released == "ses_new") == tc.nothing {
				t.Errorf("released %q with proof %q, want proof %q", released, end.Proof, want)
			}
		})
	}
}

// runNewChat attaches through the real opencode adapter to a stand-in 2.x
// whose session list is the shell fragment list and whose chat is chat, and
// returns what it wrote to stderr.
func runNewChat(t *testing.T, hold int64, resume, list, chat string,
	release func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error)) string {
	t.Helper()
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	script := filepath.Join(t.TempDir(), "cli")
	body := "#!/bin/sh\ncase \" $* \" in\n*' --version '*) echo 'opencode v2.4.2'; exit 0 ;;\n*' session list '*) " +
		list + " ;;\nesac\n" + chat + "\n"
	if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	orig := adapterForAttach
	adapterForAttach = func(string) (adapter.Adapter, bool) { return &opencode.Adapter{Binary: script}, true }
	t.Cleanup(func() { adapterForAttach = orig })
	dir := t.TempDir()
	ok := func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil }
	stderr := &syncBuffer{}
	code := runAttachSession(context.Background(), attachSession{
		harness: "opencode", sessionID: resume, holdID: hold, token: "t",
		banner:  func(string) string { return "attached" },
		prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
		beat:    ok, releaseUnstarted: ok, release: release,
	}, &runtime{stateDir: t.TempDir()}, &syncBuffer{}, stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	return stderr.String()
}
