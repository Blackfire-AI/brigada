package engine

import (
	"fmt"
	"testing"
	"time"
)

// genChat drives an attached chat with the foreman.
type genChat struct {
	*env
	session func() string
	attach  func() int64
	release func(hold int64, sid string) (Answer, bool)
	choose  func(harness, model string)
	turn    func(sid string, tokens int64) // one headless turn, woken to done
	gen     func() int64
}

func foremanChat(t *testing.T) *genChat {
	e := newEnv(t)
	e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.offerForeman(e.runner2)
	c := &genChat{env: e}
	c.session = func() string {
		return e.str("SELECT COALESCE((SELECT harness_session_id FROM sessions WHERE key = ?), '')", fmt.Sprintf("foreman:%d", e.project))
	}
	c.attach = func() int64 {
		t.Helper()
		res := e.attach(false)
		if res.Answer != AnsCreated {
			t.Fatalf("attach = %+v, want created", res)
		}
		return res.HoldID
	}
	c.release = func(hold int64, sid string) (Answer, bool) {
		t.Helper()
		res, err := e.eng.ReleaseAttach(e.ctx, hold, sid, ChatEnd{})
		if err != nil {
			t.Fatalf("release hold %d: %v", hold, err)
		}
		return res.Answer, res.NotStored
	}
	c.choose = e.setForeman
	c.turn = func(sid string, tokens int64) {
		t.Helper()
		e.foremanTurnDone(sid, usage(tokens, 0))
	}
	c.gen = func() int64 { return e.int("SELECT foreman_session_gen FROM projects WHERE id = ?", e.project) }
	return c
}

// expire lets the hold lapse and the sweep settle it.
func (c *genChat) expire(hold int64) {
	c.t.Helper()
	c.clock.Advance(attachHoldTTL + time.Second)
	if _, err := c.eng.Sweep(c.ctx); err != nil {
		c.t.Fatal(err)
	}
	if state, _ := c.holdOf(hold); state != "expired" {
		c.t.Fatalf("hold %d is %s, want expired", hold, state)
	}
}

// TestReleaseComparesTheSessionGeneration: a chat's session id is stored
// only while the session generation its hold took still stands, live and
// expired (§4.2 item 1).
func TestReleaseComparesTheSessionGeneration(t *testing.T) {
	const rotating = 500000 // past the default foreman_rotate_tokens
	for _, tc := range []struct {
		name      string
		open      func(c *genChat) int64 // the chat, up to its release
		ans       Answer
		notStored bool
		session   string // the key's session id after the release of "chat"
	}{
		{"a harness change while the chat is open", func(c *genChat) int64 {
			c.turn("s1", 10)
			hold := c.attach()
			c.choose("codex", "default")
			return hold
		}, AnsOK, true, ""},
		{"a harness change, the hold expired", func(c *genChat) int64 {
			hold := c.attach()
			c.choose("codex", "default")
			c.expire(hold)
			return hold
		}, AnsExpired, true, ""},
		{"a harness change, the hold expired, a newer session stored", func(c *genChat) int64 {
			hold := c.attach()
			c.expire(hold)
			c.choose("codex", "default")
			if ans, notStored := c.release(c.attach(), "newer"); ans != AnsOK || notStored {
				c.t.Fatalf("the newer chat's release = %s, not stored %t; want ok, stored", ans, notStored)
			}
			return hold
		}, AnsExpired, true, "newer"},
		{"a harness change and back while the chat is open", func(c *genChat) int64 {
			hold := c.attach()
			c.choose("codex", "default")
			c.choose("claude", "sonnet")
			return hold
		}, AnsOK, true, ""},
		{"a rotation after the hold expired", func(c *genChat) int64 {
			hold := c.attach()
			c.expire(hold)
			c.turn("s1", rotating)
			c.turn("s2", 10)
			if c.gen() != 1 {
				c.t.Fatalf("session generation = %d, want 1: the second turn rotates", c.gen())
			}
			return hold
		}, AnsExpired, true, "s2"},
		{"a generation that is missing", func(c *genChat) int64 {
			hold := c.attach()
			c.exec("UPDATE attach_holds SET session_gen = NULL WHERE id = ?", hold)
			return hold
		}, AnsOK, true, ""},
		{"a headless turn after the hold expired", func(c *genChat) int64 {
			hold := c.attach()
			c.expire(hold)
			c.turn("s1", 10)
			return hold
		}, AnsExpired, false, "chat"},
		{"a model change alone", func(c *genChat) int64 {
			hold := c.attach()
			c.choose("claude", "opus")
			return hold
		}, AnsOK, false, "chat"},
		{"a rotation at the attach itself", func(c *genChat) int64 {
			c.turn("s1", rotating)
			hold := c.attach()
			if c.gen() != 1 {
				c.t.Fatalf("session generation = %d, want 1: the attach rotates", c.gen())
			}
			return hold
		}, AnsOK, false, "chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := foremanChat(t)
			hold := tc.open(c)
			ans, notStored := c.release(hold, "chat")
			if ans != tc.ans || notStored != tc.notStored {
				t.Errorf("release = %s, not stored %t; want %s, %t", ans, notStored, tc.ans, tc.notStored)
			}
			if got := c.session(); got != tc.session {
				t.Errorf("the key's session = %q, want %q", got, tc.session)
			}
		})
	}
}

// TestReleaseWithNothingToStore: an unstarted chat and a chat with no
// session id have nothing to store, so a session started over meanwhile is
// not reported.
func TestReleaseWithNothingToStore(t *testing.T) {
	c := foremanChat(t)
	hold := c.attach()
	c.choose("codex", "default")
	if ans, notStored := c.release(hold, ""); ans != AnsOK || notStored {
		t.Errorf("release = %s, not stored %t; want ok, the field unset", ans, notStored)
	}
	if got := c.session(); got != "" {
		t.Errorf("the key's session = %q, want none", got)
	}
	hold = c.attach()
	c.choose("claude", "sonnet")
	ans, err := c.eng.ReleaseUnstartedAttach(c.ctx, hold)
	if err != nil || ans != AnsOK {
		t.Errorf("unstarted release = %s, %v; want ok", ans, err)
	}
}

// TestWithheldReleaseStillEndsTheChat: the release whose session id is
// withheld consumes what the chat read, revokes the token and evaluates
// the wake, as one that stores it does.
func TestWithheldReleaseStillEndsTheChat(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		c := foremanChat(t)
		c.parkPending("which file?")
		res := c.env.attach(false)
		c.choose("codex", "default")
		if _, err := c.eng.AskForeman(c.ctx, effortRepo, "while attached", "c1"); err != nil {
			t.Fatal(err)
		}
		turns := c.foremanJobs()
		if ans, notStored := c.release(res.HoldID, "chat"); ans != AnsOK || !notStored {
			t.Fatalf("release = %s, not stored %t; want ok, withheld", ans, notStored)
		}
		if n := c.int("SELECT COUNT(*) FROM foreman_inbox WHERE hold_id = ? AND state = 'consumed'", res.HoldID); n != 1 {
			t.Errorf("consumed rows = %d, want the one the chat read", n)
		}
		if _, ok := c.holdScopeOf(res.ForemanToken); ok {
			t.Error("the hold token outlived the release")
		}
		if state, _ := c.holdOf(res.HoldID); state != "released" {
			t.Errorf("hold = %s, want released", state)
		}
		if got := c.foremanJobs(); got != turns+1 {
			t.Errorf("foreman turns = %d, want %d: the unread message wakes one", got, turns+1)
		}
	})
}
