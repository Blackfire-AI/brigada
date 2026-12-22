package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

func TestAwayRunnerHeldWait(t *testing.T) {
	const seen = "2026-10-12T12:00:00.000000000Z"
	const probe = "2026-10-12T13:00:00.000000000Z"
	for _, tc := range []struct {
		name string
		h    engine.HeldJob
		want []string
	}{
		{"ready agent, untied", engine.HeldJob{Layer: "broken", Agent: "claude/sonnet", LastSeen: seen},
			[]string{"the runner of claude/sonnet is away", "last seen " + seen, "when the runner is back"}},
		{"ready agent, tied", engine.HeldJob{Layer: "broken", Agent: "claude/sonnet", LastSeen: seen, Runner: 7},
			[]string{"runner 7 of claude/sonnet is away", "last seen " + seen}},
		{"stale agent", engine.HeldJob{Layer: "broken", Agent: "claude/sonnet", Broken: "stale", LastSeen: seen},
			[]string{"the runner of claude/sonnet is away", "last seen " + seen}},
		{"repeated failures", engine.HeldJob{Layer: "broken", Agent: "claude/sonnet", Broken: "failures", Until: probe, LastSeen: seen},
			[]string{"broken by repeated failures", "its runner is away", "last seen " + seen, "next at " + probe}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := HeldWait(tc.h)
			raw, err := json.Marshal(tc.h)
			if err != nil || !strings.Contains(string(raw), `"last_seen":"`+seen+`"`) {
				t.Errorf("held JSON = %s (%v), want last_seen", raw, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("HeldWait = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

func TestMissingPairHeldWait(t *testing.T) {
	h := engine.HeldJob{Kind: "foreman", Layer: "no_pair", Agent: "claude/sonnet"}
	if got := HeldWait(h); !strings.HasPrefix(got, "foreman turn waiting: no runner offers claude/sonnet") {
		t.Errorf("HeldWait = %q, want the foreman turn's missing-pair wait", got)
	}
}
