package engine

import (
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestCLITooOldBreaksTheTurnsAgent: one turn failed for an outdated Claude
// Code breaks its agent with brigada's own reason, no probe, and only the
// reset brings it back, for a foreman and for a role.
func TestCLITooOldBreaksTheTurnsAgent(t *testing.T) {
	const pair = "claude/sonnet"
	foremanWake(t, "too old", func(w *wakeEnv) {
		w.send("the waiting message")
		w.breakAgent(Completion{
			Error:     "foreman CLI failed (cli_too_old): error: unknown option '--tools'",
			ErrorKind: string(adapter.ErrCLITooOld),
		}, 1)
		want := "CLI too old: Claude Code has no `--tools`, which limits a turn's tools; update it, then `brigada agents reset " + pair + "`"
		if h, why, _ := w.agentState(w.agent); h != "broken" || why != want {
			w.t.Fatalf("agent = %s (%q), want broken (%q)", h, why, want)
		}
		if at, _ := w.agentProbe(w.agent); at != "" {
			w.t.Fatalf("probe_at = %q, want none", at)
		}
		w.elapse(time.Hour)
		if probes := w.dueProbes(w.runner1); len(probes) != 0 {
			w.t.Fatalf("due probes = %v, want none", probes)
		}
		turn := w.queued()
		w.mustSweep()
		w.wantHeld("broken", turn, layerBroken)
		if held := w.heldNow(); len(held) != 1 || held[0].Broken != "too_old" {
			w.t.Fatalf("held = %+v, want broken word too_old", held)
		}
		w.reset("claude", "sonnet")
		if h, why, _ := w.agentState(w.agent); h != "ready" || why != "" {
			w.t.Fatalf("agent after reset = %s (%q), want ready", h, why)
		}
	})
}
