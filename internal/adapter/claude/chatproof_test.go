package claude

import (
	"os/exec"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestChatProofIsTheBridge: a new and a resumed chat are proved by the bridge.
func TestChatProofIsTheBridge(t *testing.T) {
	for resume, want := range map[string]adapter.ChatProof{"": adapter.ProofBridge, "saved": adapter.ProofBridge} {
		ad := &Adapter{Binary: "/bin/true"}
		cmd, err := ad.AttachCommand(adapter.Job{Prompt: "p", MCPConfig: "/tmp/config.json"}, t.TempDir(), resume, "new")
		if err != nil {
			t.Fatal(err)
		}
		var got adapter.ChatProof
		if prover, ok := any(ad).(interface {
			ChatProof(*exec.Cmd, string) adapter.ChatProof
		}); ok {
			got = prover.ChatProof(cmd, resume)
		}
		if got != want {
			t.Errorf("resume %q: proof = %q, want %q", resume, got, want)
		}
	}
}
