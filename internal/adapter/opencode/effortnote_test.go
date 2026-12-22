package opencode

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestEffortNoteSaysWhenAChatsEffortWillNotHold: the line is read off the
// command AttachCommand built, asking the CLI nothing more.
func TestEffortNoteSaysWhenAChatsEffortWillNotHold(t *testing.T) {
	clearOpencodeEnv(t)
	const (
		opening = " may reach only the opening message; the chat's footer shows the effort in use, and ctrl+t changes it"
		noModel = " isn't used: no model is named and none was found in your opencode config"
		resumed = " isn't used: a resumed opencode 1.x chat keeps the effort of its last message"
	)
	for _, tc := range []struct {
		name, version, model, effort, configured, resume, want string
	}{
		{"2.x", "2.4.2", "p/m", "high", "", "", "effort high" + opening},
		{"2.x resumed", "2.4.2", "p/m", "high", "", "ses_1", "effort high" + opening},
		{"2.x configured model", "2.4.2", "", "high", "d/m", "", "effort high" + opening},
		{"2.x in the model", "2.4.2", "p/m#low", "", "", "", "effort low" + opening},
		{"2.x the effort over the model's", "2.4.2", "p/m#low", "high", "", "", "effort high" + opening},
		{"2.x no model", "2.4.2", "", "high", "", "", "effort high" + noModel},
		{"1.x no model", "1.19.6", "", "high", "", "", "effort high" + noModel},
		{"1.x resumed no model", "1.19.6", DefaultModel, "high", "", "ses_1", "effort high" + noModel},
		{"1.x resumed", "1.19.6", "p/m", "high", "", "ses_1", "effort high" + resumed},
		{"1.x resumed in the model", "1.19.6", "p/m#low", "", "", "ses_1", "effort low" + resumed},
		{"1.x fresh holds", "1.19.6", "p/m", "high", "", "", ""},
		{"2.x no effort", "2.4.2", "p/m", "", "", "", ""},
		{"1.x resumed no effort", "1.19.6", "p/m", "", "", "ses_1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			if tc.configured != "" {
				writeConfigFile(t, os.Getenv("XDG_CONFIG_HOME"), "opencode/opencode.json", `{"model":"`+tc.configured+`"}`)
			}
			ad := &Adapter{Binary: versionCLI(t, "echo "+tc.version, "-", ""), systemConfigDir: t.TempDir()}
			job := adapter.Job{Prompt: "p", Model: tc.model, Effort: tc.effort, MCPConfig: writeTurnConfig(t)}
			cmd, err := ad.AttachCommand(job, t.TempDir(), tc.resume, "")
			if err != nil {
				t.Fatal(err)
			}
			// The CLI may be updated meanwhile: the line stays the command's.
			ad.Binary = "/nonexistent"
			if got := adapter.EffortNoter(ad).EffortNote(cmd, job, tc.resume); got != tc.want {
				t.Errorf("note = %q, want %q", got, tc.want)
			}
		})
	}
}
