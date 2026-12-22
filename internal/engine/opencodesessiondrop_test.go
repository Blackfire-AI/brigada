package engine

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
)

// dropOpencodeSessions applies the migration's own SQL to a store prepared
// by hand: a test here cannot open a store from before it.
func (e *env) dropOpencodeSessions() {
	e.t.Helper()
	text, err := os.ReadFile("../store/migrations/0134_opencode_session_drop.sql")
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(string(text))
}

// queueTurn wakes one foreman turn of the project with an event and a
// user message, composed while a session id is stored.
func (e *env) queueTurn(project int64, event, message string) int64 {
	e.t.Helper()
	e.exec(`INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES ('foreman:' || ?, 'old', 'active', ?)`, project, seedTS)
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		now := e.clock.Now()
		if err := inboxEventTx(tx, evTaskFailed, project, 0, 0, eventPayload{Reason: event}, now); err != nil {
			return err
		}
		if err := inboxEventTx(tx, evUserMessage, project, 0, 0, eventPayload{Source: "phone", Text: message}, now); err != nil {
			return err
		}
		return e.eng.wakeForemanTx(tx, project, now)
	}); err != nil {
		e.t.Fatal(err)
	}
	job := e.int("SELECT id FROM jobs WHERE project_id = ? AND kind = 'foreman' AND status = 'queued'", project)
	if p := e.prompt(job); strings.Contains(p, "<digest>") {
		e.t.Fatalf("the turn queued on a stored session carries a digest:\n%s", p)
	}
	return job
}

func (e *env) prompt(job int64) string {
	e.t.Helper()
	return e.str("SELECT prompt FROM jobs WHERE id = ?", job)
}

// startAgain is a new engine over the store, up to the API.
func (e *env) startAgain() {
	e.t.Helper()
	e.eng = New(e.st, e.eng.cfg)
	e.t.Cleanup(e.eng.StopReleaseCI)
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// TestStartRefreshesQueuedForemanTurns: a turn waiting across the drop
// takes the digest at the start and keeps its event and message once,
// also under a pause and when an earlier start stopped before this step.
func TestStartRefreshesQueuedForemanTurns(t *testing.T) {
	for name, before := range map[string]func(e *env){
		"first start": func(*env) {},
		"paused":      func(e *env) { e.pauseEngine(PauseOriginUser, "cli") },
		"a first start stopped after the migration": func(e *env) { e.startAgain() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.setForeman("opencode", "default")
			job := e.queueTurn(e.project, "the-event", "the-message")
			e.dropOpencodeSessions()
			before(e)
			jobs := e.foremanJobs()
			e.startAgain()
			for range 2 {
				if err := e.eng.RefreshQueuedForemanTurns(e.ctx); err != nil {
					t.Fatal(err)
				}
				p := e.prompt(job)
				if !strings.Contains(p, "<digest>") {
					t.Errorf("the prompt has no digest:\n%s", p)
				}
				// The digest's history names the event too, so the count
				// is of the event's own line.
				for _, want := range []string{"task 0 : the-event", "the-message"} {
					if n := strings.Count(p, want); n != 1 {
						t.Errorf("the prompt holds %q %d times, want once:\n%s", want, n, p)
					}
				}
			}
			if got := e.foremanJobs(); got != jobs {
				t.Errorf("foreman turns = %d, want %d: the refresh submits nothing", got, jobs)
			}
		})
	}
}

// TestStartRefreshSkipsAProjectThatFails: one project's prompt that cannot
// be composed is reported and keeps its old text; the others are done.
func TestStartRefreshSkipsAProjectThatFails(t *testing.T) {
	e := newEnv(t)
	e.setForeman("opencode", "default")
	bad := e.queueTurn(e.project, "bad-event", "bad-message")
	if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/other.git", "opencode", "default"); err != nil {
		t.Fatal(err)
	}
	other := e.int("SELECT MAX(id) FROM projects")
	good := e.queueTurn(other, "good-event", "good-message")
	// The log is append-only, so the unreadable message is one more row.
	e.exec(`INSERT INTO events (kind, project_id, payload, created_at) VALUES (?, ?, 'not json', ?)`, evUserMessage, e.project, seedTS)
	e.exec(`INSERT INTO foreman_inbox (event_id, project_id, state, job_id) SELECT MAX(id), ?, ?, ? FROM events`, e.project, inboxDelivered, bad)
	e.dropOpencodeSessions()
	old := e.prompt(bad)

	err := e.eng.RefreshQueuedForemanTurns(e.ctx)
	if err == nil || !strings.Contains(err.Error(), "user message") {
		t.Errorf("refresh = %v, want the unreadable user message", err)
	}
	if got := e.prompt(bad); got != old {
		t.Errorf("the failed project's prompt changed:\n%s", got)
	}
	if got := e.prompt(good); !strings.Contains(got, "<digest>") {
		t.Errorf("the other project's prompt has no digest:\n%s", got)
	}
}

// TestTurnRunningAcrossTheDropKeepsNoSession: a turn leased before the
// drop does not write its session id back.
func TestTurnRunningAcrossTheDropKeepsNoSession(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newEnv(t)
		e.setForeman("opencode", "default")
		e.queueTurn(e.project, "the-event", "the-message")
		g := e.leaseForeman()
		e.dropOpencodeSessions()
		c := done()
		c.SessionID = "old"
		e.completeOK(g, c)
		if n := e.int("SELECT COUNT(*) FROM sessions WHERE harness_session_id IS NOT NULL"); n != 0 {
			t.Errorf("stored ids = %d, want none", n)
		}
	})
}

// TestReleaseAfterTheSessionDrop: a chat attached before the drop stores
// nothing, live or expired.
func TestReleaseAfterTheSessionDrop(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired %t", expired), func(t *testing.T) {
			c := foremanChat(t)
			c.choose("opencode", "default")
			hold := c.attach()
			c.dropOpencodeSessions()
			want := AnsOK
			if expired {
				c.expire(hold)
				want = AnsExpired
			}
			if ans, notStored := c.release(hold, "old"); ans != want || !notStored {
				t.Errorf("release = %s, not stored %t; want %s, true", ans, notStored, want)
			}
			if got := c.session(); got != "" {
				t.Errorf("the key's session = %q, want none", got)
			}
		})
	}
}
