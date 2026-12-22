package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestLeaseFreshPromptOnlyForResumedForemanWithInbox: only a foreman turn
// handed out with a session to resume and inbox rows it holds gets a second
// prompt — never a first turn or a manual job.
func TestLeaseFreshPromptOnlyForResumedForemanWithInbox(t *testing.T) {
	t.Run("no stored session", func(t *testing.T) {
		e := newEnv(t)
		e.park("which file?")
		g := e.leaseForeman()
		if g.ResumeSessionID != "" || g.FreshPrompt != "" || g.FreshErr != nil {
			t.Errorf("first turn grant = resume %q fresh %q err %v; want none", g.ResumeSessionID, g.FreshPrompt, g.FreshErr)
		}
	})
	t.Run("manual foreman job", func(t *testing.T) {
		e := newEnv(t)
		e.setForemanSession("s1")
		e.submit(e.foremanTurn())
		g := e.leaseForeman()
		if g.ResumeSessionID != "s1" || g.FreshPrompt != "" || g.FreshErr != nil {
			t.Errorf("manual grant = resume %q fresh %q err %v; want resume without a second prompt", g.ResumeSessionID, g.FreshPrompt, g.FreshErr)
		}
	})
	t.Run("resumed foreman wake", func(t *testing.T) {
		e := newEnv(t)
		e.setForemanSession("s1")
		e.park("which file?")
		g := e.leaseForeman()
		if g.ResumeSessionID != "s1" || !strings.Contains(g.FreshPrompt, "<digest>") ||
			!strings.Contains(g.FreshPrompt, "which file?") || g.FreshErr != nil {
			t.Errorf("resumed wake grant = resume %q fresh %q err %v; want the digest and the wake's event", g.ResumeSessionID, g.FreshPrompt, g.FreshErr)
		}
	})
}

// TestLeaseFreshPromptRotationLine: the second prompt carries the line
// about a rotation only when the latest rotation opened the generation
// the resumed session sits in.
func TestLeaseFreshPromptRotationLine(t *testing.T) {
	e := newEnv(t)
	e.rotateForeman()
	e.setForemanSession("s2")
	e.park("which file?")
	g := e.leaseForeman()
	if !strings.Contains(g.FreshPrompt, "The previous session was rotated") {
		t.Errorf("generation the rotation opened lacks the rotation line:\n%s", g.FreshPrompt)
	}
	e.complete(g, Completion{Result: "judged", SessionID: "s2"})
	e.exec("UPDATE projects SET foreman_session_gen = foreman_session_gen + 1 WHERE id = ?", e.project)
	e.park("and which branch?")
	g = e.leaseForeman()
	if !strings.Contains(g.FreshPrompt, "<digest>") || strings.Contains(g.FreshPrompt, "The previous session was rotated") {
		t.Errorf("a generation no rotation opened: digest %v, rotation line %v; want the digest alone",
			strings.Contains(g.FreshPrompt, "<digest>"), strings.Contains(g.FreshPrompt, "The previous session was rotated"))
	}
}

