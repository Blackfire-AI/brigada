package opencode

import (
	"os/exec"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestChatProofOfAResumedChat: a resumed chat names its proof by the form of
// the command AttachCommand built, and a new one names none.
func TestChatProofOfAResumedChat(t *testing.T) {
	clearOpencodeEnv(t)
	for _, tc := range []struct {
		name, version, resume string
		want                  adapter.ChatProof
	}{
		{"1.x new", "1.19.6", "", ""},
		{"1.x resumed", "1.19.6", "ses_1", adapter.ProofTool},
		{"2.x new", "2.4.2", "", ""},
		{"2.x resumed", "2.4.2", "ses_1", adapter.ProofQuick},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			ad := &Adapter{Binary: versionCLI(t, "echo "+tc.version, "-", "")}
			cmd, err := ad.AttachCommand(adapter.Job{Prompt: "p", MCPConfig: writeTurnConfig(t)}, t.TempDir(), tc.resume, "")
			if err != nil {
				t.Fatal(err)
			}
			var got adapter.ChatProof
			if prover, ok := any(ad).(interface {
				ChatProof(*exec.Cmd, string) adapter.ChatProof
			}); ok {
				got = prover.ChatProof(cmd, tc.resume)
			}
			if got != tc.want {
				t.Errorf("proof = %q, want %q", got, tc.want)
			}
		})
	}
}
