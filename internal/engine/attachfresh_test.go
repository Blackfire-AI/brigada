package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestAttachFreshPromptWithStoredSession: an attach with a stored session
// gets the second prompt with the digest, whether or not rows wait; with
// no stored session it gets none, and an empty inbox still gets one.
func TestAttachFreshPromptWithStoredSession(t *testing.T) {
	t.Run("no stored session", func(t *testing.T) {
		e := newEnv(t)
		e.parkPending("which file?")
		res := e.attach(false)
		if res.SessionID != "" || res.FreshPrompt != "" || res.FreshErr != nil {
			t.Errorf("first attach = session %q fresh %q err %v; want none", res.SessionID, res.FreshPrompt, res.FreshErr)
		}
	})
	t.Run("stored session with waiting rows", func(t *testing.T) {
		e := newEnv(t)
		e.setForemanSession("s1")
		e.exec(`INSERT INTO events (kind, project_id, payload, created_at)
			VALUES ('user_message', ?, '{"text":"include the totals row","source":"cli"}', ?)`, e.project, seedTS)
		e.exec("INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, 'pending')",
			e.int("SELECT MAX(id) FROM events"), e.project)
		res := e.attach(false)
		if res.SessionID != "s1" || res.FreshErr != nil {
			t.Fatalf("attach = session %q err %v; want s1", res.SessionID, res.FreshErr)
		}
		if strings.Contains(res.Prompt, "<digest>") {
			t.Error("the resumed opening prompt carries a digest")
		}
		for _, want := range []string{"<digest>\n", "include the totals row"} {
			if strings.Count(res.FreshPrompt, want) != 1 {
				t.Errorf("second prompt holds %q %d times, want once:\n%s", want, strings.Count(res.FreshPrompt, want), res.FreshPrompt)
			}
		}
	})
	t.Run("stored session with empty inbox", func(t *testing.T) {
		e := newEnv(t)
		e.setForemanSession("s1")
		res := e.attach(false)
		if !strings.Contains(res.FreshPrompt, "<digest>\n") || res.FreshErr != nil {
			t.Errorf("empty-inbox attach fresh = %q err %v; want the digest", res.FreshPrompt, res.FreshErr)
		}
	})
	t.Run("rotation line only for the rotated generation", func(t *testing.T) {
		e := newEnv(t)
		e.rotateForeman()
		e.setForemanSession("s2")
		res := e.attach(false)
		if !strings.Contains(res.FreshPrompt, "The previous session was rotated") {
			t.Errorf("rotated generation's second prompt lacks the rotation line:\n%s", res.FreshPrompt)
		}
		e.releaseAttach(res.HoldID, "")
		e.exec("UPDATE projects SET foreman_session_gen = foreman_session_gen + 1 WHERE id = ?", e.project)
		res = e.attach(false)
		if !strings.Contains(res.FreshPrompt, "<digest>") || strings.Contains(res.FreshPrompt, "The previous session was rotated") {
			t.Errorf("unrotated generation: digest %v rotation %v", strings.Contains(res.FreshPrompt, "<digest>"), strings.Contains(res.FreshPrompt, "The previous session was rotated"))
		}
	})
}

// TestAttachFreshPromptComposeFailureStillAttaches: a failure to compose
// the second prompt never fails the attach; it answers without the field
// and carries the error in process.
func TestAttachFreshPromptComposeFailureStillAttaches(t *testing.T) {
	e := newEnv(t)
	e.setForemanSession("s1")
	e.exec(`UPDATE projects SET settings = '{"instructions_base": {"foreman": "default"}}' WHERE id = ?`, e.project)
	restore := liveRoleBase
	t.Cleanup(func() { liveRoleBase = restore })
	calls := 0
	liveRoleBase = func(role string) (RoleBase, error) {
		calls++
		if calls > 1 {
			return RoleBase{}, errors.New(fmt.Sprintf("no %s base", role))
		}
		return restore(role)
	}
	res := e.attach(false)
	if res.Answer != AnsCreated || res.FreshPrompt != "" || res.FreshErr == nil || !strings.Contains(res.FreshErr.Error(), "no foreman base") {
		t.Errorf("attach = %+v; want created without a second prompt and with the error", res)
	}
}
