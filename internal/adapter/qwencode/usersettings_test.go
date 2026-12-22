package qwencode

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// No test here runs qwen: Command is built and inspected, under a home
// directory of the test's own. The package has no isolating TestMain (its
// qwenlive tests run the signed-in CLI under the real home), so a test that
// reaches the user's settings directory points HOME and the variables the
// adapter resolves it through where it needs them.

// authType is what a subscription login leaves in the user's settings
// (1.0.0-preview.2 writes qwen-subscription), and authSettings the
// --settings object that carries it to a job.
const (
	authType     = "qwen-subscription"
	authSettings = `{"security":{"auth":{"selectedType":"qwen-subscription"}}}`
)

// qwenDirVars are the variables, beside HOME, the adapter resolves the
// user's settings directory through, as the CLI does.
var qwenDirVars = []string{"QWEN_CONFIG_DIR", "QWEN_CLI_HOME", "QWEN_CONFIG_DIR_NAME"}

// unsetenv removes name from the environment for the rest of the test.
func unsetenv(t *testing.T, name string) {
	t.Helper()
	old, ok := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if ok {
			os.Setenv(name, old)
		}
	})
}

// isolateQwenHome points HOME at a directory of the test's own and unsets
// qwenDirVars, so the host's never reach the test. It returns the user's
// settings directory under that home, ~/.qwen, not yet created.
func isolateQwenHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range qwenDirVars {
		unsetenv(t, name)
	}
	return filepath.Join(home, ".qwen")
}

// personalMarkers each name what one file of a user's config directory
// holds; a command that read any of them carries it.
var personalMarkers = []string{
	"personal-hook-marker", "personal-allow-marker", "personal-server-marker",
	"personal-model-marker", "personal-env-marker", "personal-instruction-marker",
	"personal-skill-marker", "personal-agent-marker", "personal-plugin-marker",
	"personal-signin-marker",
}

// plantPersonalConfig writes what a user's ~/.qwen holds: the settings file,
// with the sign-in's auth type beside a hook, a model and personal entries;
// the .env beside it; the context file, a skill, an agent and a plugin; and
// the sign-in itself.
func plantPersonalConfig(t *testing.T, configDir string) {
	t.Helper()
	files := map[string]string{
		"settings.json": `{
  "security": {"auth": {"selectedType": "` + authType + `"}},
  "model": {"name": "personal-model-marker"},
  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "personal-hook-marker"}]}]},
  "permissions": {"allow": ["personal-allow-marker"]},
  "mcpServers": {"personal": {"command": "personal-server-marker"}}
}`,
		".env":                     "DASHSCOPE_API_KEY=personal-env-marker\n",
		"AGENTS.md":                "# Personal instructions\npersonal-instruction-marker\n",
		"skills/personal/SKILL.md": "---\nname: personal\ndescription: personal-skill-marker\n",
		"agents/personal.md":       "---\nname: personal\ndescription: personal-agent-marker\n",
		"plugins/personal/.qwen-plugin/plugin.json": `{"name": "personal-plugin-marker"}`,
		"oauth_creds.json":                          `{"access_token":"personal-signin-marker"}`,
	}
	for name, body := range files {
		path := filepath.Join(configDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// writeUserSettings writes the user's settings file into configDir.
func writeUserSettings(t *testing.T, configDir, body string) {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// envEntry is the last value env gives name: the one a process keeps.
func envEntry(env []string, name string) (string, bool) {
	prefix := name + "="
	var value string
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			value, found = strings.TrimPrefix(kv, prefix), true
		}
	}
	return value, found
}

// assertEnv fails unless env holds name=value.
func assertEnv(t *testing.T, env []string, name, value string) {
	t.Helper()
	if got, ok := envEntry(env, name); !ok || got != value {
		t.Errorf("env %s = %q, set %v; want %q", name, got, ok, value)
	}
}

// assertNoPersonalMarker fails when an argument or an environment entry of
// cmd carries a marker of the user's files.
func assertNoPersonalMarker(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	for _, part := range append(slices.Clone(cmd.Args), cmd.Env...) {
		for _, marker := range personalMarkers {
			if strings.Contains(part, marker) {
				t.Errorf("the command carries %q, read from the user's config: %q", marker, part)
			}
		}
	}
}

// assertHeadlessIsolation is what the two proofs below check of the command
// Command builds for job under a home holding the user's whole config
// directory: want is its whole argv, and the environment is read after it.
func assertHeadlessIsolation(t *testing.T, job adapter.Job, want []string) {
	t.Helper()
	configDir := isolateQwenHome(t)
	plantPersonalConfig(t, configDir)
	cmd, err := (&Adapter{}).Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cmd.Args[1:], want) {
		t.Errorf("args = %q, want %q", cmd.Args[1:], want)
	}
	assertNoPersonalMarker(t, cmd)
	// An env.qwen-code.DASHSCOPE_API_KEY value still arrives.
	assertEnv(t, cmd.Env, "DASHSCOPE_API_KEY", "configured-key")
	// The user's directory stays the CLI's own: nothing moves the login.
	assertEnv(t, cmd.Env, "HOME", filepath.Dir(configDir))
	for _, name := range qwenDirVars {
		if _, ok := envEntry(cmd.Env, name); ok {
			t.Errorf("the environment sets %s", name)
		}
	}
	// The sign-in is left where the CLI reads it.
	if _, err := os.Stat(filepath.Join(configDir, "oauth_creds.json")); err != nil {
		t.Errorf("the sign-in is not where the CLI reads it: %v", err)
	}
}

// TestHeadlessCommandLoadsNoPersonalConfig: a worker's command loads no
// settings file. The command carries --setting-sources with an empty value
// and a --settings object holding only the auth type.
func TestHeadlessCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	want := []string{"-p", "-o", "stream-json", "--dangerously-skip-permissions", "--setting-sources", "", "--settings", authSettings}
	assertHeadlessIsolation(t, adapter.Job{Prompt: "p", Env: []string{"DASHSCOPE_API_KEY=configured-key"}}, want)
}

