package adapter

import "testing"

func TestResumesInNewDir(t *testing.T) {
	if !ResumesInNewDir("claude") {
		t.Error("claude: want it listed")
	}
	for _, h := range []string{"codex", "opencode", "qwen-code", "kimi", "dsh", "fake", "no-such-harness", ""} {
		if ResumesInNewDir(h) {
			t.Errorf("%q: want it not listed", h)
		}
	}
}
