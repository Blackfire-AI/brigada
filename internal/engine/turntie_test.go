package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// The tests of the tie that binds a foreman's turn to the runner that ran
// its last turn. A turn is tied only while its key's session row holds a
// session id the turn would resume, so a turn whose session ended, rotated
// or switched harness is free for any runner offering the pair. Task jobs
// (work, fix, review) keep the key's tie whole.

// tieEnv is the two-runner stage: runner-1 holds a claude/sonnet agent
// from the start; the other runner's agents are added per test.
type tieEnv struct {
	*env
}

func newTieEnv(t *testing.T) *tieEnv {
	t.Helper()
	e := &tieEnv{env: newEnv(t)}
	e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.addAgent(e.runner2, "claude", "sonnet", "work")
	return e
}

// turnUsage is a completion's reported usage of n input tokens.
func turnUsage(n int64) *adapter.Usage { return &adapter.Usage{InputTokens: &n} }

// TestTurnWithSessionIDStaysHiddenFromOtherRunner: a foreman's turn that
// left a session id stays tied to its runner — the next turn is invisible to
// the other runner and resumes the session there.
func TestTurnWithSessionIDStaysHiddenFromOtherRunner(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newTieEnv(t)
		r, err := e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit foreman turn = %+v, %v; want created", r, err)
		}
		first := e.leaseClaude(e.runner1)
		if first == nil || first.JobID != r.JobID {
			t.Fatalf("runner-1 leased %+v; want the foreman turn %d", first, r.JobID)
		}
		c := done()
		c.SessionID = "fs-1"
		e.complete(first, c)

		r, err = e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit the next foreman turn = %+v, %v; want created", r, err)
		}
		if g := e.leaseClaude(e.runner2); g != nil {
			t.Fatalf("runner-2 leased %+v; want the session's turn hidden from it", g)
		}
		second := e.leaseClaude(e.runner1)
		if second == nil || second.JobID != r.JobID || second.ResumeSessionID != "fs-1" {
			t.Fatalf("runner-1 leased %+v; want the turn resuming fs-1", second)
		}
	})

}

// TestTurnFollowsHarnessSwitchToOtherRunner: after a switch to a harness
// only the other runner offers — the switch clears the stored session id —
// the next foreman turn goes to that runner and resumes nothing.
// The broken behavior kept the key tied to the old runner, hiding the
// turn from the only runner that could take it.
func TestTurnFollowsHarnessSwitchToOtherRunner(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newTieEnv(t)
		e.addAgent(e.runner2, "codex", "gpt-5", "work")
		r, err := e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit foreman turn = %+v, %v; want created", r, err)
		}
		first := e.leaseClaude(e.runner1)
		if first == nil || first.JobID != r.JobID {
			t.Fatalf("runner-1 leased %+v; want the foreman turn %d", first, r.JobID)
		}
		e.complete(first, Completion{Result: "done", SessionID: "fs-1"})

		if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "codex", "gpt-5"); err != nil {
			t.Fatalf("switch the foreman: %v", err)
		}
		r, err = e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit the next foreman turn = %+v, %v; want created", r, err)
		}
		second := e.lease(e.runner2, []string{"codex"}, nil)
		if second == nil || second.JobID != r.JobID {
			t.Fatalf("runner-2 leased %+v; want the turn on the new harness", second)
		}
		if second.Agent != "codex" || second.ResumeSessionID != "" {
			t.Errorf("the new-harness lease runs on %q resuming %q; want codex resuming nothing", second.Agent, second.ResumeSessionID)
		}
	})

}

// TestTurnFreedByRotationLeasesOnAnotherRunner: a session rotated past
// foreman_rotate_tokens leaves no session id, so the next foreman turn goes
// to the other runner; the foreman's prompt opens with the digest of a fresh
// session. The broken behavior kept the key tied to the old runner even with
// the session id cleared.
func TestTurnFreedByRotationLeasesOnAnotherRunner(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newTieEnv(t)
		r, err := e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit foreman turn = %+v, %v; want created", r, err)
		}
		first := e.leaseClaude(e.runner1)
		if first == nil || first.JobID != r.JobID {
			t.Fatalf("runner-1 leased %+v; want the foreman turn %d", first, r.JobID)
		}
		// Over the default foreman_rotate_tokens: the next submit rotates.
		c := done()
		c.SessionID, c.Usage = "fs-1", turnUsage(450000)
		e.complete(first, c)

		r, err = e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit the next foreman turn = %+v, %v; want created", r, err)
		}
		if got := e.foremanSession(); got != "" {
			t.Fatalf("the foreman session after the rotation = %q; want none", got)
		}
		second := e.leaseClaude(e.runner2)
		if second == nil || second.JobID != r.JobID {
			t.Fatalf("runner-2 leased %+v; want the turn after the rotation", second)
		}
		if second.ResumeSessionID != "" {
			t.Errorf("the lease after the rotation resumes %q; want nothing", second.ResumeSessionID)
		}
		prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", second.JobID)
		if !strings.Contains(prompt, "<digest>") {
			t.Errorf("the prompt of a fresh session has no digest:\n%s", prompt)
		}
	})

}