// TestForemanTurnCommandLoadsNoPersonalConfig: the same for the foreman's
// headless turn, which keeps its own flags beside.
func TestForemanTurnCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	mcpConfig := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(mcpConfig, []byte(`{"mcpServers":{"brigada":{"command":"brigada","args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"-p", "-o", "stream-json", "--dangerously-skip-permissions", "--setting-sources", "", "--settings", authSettings, "--mcp-config", mcpConfig, "--strict-mcp-config"}
	assertHeadlessIsolation(t, adapter.Job{Kind: adapter.JobForeman, Prompt: "p", MCPConfig: mcpConfig, Env: []string{"DASHSCOPE_API_KEY=configured-key"}}, want)
}

// TestHeadlessCommandSettingsByJob: the --settings object holds the auth
// type only when the user's file has it and the model only when the job
// names one; with neither the command carries no --settings at all, and
// --setting-sources with an empty value stays whatever there is to carry.
func TestHeadlessCommandSettingsByJob(t *testing.T) {
	stubCLI(t)
	configDir := isolateQwenHome(t)
	const (
		model = "qwen3.8-max"
		file  = `{"security":{"auth":{"selectedType":"` + authType + `"}}`
	)
	base := []string{"-p", "-o", "stream-json"}
	skip := []string{"--dangerously-skip-permissions", "--setting-sources", ""}
	none := func() []string { return append(slicesClone(base), skip...) }
	withModel := func(settings string) []string {
		return append(append(slicesClone(base), "-m", model), append(slicesClone(skip), "--settings", settings)...)
	}
	cases := []struct {
		name     string
		settings string // the user's settings file; "" leaves none
		job      adapter.Job
		want     []string
	}{
		{"no file and no model", "", adapter.Job{Prompt: "p"}, none()},
		{"a file without the auth type", `{"model":{"name":"personal-model-marker"},"hooks":{"PreToolUse":[]}}`, adapter.Job{Prompt: "p"}, none()},
		{"an empty auth type", `{"security":{"auth":{"selectedType":""}}}`, adapter.Job{Prompt: "p"}, none()},
		{"a file that is not JSON", `{not json`, adapter.Job{Prompt: "p"}, none()},
		{"the auth type", file + `,"hooks":{"PreToolUse":[]}}`, adapter.Job{Prompt: "p"},
			append(none(), "--settings", authSettings)},
		{"a model and no file", "", adapter.Job{Prompt: "p", Model: model}, withModel(`{"model":{"name":"qwen3.8-max"}}`)},
		{"the auth type and a model", file + `,"model":{"name":"personal-model-marker"}}`, adapter.Job{Prompt: "p", Model: model},
			withModel(`{"security":{"auth":{"selectedType":"qwen-subscription"}},"model":{"name":"qwen3.8-max"}}`)},
		{"the default model adds nothing", file + `}`, adapter.Job{Prompt: "p", Model: DefaultModel},
			append(none(), "--settings", authSettings)},
		{"a review runs on the same path", file + `}`, adapter.Job{Prompt: "p", Review: true, Permission: "accept_edits", Model: model},
			[]string{"-p", "-o", "stream-json", "-m", model, "--permission-mode", "accept_edits", "--setting-sources", "", "--settings", `{"security":{"auth":{"selectedType":"qwen-subscription"}},"model":{"name":"qwen3.8-max"}}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.RemoveAll(configDir); err != nil {
				t.Fatal(err)
			}
			if tc.settings != "" {
				writeUserSettings(t, configDir, tc.settings)
			}
			cmd, err := (&Adapter{}).Command(tc.job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cmd.Args[1:], tc.want) {
				t.Errorf("args = %q, want %q", cmd.Args[1:], tc.want)
			}
		})
	}
}

