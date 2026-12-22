package opencode

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

var droppedDefaultConfigs = []struct {
	name, content, detail string
}{
	{"invalid JSON", `{"model":"standin/scripted","provider":{"key":"topsecret9"}`, "not valid JSON"},
	{"non-string model", `{"model":42,"provider":{"key":"topsecret9"}}`, "model is not a string"},
	{"null model", `{"model":null,"provider":{"key":"topsecret9"}}`, "model is not a string"},
}

func writeDefaultConfig(t *testing.T, content string) string {
	t.Helper()
	clearConfigEnv(t)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json")
	writeConfigFile(t, filepath.Dir(filepath.Dir(path)), filepath.Join("opencode", "opencode.json"), content)
	return path
}

func wantDefaultConfigRefusal(t *testing.T, err error, path, detail string) {
	t.Helper()
	if err == nil {
		t.Fatal("no refusal")
	}
	var se *adapter.SettingError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a SettingError", err)
	}
	want := "correct the file; " + path + ": " + detail
	if se.Var != "OPENCODE_CONFIG" || se.Text != want {
		t.Errorf("refusal = %q, %q\nwant OPENCODE_CONFIG, %q", se.Var, se.Text, want)
	}
	if strings.Contains(se.Text, "topsecret9") {
		t.Errorf("the refusal prints the file's contents: %q", se.Text)
	}
}

// TestCommandIgnoresTheUsersDroppedDefaultConfig: a headless job reads no
// config file of the user's, so one the CLI would drop — invalid JSON, a
// non-string model — refuses it no longer: the command is built, names no
// model, and runs in the brigada-owned configuration directory, which
// holds neither that file nor anything of the user's. The attach, the
// user's own session, still reads the file and is still refused
// (TestAttachRefusesDroppedDefaultConfig).
func TestCommandIgnoresTheUsersDroppedDefaultConfig(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	for _, tc := range droppedDefaultConfigs {
		for _, model := range []string{"", DefaultModel} {
			t.Run(tc.name+"/"+model, func(t *testing.T) {
				path := writeDefaultConfig(t, tc.content)
				cmd, err := (&Adapter{}).Command(adapter.Job{Model: model, Permission: "allow"}, t.TempDir(), "")
				if err != nil {
					t.Fatalf("the user's dropped config refused a headless job: %v", err)
				}
				if cmd == nil {
					t.Fatal("no command was built")
				}
				wantModelArgument(t, cmd.Args, "")
				for _, kv := range cmd.Env {
					if strings.Contains(kv, path) {
						t.Errorf("the user's config file reached the headless job's environment: %s", kv)
					}
				}
				assertIsolationHeld(t, cmd.Env, home)
				assertBrigadaConfigDir(t, home)
			})
		}
	}
	if len(wayBackConfigFile) >= 40 {
		t.Fatal("the file-correction prefix must stay under 40 bytes")
	}
}

func TestAttachRefusesDroppedDefaultConfig(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	for _, tc := range droppedDefaultConfigs {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDefaultConfig(t, tc.content)
			chat := adapter.Job{Kind: adapter.JobForeman, Model: DefaultModel, MCPConfig: writeTurnConfig(t)}
			cmd, err := (&Adapter{}).AttachCommand(chat, t.TempDir(), "", "")
			if cmd != nil {
				t.Errorf("a command was built: %q", cmd.Args)
			}
			wantDefaultConfigRefusal(t, err, path, tc.detail)
			if strings.Contains(err.Error(), "agents reset") || strings.Contains(err.Error(), "restart") {
				t.Errorf("an attach needs only the file correction: %v", err)
			}
		})
	}
}