// TestTurnNotHeldForBusyRunnerSlot: runner-1 is full, runner-2 has a free
// slot and the key holds no session id; the turn is not held for a runner
// slot but goes to runner-2. The broken behavior hid the turn from
// runner-2 on the session row's runner alone and stamped the runner hold.
func TestTurnNotHeldForBusyRunnerSlot(t *testing.T) {
	e := newTieEnv(t)

	// The foreman's first turn ends with no session id.
	r, err := e.submitForemanTurn(e.project, nil)
	if err != nil || r.Answer != AnsCreated {
		t.Fatalf("submit foreman turn = %+v, %v; want created", r, err)
	}
	first := e.leaseClaude(e.runner1)
	if first == nil || first.JobID != r.JobID {
		t.Fatalf("runner-1 leased %+v; want the foreman turn %d", first, r.JobID)
	}
	e.complete(first, done())

	// Fill runner-1: a work job stays leased there.
	work := e.submit(e.work())
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != work.JobID {
		t.Fatalf("runner-1 leased %+v; want the work job %d", g, work.JobID)
	}

	r, err = e.submitForemanTurn(e.project, nil)
	if err != nil || r.Answer != AnsCreated {
		t.Fatalf("submit the next foreman turn = %+v, %v; want created", r, err)
	}
	second := e.leaseClaude(e.runner2)
	if second == nil || second.JobID != r.JobID {
		t.Fatalf("runner-2 leased %+v; want the turn, not a hold for runner-1's slot", second)
	}
	if layer := e.str("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", second.JobID); layer != "" {
		t.Errorf("the leased turn kept a hold layer %q; want none", layer)
	}
}

// TestTaskJobKeepsSessionAffinity: a fix job of a task is a session job on
// its key and stays hidden from the runner that did not run the key's
// session, whatever the key's session id — the tie of task jobs is
// unchanged.
func TestTaskJobKeepsSessionAffinity(t *testing.T) {
	e := newTieEnv(t)

	p := e.work()
	p.Mode = ModeSession
	e.submit(p)
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	c := done()
	c.SessionID = "hs-1"
	e.complete(g, c)
	// A done work job queues the task's review on the same key; cancel it
	// so the fix round below submits on a free key.
	if review := e.int("SELECT id FROM jobs WHERE kind = 'review' AND status = 'queued' AND key = ?", keyOf(e.task)); review != 0 {
		e.cancel(review)
	}

	fix := e.work()
	fix.Kind = KindFix
	fix.Mode = ModeSession
	if r := e.submit(fix); r.Answer != AnsCreated {
		t.Fatalf("fix submit = %s; want created", r.Answer)
	}
	if g := e.leaseAny(e.runner2); g != nil {
		t.Fatalf("runner-2 leased the task's fix job %d; want it hidden", g.JobID)
	}
	if g := e.leaseAny(e.runner1); g == nil || g.Kind != KindFix {
		t.Fatalf("runner-1 leased %+v; want the fix job", g)
	}
}

// TestQueueTTLReasonNamesTheTie: a foreman turn tied to a runner that has no
// registered agent of its harness/model pair fails at the queue limit with a
// reason naming the runner, the pair and what ties the turn.
func TestQueueTTLReasonNamesTheTie(t *testing.T) {
	t.Run("foreman with a live session on a runner without the model", func(t *testing.T) {
		e := newTieEnvCfg(t, nil)
		e.addAgent(e.runner2, "claude", "opus", "work")

		r, err := e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit foreman turn = %+v, %v; want created", r, err)
		}
		first := e.leaseClaude(e.runner1)
		if first == nil || first.JobID != r.JobID {
			t.Fatalf("runner-1 leased %+v; want the foreman turn %d", first, r.JobID)
		}
		// A model change on the same harness keeps the session.
		c := done()
		c.SessionID = "fs-1"
		e.complete(first, c)
		if _, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/brigada.git", "claude", "opus"); err != nil {
			t.Fatalf("switch the foreman model: %v", err)
		}
		r, err = e.submitForemanTurn(e.project, nil)
		if err != nil || r.Answer != AnsCreated {
			t.Fatalf("submit the next foreman turn = %+v, %v; want created", r, err)
		}
		e.elapse(2 * e.eng.cfg.QueueTTL)
		reason := e.str("SELECT result FROM jobs WHERE id = ?", r.JobID)
		for _, want := range []string{"tied to runner", fmt.Sprint(e.runner1), "claude/opus", "its session fs-1"} {
			if !strings.Contains(reason, want) {
				t.Errorf("the park reason %q names no %q", reason, want)
			}
		}
	})

}

// newTieEnvCfg is the queue-TTL tie stage: a one-minute TTL on top of the
// two-runner fixture with runner-1's agent.
func newTieEnvCfg(t *testing.T, adjust func(*Config)) *tieEnv {
	t.Helper()
	base := func(c *Config) {
		c.QueueTTL = time.Minute
		if adjust != nil {
			adjust(c)
		}
	}
	e := &tieEnv{env: newEnvCfg(t, base)}
	e.addAgent(e.runner1, "claude", "sonnet", "work")
	return e
}
