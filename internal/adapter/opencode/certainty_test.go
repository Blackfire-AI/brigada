package opencode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestDefaultModelCertaintyGate: the attach, the user's own session, reads
// the model sources in the CLI's order and names the default with the
// effort only when every source makes it certain — a user's config file,
// an explicit one, the content document, the system directory and the
// configured variables among them — and otherwise leaves model and effort
// to the CLI. A headless job reads none of the user's files: for a source
// in one, it names no model and reports no uncertainty, the file being out
// of its reach; for a source that still reaches it — the content document,
// the system directory, the configured variables — it drops the effort and
// CommandNote names that source as the reason.
func TestDefaultModelCertaintyGate(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, systemDir string) []string
		want    string                        // the model the attach names with the effort
		reason  func(systemDir string) string // the headless drop's reason; nil for a user's file, which a headless job does not read
	}{
		{
			name: "certain plain opencode.json",
			prepare: func(t *testing.T, _ string) []string {
				return nil
			},
			want: "standin/global#high",
		},
		{
			name: "empty explicit file leaves certain global model",
			prepare: func(t *testing.T, _ string) []string {
				path := filepath.Join(t.TempDir(), "empty.json")
				writeConfigFile(t, filepath.Dir(path), filepath.Base(path), "")
				t.Setenv("OPENCODE_CONFIG", path)
				return nil
			},
			want: "standin/global#high",
		},
		{
			name: "certain unusable default still fails visibly",
			prepare: func(t *testing.T, _ string) []string {
				writeDefaultConfig(t, `{"model":"standin/unusable"}`)
				return nil
			},
			want: "standin/unusable#high",
		},
		{
			name: "OPENCODE_CONFIG_CONTENT model",
			prepare: func(t *testing.T, _ string) []string {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
				return nil
			},
			reason: func(string) string { return "OPENCODE_CONFIG_CONTENT model" },
		},
		{
			name: "agent brigada model in OPENCODE_CONFIG_CONTENT",
			prepare: func(t *testing.T, _ string) []string {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"agent":{"brigada":{"model":"standin/content-agent"}}}`)
				return nil
			},
			reason: func(string) string { return "OPENCODE_CONFIG_CONTENT agent.brigada.model" },
		},
		{
			name: "environment substitution in OPENCODE_CONFIG_CONTENT",
			prepare: func(t *testing.T, _ string) []string {
				t.Setenv("CONTENT_MODEL", "standin/content")
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"{env:CONTENT_MODEL}"}`)
				return nil
			},
			reason: func(string) string { return "OPENCODE_CONFIG_CONTENT model" },
		},
		{
			name: "agent brigada model in user config",
			prepare: func(t *testing.T, _ string) []string {
				writeDefaultConfig(t, `{"model":"standin/global","agent":{"brigada":{"model":"standin/agent"}}}`)
				return nil
			},
		},
		{
			name: "agent brigada markdown in user config",
			prepare: func(t *testing.T, _ string) []string {
				writeConfigFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode"), "agents/brigada.md", "---\nmodel: standin/agent\n---\n")
				return nil
			},
		},
		{
			name: "system opencode.json",
			prepare: func(t *testing.T, systemDir string) []string {
				writeConfigFile(t, systemDir, "opencode.json", `{"model":"standin/system"}`)
				return nil
			},
			reason: func(systemDir string) string { return filepath.Join(systemDir, "opencode.json") + ": model" },
		},
		{
			name: "system agent brigada.md",
			prepare: func(t *testing.T, systemDir string) []string {
				writeConfigFile(t, systemDir, "agent/brigada.md", "---\nmodel: standin/system-agent\n---\n")
				return nil
			},
			reason: func(systemDir string) string { return filepath.Join(systemDir, "agent", "brigada.md") + ": model" },
		},
		{
			name: "system agents brigada.md",
			prepare: func(t *testing.T, systemDir string) []string {
				writeConfigFile(t, systemDir, "agents/brigada.md", "---\nmodel: standin/system-agent\n---\n")
				return nil
			},
			reason: func(systemDir string) string { return filepath.Join(systemDir, "agents", "brigada.md") + ": model" },
		},
		{
			name: "file substitution",
			prepare: func(t *testing.T, _ string) []string {
				writeDefaultConfig(t, `{"model":"{file:model.txt}"}`)
				return nil
			},
		},
		{
			name: "unparseable later config",
			prepare: func(t *testing.T, _ string) []string {
				writeConfigFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode"), "opencode.jsonc", `{"model":`)
				return nil
			},
		},
		{
			name: "configured OPENCODE_CONFIG_CONTENT",
			prepare: func(t *testing.T, _ string) []string {
				return []string{`OPENCODE_CONFIG_CONTENT={"model":"standin/configured-content"}`}
			},
			reason: func(string) string { return "env.opencode.OPENCODE_CONFIG_CONTENT" },
		},
		{
			name: "configured OPENCODE_CONFIG_CONTENT without a model",
			prepare: func(t *testing.T, _ string) []string {
				return []string{`OPENCODE_CONFIG_CONTENT={"theme":"dark"}`}
			},
			reason: func(string) string { return "env.opencode.OPENCODE_CONFIG_CONTENT" },
		},
		{
			name: "configured XDG_CONFIG_HOME",
			prepare: func(t *testing.T, _ string) []string {
				dir := t.TempDir()
				writeConfigFile(t, dir, "opencode/opencode.json", `{"model":"standin/configured-xdg"}`)
				return []string{"XDG_CONFIG_HOME=" + dir}
			},
			reason: func(string) string { return "env.opencode.XDG_CONFIG_HOME" },
		},
		{
			name: "configured OPENCODE_CONFIG_DIR",
			prepare: func(t *testing.T, _ string) []string {
				dir := t.TempDir()
				writeConfigFile(t, dir, "opencode.json", `{"model":"standin/configured-dir"}`)
				return []string{"OPENCODE_CONFIG_DIR=" + dir}
			},
			reason: func(string) string { return "env.opencode.OPENCODE_CONFIG_DIR" },
		},
		{
			name: "configured HOME",
			prepare: func(t *testing.T, _ string) []string {
				dir := t.TempDir()
				writeConfigFile(t, dir, ".config/opencode/opencode.json", `{"model":"standin/configured-home"}`)
				return []string{"HOME=" + dir}
			},
			reason: func(string) string { return "env.opencode.HOME" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			home := brigadaConfigDir(t)
			clearOpencodeEnv(t)
			writeDefaultConfig(t, `{"model":"standin/global"}`)
			ad := &Adapter{systemConfigDir: t.TempDir()}
			job := adapter.Job{Prompt: "p", Model: DefaultModel, Effort: "high", Permission: "allow"}
			job.Env = tc.prepare(t, ad.systemConfigDir)

			// The headless job: no model named, never refused, whatever
			// the user's files say.
			cmd, err := ad.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatalf("Command: %v", err)
			}
			wantModelArgument(t, cmd.Args, "")
			assertIsolationHeld(t, cmd.Env, home)
			note := ""
			if tc.reason != nil {
				note = wantUncertainDropNote("high", tc.reason(ad.systemConfigDir))
			}
			if got, ok := commandNoteOf(ad, cmd, job); !ok || got != note {
				t.Errorf("headless CommandNote = %q, %v\nwant           %q", got, ok, note)
			}

			// The attach, the user's own session, reads the user's files.
			job.Kind = adapter.JobForeman
			job.MCPConfig = writeTurnConfig(t)
			chat, err := ad.AttachCommand(job, t.TempDir(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, chat.Args, tc.want)
		})
	}
}