// TestForemanPromptHoldAfterFreshFallbackEndsByExcess: a resumed turn
// whose fallback prompt was too big keeps the stored session id, so the
// hold's comparison still weighs the non-digest prompts: shorter by one
// byte less than the excess stays held, shorter by the excess ends it.
func TestForemanPromptHoldAfterFreshFallbackEndsByExcess(t *testing.T) {
	const limit = 131072
	e := newEnv(t)
	instruct := func(n int) {
		t.Helper()
		if _, err := e.eng.SetRoleInstruction(e.ctx, envRepo, RoleForeman, strings.Repeat("a", n)); err != nil {
			t.Fatal(err)
		}
	}
	instruct(8000)
	e.park("which file?")
	e.complete(e.leaseForeman(), Completion{Result: "judged", SessionID: "fs-1"})
	e.park("and which branch?")
	g := e.leaseForeman()
	if g.FreshPrompt == "" {
		t.Fatal("the resumed turn got no second prompt")
	}
	e.complete(g, foremanTooBig(limit+100, limit))
	e.wantHeld("after the refused fallback", 2, 1)
	if sid := e.foremanSession(); sid != "fs-1" {
		t.Fatalf("stored session = %q, want fs-1 kept after the refused fallback", sid)
	}
	refused := len(e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID))
	nextLen := func() int {
		var n int
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			inbox, err := pendingInboxTx(tx, e.project)
			if err != nil {
				return err
			}
			p, err := foremanPromptTx(tx, e.eng.cfg.Review.Family, e.project, inbox, e.clock.Now())
			n = len(p)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}

	setSaved := func(want int) {
		t.Helper()
		for n := 8000; ; n += (refused - nextLen()) - want {
			instruct(n)
			if saved := refused - nextLen(); saved == want {
				return
			}
		}
	}
	held := func() bool {
		var h bool
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			h, err = e.eng.foremanPromptHeldTx(tx, e.project, e.clock.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return h
	}
	setSaved(99)
	if !held() {
		t.Fatal("one byte short of the excess did not hold")
	}
	if res, err := e.eng.AskForeman(e.ctx, "", "try again", "cli"); err != nil || res.Outcome != WakePromptTooBig {
		t.Fatalf("ask one byte short = %+v, %v; want the hold to stand", res, err)
	}
	e.wantHeld("one byte short", 2, 2)
	if sid := e.foremanSession(); sid != "fs-1" {
		t.Errorf("stored session = %q, want fs-1 still kept", sid)
	}

	setSaved(100)
	if held() {
		t.Fatal("shorter by the excess still held")
	}
	setSaved(300) // leaves room for the new message's own bytes
	if res, err := e.eng.AskForeman(e.ctx, "", "try once more", "cli"); err != nil || res.Outcome != WakeWoken {
		t.Fatalf("ask by the excess = %+v, %v; want the hold to end", res, err)
	}
	e.wantCarried("after the shorter prompt", 3)
}

// TestLeaseFreshPromptComposeFailureStillLeases: when composing the
// second prompt fails at the lease, the turn still goes out without it,
// carrying the error in process, and another project's job still leases.
func TestLeaseFreshPromptComposeFailureStillLeases(t *testing.T) {
	e := newEnv(t)
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "claude")
	e.setForemanSession("s1")
	e.park("which file?")
	otherProj := e.int(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES ('https://example.invalid/other.git', 'main', '{}', '', '', ?, ?) RETURNING id`, seedTS, seedTS)
	otherPlan := e.int(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
		VALUES (?, 'other plan', 'active', ?, ?) RETURNING id`, otherProj, seedTS, seedTS)
	otherTask := e.int(`INSERT INTO tasks (plan_id, title, spec, class, state, base_ref, caps, created_at, updated_at)
		VALUES (?, 'other task', 'the spec', 'implement', 'ready', 'main', '{}', ?, ?) RETURNING id`,
		otherPlan, seedTS, seedTS)
	e.submit(SubmitParams{
		Key: fmt.Sprintf("task:%d", otherTask), ProjectID: otherProj, TaskID: otherTask,
		Kind: KindWork, Mode: ModeFresh, Prompt: "other project's prompt",
	})
	e.exec(`UPDATE projects SET settings = '{"instructions_base": {"foreman": "default"}}' WHERE id = ?`, e.project)
	restore := liveRoleBase
	t.Cleanup(func() { liveRoleBase = restore })
	liveRoleBase = func(role string) (RoleBase, error) {
		if role == RoleForeman {
			return RoleBase{}, errors.New("the foreman base is unreadable")
		}
		return restore(role)
	}

	g := e.leaseClaude(e.runner1)
	if g == nil || g.Kind != KindForeman {
		t.Fatalf("first lease = %+v, want the foreman turn", g)
	}
	if g.FreshPrompt != "" || g.FreshErr == nil || !strings.Contains(g.FreshErr.Error(), "the foreman base is unreadable") {
		t.Errorf("failed composition = fresh %q err %v; want no prompt and the parse error", g.FreshPrompt, g.FreshErr)
	}
	second := e.leaseClaude(e.runner1)
	if second == nil || second.TaskID != otherTask || second.FreshErr != nil {
		t.Fatalf("second lease = %+v, want the other project's queued job", second)
	}
}