// TestCommandReadsRelocatedUserSettings: the adapter reads the file the CLI
// reads, wherever the user moved it: QWEN_CONFIG_DIR, else QWEN_CLI_HOME or
// HOME under QWEN_CONFIG_DIR_NAME. The home's own file names the
// subscription in every case, so another value proves the move.
func TestCommandReadsRelocatedUserSettings(t *testing.T) {
	stubCLI(t)
	configDir := isolateQwenHome(t)
	workdir, configured := t.TempDir(), t.TempDir()
	withAuth := func(auth string) string {
		return `{"security":{"auth":{"selectedType":"` + auth + `"}}}`
	}
	writeUserSettings(t, configDir, withAuth(authType))
	writeUserSettings(t, configured, withAuth("openai"))
	cases := []struct {
		name    string
		auth    string // the auth type the command must carry; "" none
		ambient func(t *testing.T)
		jobEnv  []string
	}{
		{"HOME alone", authType, nil, nil},
		{"QWEN_CONFIG_DIR", "qoder-oauth", func(t *testing.T) {
			dir := t.TempDir()
			writeUserSettings(t, dir, withAuth("qoder-oauth"))
			t.Setenv("QWEN_CONFIG_DIR", dir)
		}, nil},
		{"a relative QWEN_CONFIG_DIR joins the workdir", "qoder-oauth", func(t *testing.T) {
			writeUserSettings(t, filepath.Join(workdir, "moved"), withAuth("qoder-oauth"))
			t.Setenv("QWEN_CONFIG_DIR", "moved")
		}, nil},
		{"a QWEN_CONFIG_DIR holding no file reads nothing", "", func(t *testing.T) {
			t.Setenv("QWEN_CONFIG_DIR", t.TempDir())
		}, nil},
		{"QWEN_CLI_HOME", "openai", func(t *testing.T) {
			home := t.TempDir()
			writeUserSettings(t, filepath.Join(home, ".qwen"), withAuth("openai"))
			t.Setenv("QWEN_CLI_HOME", home)
		}, nil},
		{"QWEN_CONFIG_DIR_NAME", "openai", func(t *testing.T) {
			writeUserSettings(t, filepath.Join(filepath.Dir(configDir), ".elsewhere"), withAuth("openai"))
			t.Setenv("QWEN_CONFIG_DIR_NAME", ".elsewhere")
		}, nil},
		{"env.qwen-code.QWEN_CONFIG_DIR over the ambient one", "openai", func(t *testing.T) {
			t.Setenv("QWEN_CONFIG_DIR", t.TempDir())
		}, []string{"QWEN_CONFIG_DIR=" + configured}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ambient != nil {
				tc.ambient(t)
			}
			cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Env: tc.jobEnv}, workdir, "")
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"-p", "-o", "stream-json", "--dangerously-skip-permissions", "--setting-sources", ""}
			if tc.auth != "" {
				want = append(want, "--settings", withAuth(tc.auth))
			}
			if !reflect.DeepEqual(cmd.Args[1:], want) {
				t.Errorf("args = %q, want %q", cmd.Args[1:], want)
			}
		})
	}
}