func wantModelArgument(t *testing.T, args []string, want string) {
	t.Helper()
	at := slices.Index(args, "-m")
	if want == "" {
		if at >= 0 {
			t.Errorf("args = %q, want neither model nor effort", args)
		}
		for _, arg := range args {
			if strings.Contains(arg, "#high") {
				t.Errorf("args = %q, want the effort dropped", args)
			}
		}
		return
	}
	if at < 0 || at+1 >= len(args) || args[at+1] != want {
		t.Errorf("args = %q, want -m %s", args, want)
	}
}

func TestDefaultModelCertaintyGateGuards(t *testing.T) {
	t.Run("named model", func(t *testing.T) {
		stubCLI(t)
		clearOpencodeEnv(t)
		writeDefaultConfig(t, `{"model":`)
		t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
		ad := &Adapter{systemConfigDir: t.TempDir()}
		job := adapter.Job{Prompt: "p", Model: "named/model", Effort: "high", Permission: "allow"}
		cmd, err := ad.Command(job, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		wantModelArgument(t, cmd.Args, "named/model#high")
		job.Kind, job.MCPConfig = adapter.JobForeman, writeTurnConfig(t)
		chat, err := ad.AttachCommand(job, t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		wantModelArgument(t, chat.Args, "named/model#high")
	})
	t.Run("1.x", func(t *testing.T) {
		clearOpencodeEnv(t)
		writeDefaultConfig(t, `{"model":"standin/global"}`)
		ad := &Adapter{Binary: versionCLI(t, "echo 1.19.6", "-", ""), systemConfigDir: t.TempDir()}
		writeConfigFile(t, ad.systemConfigDir, "opencode.json", `{"model":"standin/system"}`)
		job := adapter.Job{Prompt: "p", Model: DefaultModel, Effort: "high", Permission: "allow"}
		configuredHome := t.TempDir()
		writeConfigFile(t, configuredHome, "opencode/opencode.json", `{"model":"standin/configured"}`)
		job.Env = []string{"XDG_CONFIG_HOME=" + configuredHome}
		cmd, err := ad.Command(job, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		// A 1.x keeps the permissive reading, no certainty gate, but reads
		// the directory Command names, brigada's: the user's global model
		// names no headless job, and without a model no variant rides.
		wantModelArgument(t, cmd.Args, "")
		if slices.Contains(cmd.Args, "--variant") {
			t.Errorf("1.x args = %q, want no variant without a model to carry it", cmd.Args)
		}
		job.Env = nil
		job.Kind, job.MCPConfig = adapter.JobForeman, writeTurnConfig(t)
		chat, err := ad.AttachCommand(job, t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		wantModelArgument(t, chat.Args, "standin/global")
		// A 1.x has no flag for the effort: the attach carries it in
		// brigada's agent block instead (attachOnV1).
		var agents map[string]map[string]json.RawMessage
		if err := json.Unmarshal(contentMap(t, chat.Env)["agent"], &agents); err != nil {
			t.Fatal(err)
		}
		if got := string(agents[brigadaAgent]["variant"]); got != `"high"` {
			t.Errorf("1.x attach: brigada's agent block carries variant %s, want high kept", got)
		}
	})
	for _, tc := range []struct{ name, content string }{
		{"no config", ""},
		{"no model key", `{"theme":"dark"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			clearOpencodeEnv(t)
			clearConfigEnv(t)
			if tc.content != "" {
				writeDefaultConfig(t, tc.content)
			}
			ad := &Adapter{systemConfigDir: t.TempDir()}
			job := adapter.Job{Prompt: "p", Model: DefaultModel, Effort: "high", Permission: "allow"}
			cmd, err := ad.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, cmd.Args, "")
			job.Kind, job.MCPConfig = adapter.JobForeman, writeTurnConfig(t)
			chat, err := ad.AttachCommand(job, t.TempDir(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, chat.Args, "")
		})
	}
}

func TestDefaultConfigEnvChangedIncludesContent(t *testing.T) {
	if !defaultConfigEnvChanged([]string{`OPENCODE_CONFIG_CONTENT={"theme":"dark"}`}) {
		t.Fatal("configured content must trigger the final-environment default-config check")
	}
}

func TestDefaultModelDecisionReportsUncertaintySource(t *testing.T) {
	ad := &Adapter{systemConfigDir: t.TempDir()}
	decision := ad.modelAndVariant(DefaultModel, "high", []string{`OPENCODE_CONFIG_CONTENT={"model":"standin/content"}`}, nil, false)
	if decision.model != "" || decision.variant != "" || decision.dropReason != "OPENCODE_CONFIG_CONTENT model" {
		t.Errorf("decision = %+v, want the content model named as the drop reason", decision)
	}
}
