package engine

import (
	"strings"
	"testing"
	"time"
)

// endChat releases a hold with what the client saw of the CLI's end.
func (c *genChat) endChat(hold int64, sid string, end ChatEnd) Released {
	c.t.Helper()
	res, err := c.eng.ReleaseAttach(c.ctx, hold, sid, end)
	if err != nil {
		c.t.Fatalf("release hold %d: %v", hold, err)
	}
	return res
}

// TestEarlyFailedChatKeepsRowsAndSession: a CLI that fails under a minute
// with no sign of the foreman's model gives the event and the message back
// uncounted, leaves the session row, and the next turn's prompt has them.
func TestEarlyFailedChatKeepsRowsAndSession(t *testing.T) {
	e := newEnv(t)
	e.parkPending("which file?")
	if _, err := e.eng.AskForeman(e.ctx, "", "please look", ""); err != nil {
		t.Fatal(err)
	}
	e.setForemanSession("before")
	hold := e.attach(true).HoldID
	res, err := e.eng.ReleaseAttach(e.ctx, hold, "minted", ChatEnd{Failed: true, Ran: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Released{Answer: AnsOK, Returned: 2, SessionKept: true}); res != want {
		t.Errorf("release = %+v, want %+v", res, want)
	}
	if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed' OR attempts != 0"); got != 0 {
		t.Errorf("%d rows consumed or counted, want none", got)
	}
	if got := e.str("SELECT harness_session_id FROM sessions WHERE key LIKE 'foreman:%'"); got != "before" {
		t.Errorf("session = %q, want before", got)
	}
	prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1")
	if !strings.Contains(prompt, "which file?") || !strings.Contains(prompt, "please look") {
		t.Errorf("the next turn's prompt lacks the returned rows:\n%s", prompt)
	}
}

// TestChatEndTable: what a release does with the waiting rows and the
// session, by how the CLI ended, the sign and the time it ran.
func TestChatEndTable(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sign          bool
		end           ChatEnd
		returns, kept bool
	}{
		{"a clean end", false, ChatEnd{Ran: time.Second}, false, false},
		{"an error with the sign", true, ChatEnd{Failed: true, Ran: time.Second}, false, false},
		{"an error without it, 59999 ms", false, ChatEnd{Failed: true, Ran: 59999 * time.Millisecond}, true, true},
		{"an error without it, 60000 ms", false, ChatEnd{Failed: true, Ran: 60000 * time.Millisecond}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := foremanChat(t)
			c.setForemanSession("before")
			c.parkPending("which file?")
			hold := c.attach()
			if tc.sign {
				c.eng.MarkHoldUsed(hold, false)
			}
			res := c.endChat(hold, "minted", tc.end)
			want := Released{Answer: AnsOK, SessionKept: tc.kept}
			session, consumed := "minted", int64(1)
			if tc.returns {
				want.Returned, consumed = 1, 0
			}
			if tc.kept {
				session = "before"
			}
			if res != want {
				t.Errorf("release = %+v, want %+v", res, want)
			}
			if got := c.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed'"); got != consumed {
				t.Errorf("consumed rows = %d, want %d", got, consumed)
			}
			if got := c.session(); got != session {
				t.Errorf("session = %q, want %q", got, session)
			}
		})
	}
}

// TestLateForemanReleaseAfterAnEarlyFailure: the last column of the table
// applies to a release after the expiry, which returns and reports no rows.
func TestLateForemanReleaseAfterAnEarlyFailure(t *testing.T) {
	for _, sign := range []bool{false, true} {
		c := foremanChat(t)
		c.turn("before", 10)
		hold := c.attach()
		if sign {
			c.eng.MarkHoldUsed(hold, false)
		}
		c.expire(hold)
		res := c.endChat(hold, "minted", ChatEnd{Failed: true, Ran: time.Second})
		want, session := Released{Answer: AnsExpired, SessionKept: true}, "before"
		if sign {
			want.SessionKept, session = false, "minted"
		}
		if res != want || c.session() != session {
			t.Errorf("sign %t: release = %+v, session %q; want %+v, %q", sign, res, c.session(), want, session)
		}
	}
}

// TestKeptSessionIsNotReportedAsNotStored: a session started over under a
// chat that failed early is not reported as withheld.
func TestKeptSessionIsNotReportedAsNotStored(t *testing.T) {
	c := foremanChat(t)
	hold := c.attach()
	c.choose("codex", "default")
	res := c.endChat(hold, "minted", ChatEnd{Failed: true, Ran: time.Second})
	if res.NotStored || !res.SessionKept {
		t.Errorf("release = %+v, want the session kept and nothing withheld", res)
	}
}

// TestHoldMarkOutlivesAFailedRelease: a release that did not go through
// leaves the sign for the next try.
func TestHoldMarkOutlivesAFailedRelease(t *testing.T) {
	c := foremanChat(t)
	c.setForemanSession("before")
	hold := c.attach()
	c.eng.MarkHoldUsed(hold, false)
	c.exec("CREATE TRIGGER refuse BEFORE UPDATE ON attach_holds BEGIN SELECT RAISE(ABORT, 'refused'); END")
	early := ChatEnd{Failed: true, Ran: time.Second}
	if _, err := c.eng.ReleaseAttach(c.ctx, hold, "minted", early); err == nil {
		t.Fatal("the release went through")
	}
	c.exec("DROP TRIGGER refuse")
	want := Released{Answer: AnsOK}
	if res := c.endChat(hold, "minted", early); res != want || c.session() != "minted" {
		t.Errorf("release = %+v, session %q; want the sign found again", res, c.session())
	}
}