// TestUserSettingsPath: the user's settings file is where the CLI looks
// for it, variable by variable, and nowhere when no directory is named.
func TestUserSettingsPath(t *testing.T) {
	cases := []struct {
		name    string
		env     []string
		workdir string
		want    string
	}{
		{"nothing named", []string{"PATH=/bin"}, "/w", ""},
		{"HOME", []string{"HOME=/h"}, "/w", "/h/.qwen/settings.json"},
		{"a relative HOME joins the workdir", []string{"HOME=h"}, "/w", "/w/h/.qwen/settings.json"},
		{"QWEN_CONFIG_DIR", []string{"HOME=/h", "QWEN_CONFIG_DIR=/c"}, "/w", "/c/settings.json"},
		{"a relative QWEN_CONFIG_DIR joins the workdir", []string{"HOME=/h", "QWEN_CONFIG_DIR=c"}, "/w", "/w/c/settings.json"},
		{"QWEN_CONFIG_DIR over the others", []string{"HOME=/h", "QWEN_CLI_HOME=/l", "QWEN_CONFIG_DIR_NAME=.n", "QWEN_CONFIG_DIR=/c"}, "/w", "/c/settings.json"},
		{"QWEN_CLI_HOME", []string{"HOME=/h", "QWEN_CLI_HOME=/l"}, "/w", "/l/.qwen/settings.json"},
		{"QWEN_CONFIG_DIR_NAME", []string{"HOME=/h", "QWEN_CONFIG_DIR_NAME=.n"}, "/w", "/h/.n/settings.json"},
		{"QWEN_CONFIG_DIR_NAME under QWEN_CLI_HOME", []string{"HOME=/h", "QWEN_CLI_HOME=/l", "QWEN_CONFIG_DIR_NAME=.n"}, "/w", "/l/.n/settings.json"},
		{"a QWEN_CONFIG_DIR_NAME of dot is no name", []string{"HOME=/h", "QWEN_CONFIG_DIR_NAME=."}, "/w", "/h/.qwen/settings.json"},
		{"a QWEN_CONFIG_DIR_NAME of dot-dot is no name", []string{"HOME=/h", "QWEN_CONFIG_DIR_NAME=.."}, "/w", "/h/.qwen/settings.json"},
		{"a QWEN_CONFIG_DIR_NAME with a separator is no name", []string{"HOME=/h", "QWEN_CONFIG_DIR_NAME=a/b"}, "/w", "/h/.qwen/settings.json"},
		{"an empty QWEN_CONFIG_DIR is none", []string{"HOME=/h", "QWEN_CONFIG_DIR="}, "/w", "/h/.qwen/settings.json"},
		{"an empty HOME and no QWEN_CLI_HOME", []string{"HOME="}, "/w", ""},
		{"the last entry of a name wins", []string{"HOME=/h", "QWEN_CONFIG_DIR=/a", "QWEN_CONFIG_DIR=/b"}, "/w", "/b/settings.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := userSettingsPath(tc.env, tc.workdir); got != tc.want {
				t.Errorf("userSettingsPath(%q, %q) = %q, want %q", tc.env, tc.workdir, got, tc.want)
			}
		})
	}
}

// TestUserAuthType: the auth type is read from a settings file as the CLI
// reads one, strict JSON or JSON with comments, and from nothing else.
func TestUserAuthType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	const plain = `{"security":{"auth":{"selectedType":"qwen-subscription"}}}`
	cases := []struct {
		name string
		body string
		want string
	}{
		{"plain JSON", plain, "qwen-subscription"},
		{"a byte-order mark", "\xEF\xBB\xBF" + plain, "qwen-subscription"},
		{"line comments", "// the login\n{\n  \"security\": { // qwen writes it\n    \"auth\": {\"selectedType\": \"qwen-subscription\"} // trailing\n  }\n}\n", "qwen-subscription"},
		{"block comments", "{/* a\n   block */ \"security\": {\"auth\": {\"selectedType\": /* here */ \"qwen-subscription\"}}}", "qwen-subscription"},
		{"comments after a byte-order mark", "\xEF\xBB\xBF" + "/* header */" + plain, "qwen-subscription"},
		{"a comment marker inside a string", `{"security":{"auth":{"selectedType":"qwen-subscription"}},"theme":"// not a comment /* nor this */"}`, "qwen-subscription"},
		{"an escaped quote inside a string", `{"security":{"auth":{"selectedType":"qwen-subscription"}},"text":"say \"hi\" // still the string"}`, "qwen-subscription"},
		{"no key", `{"security":{"auth":{}},"model":{"name":"m"}}`, ""},
		{"an empty value", `{"security":{"auth":{"selectedType":""}}}`, ""},
		{"the key at another depth", `{"security":{"selectedType":"openai"}}`, ""},
		{"not an object", `["qwen-subscription"]`, ""},
		{"not JSON", `{not json`, ""},
		{"a non-string value", `{"security":{"auth":{"selectedType":7}}}`, ""},
		{"a comment inside a value", `{"security":{"auth":{"selectedType":"qwen-sub"/* x */"scription"}}}`, ""},
		{"an unterminated string", `{"security":{"auth":{"selectedType":"qwen-subscription`, ""},
		{"an unterminated comment", `{"security":/* never closed "auth":{"selectedType":"openai"}}`, ""},
		{"an empty file", ``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := userAuthType(path); got != tc.want {
				t.Errorf("userAuthType = %q, want %q", got, tc.want)
			}
		})
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if userAuthType(path) != "" || userAuthType("") != "" {
		t.Error("an absent file or path reads as an auth type")
	}
}