// TestDefaultConfigAcceptedFormsAndPrecedence: the attach, the user's own
// session, reads the user's config as the CLI does — a trailing comma,
// comments, an {env:...} substitution, the explicit file over the global
// ones, the later file over the earlier — and names the model it finds
// with the effort, or leaves both to the CLI where a source is uncertain.
// A headless job reads none of these files: it names no model in every
// case, and an invalid explicit file refuses it no more than a valid one.
func TestDefaultConfigAcceptedFormsAndPrecedence(t *testing.T) {
	stubCLI(t)
	tests := []struct {
		name, explicit, first, second, model string
	}{
		{name: "trailing comma", first: `{"model":"standin/scripted",}`, model: "standin/scripted#high"},
		{name: "comments", second: "// mine\n{\"model\":\"standin/scripted\" /* kept */}", model: "standin/scripted#high"},
		{name: "environment substitution", first: `{"model":"{env:PROBE_MODEL}"}`, model: "standin/scripted#high"},
		{name: "explicit file", explicit: `{"model":"standin/explicit"}`, model: "standin/explicit#high"},
		{name: "explicit file wins over global", explicit: `{"model":"standin/explicit"}`, first: `{"model":"standin/global"}`, model: "standin/explicit#high"},
		{name: "later file wins", first: `{"model":"standin/json"}`, second: `{"model":"standin/jsonc"}`, model: "standin/jsonc#high"},
		{name: "invalid later file makes the earlier model uncertain", first: `{"model":"standin/json"}`, second: `{"model":`},
		{name: "non-string later model keeps earlier model", first: `{"model":"standin/json"}`, second: `{"model":42}`, model: "standin/json#high"},
		{name: "null later model keeps earlier model", first: `{"model":"standin/json"}`, second: `{"model":null}`, model: "standin/json#high"},
		{name: "invalid explicit file makes global model uncertain", explicit: `{"model":`, first: `{"model":"standin/global"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearOpencodeEnv(t)
			clearConfigEnv(t)
			t.Setenv("PROBE_MODEL", "standin/scripted")
			dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
			if tc.first != "" {
				writeConfigFile(t, dir, "opencode.json", tc.first)
			}
			if tc.second != "" {
				writeConfigFile(t, dir, "opencode.jsonc", tc.second)
			}
			if tc.explicit != "" {
				path := filepath.Join(t.TempDir(), "explicit.json")
				writeConfigFile(t, filepath.Dir(path), filepath.Base(path), tc.explicit)
				t.Setenv("OPENCODE_CONFIG", path)
			}
			ad := &Adapter{systemConfigDir: t.TempDir()}
			// The headless job: none of the files is read.
			cmd, err := ad.Command(adapter.Job{Effort: "high", Permission: "allow"}, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, cmd.Args, "")
			// The attach reads them.
			chat, err := ad.AttachCommand(adapter.Job{Kind: adapter.JobForeman, Effort: "high", MCPConfig: writeTurnConfig(t)}, t.TempDir(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, chat.Args, tc.model)
		})
	}
}

func TestDefaultConfigGuards(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	t.Run("named model", func(t *testing.T) {
		writeDefaultConfig(t, `{"model":42}`)
		a := &Adapter{}
		cmd, err := a.Command(adapter.Job{Model: "named/model", Permission: "allow"}, t.TempDir(), "")
		if err != nil || !slices.Contains(cmd.Args, "named/model") {
			t.Errorf("cmd = %v, err = %v; want the named model", cmd, err)
		}
		chat := adapter.Job{Kind: adapter.JobForeman, Model: "named/model", MCPConfig: writeTurnConfig(t)}
		if _, err := a.AttachCommand(chat, t.TempDir(), "", ""); err != nil {
			t.Fatalf("named attach: %v", err)
		}
	})
	t.Run("1.x", func(t *testing.T) {
		writeDefaultConfig(t, `{"model":`)
		path := filepath.Join(os.Getenv("PATH"), "opencode")
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho 1.19.6\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := &Adapter{}
		if _, err := a.Command(adapter.Job{Model: DefaultModel, Permission: "allow"}, t.TempDir(), ""); err != nil {
			t.Fatal(err)
		}
		chat := adapter.Job{Kind: adapter.JobForeman, Model: DefaultModel, MCPConfig: writeTurnConfig(t)}
		if _, err := a.AttachCommand(chat, t.TempDir(), "", ""); err != nil {
			t.Fatalf("1.x attach: %v", err)
		}
	})
	for _, tc := range []struct{ name, content string }{
		{"no config", ""},
		{"no model key", `{"theme":"dark"}`},
		{"empty model", `{"model":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content != "" {
				writeDefaultConfig(t, tc.content)
			} else {
				clearConfigEnv(t)
			}
			if _, err := (&Adapter{}).Command(adapter.Job{Model: DefaultModel, Permission: "allow"}, t.TempDir(), ""); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("unreadable explicit config is the accepted gap", func(t *testing.T) {
		stubCLI(t)
		clearOpencodeEnv(t)
		clearConfigEnv(t)
		t.Setenv("OPENCODE_CONFIG", t.TempDir())
		ad := &Adapter{systemConfigDir: t.TempDir()}
		// The attach reads what it can and lets the run go on; a headless
		// job never names the file.
		if _, err := ad.Command(adapter.Job{Model: DefaultModel, Permission: "allow"}, t.TempDir(), ""); err != nil {
			t.Fatal(err)
		}
		chat := adapter.Job{Kind: adapter.JobForeman, Model: DefaultModel, MCPConfig: writeTurnConfig(t)}
		if _, err := ad.AttachCommand(chat, t.TempDir(), "", ""); err != nil {
			t.Fatalf("attach: %v", err)
		}
	})
	t.Run("config directory excludes platform and nested files", func(t *testing.T) {
		stubCLI(t)
		clearOpencodeEnv(t)
		clearConfigEnv(t)
		configDir := t.TempDir()
		t.Setenv("OPENCODE_CONFIG_DIR", configDir)
		writeConfigFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode"), "opencode.json", `{"model":"standin/platform"}`)
		writeConfigFile(t, configDir, filepath.Join(".opencode", "opencode.json"), `{"model":42}`)
		ad := &Adapter{systemConfigDir: t.TempDir()}
		cmd, err := ad.Command(adapter.Job{Effort: "high", Permission: "allow"}, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(cmd.Args, "-m") {
			t.Errorf("args = %q; a headless job reads neither file", cmd.Args)
		}
		// The attach reads the directory the variable names: neither the
		// platform directory nor a nested global file is a model source there.
		chat, err := ad.AttachCommand(adapter.Job{Kind: adapter.JobForeman, Effort: "high", MCPConfig: writeTurnConfig(t)}, t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(chat.Args, "-m") {
			t.Errorf("attach args = %q; the CLI reads neither the platform directory nor a nested global file here", chat.Args)
		}
	})
}

func TestMergeHarnessEnvRefusesConfiguredDroppedDefault(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	for _, tc := range droppedDefaultConfigs {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			path := filepath.Join(t.TempDir(), "configured.json")
			writeConfigFile(t, filepath.Dir(path), filepath.Base(path), tc.content)
			a := &Adapter{}
			job := adapter.Job{Model: DefaultModel, Permission: "allow"}
			cmd, err := a.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.MergeHarnessEnv(job, cmd.Env, []string{"OPENCODE_CONFIG=" + path})
			wantDefaultConfigRefusal(t, err, path, tc.detail)
		})
	}
}

func TestMergeHarnessEnvDefaultConfigGuards(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "configured.json")
	writeConfigFile(t, filepath.Dir(path), filepath.Base(path), `{"model":42}`)
	for _, tc := range []struct{ name, model, version string }{
		{"named model", "named/model", "opencode v2.4.2"},
		{"1.x", DefaultModel, "1.19.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := filepath.Join(os.Getenv("PATH"), "opencode")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\necho '"+tc.version+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			a := &Adapter{}
			job := adapter.Job{Model: tc.model, Permission: "allow"}
			cmd, err := a.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = a.MergeHarnessEnv(job, cmd.Env, []string{"OPENCODE_CONFIG=" + path}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
