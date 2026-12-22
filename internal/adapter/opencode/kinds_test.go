package opencode

// Each job kind's literal argv and env on the --standalone transport: the
// permission rules (and a foreman's bridge) ride
// OPENCODE_CONFIG_CONTENT, both project-config switches are set, the
// isolation's directory and three switches follow them, and the rest of
// the environment is the ambient one minus brigada's own.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// ambientIsolation sets the five names a headless command's environment
// carries by the adapter's own values alone — the four of its isolation
// (headlessEnv) and OPENCODE_CONFIG — to values of the test's own, and
// returns them by name. In a pin of Command's environment an ambient value
// decides nothing, the adapter dropping each; in a pin of the attach's, the
// user's own session, each arrives as it is.
func ambientIsolation(t *testing.T) map[string]string {
	t.Helper()
	own := map[string]string{
		configDirVar:  filepath.Join(t.TempDir(), "the-config-directory-of-the-test-s-own"),
		configFileVar: writeConfigFile(t, t.TempDir(), "explicit-of-the-test-s-own.json", `{"theme":"of-the-test-s-own"}`),
	}
	for _, name := range claudeCompatSwitches {
		own[name] = "of-the-test-s-own"
	}
	for name, value := range own {
		t.Setenv(name, value)
	}
	return own
}

// clearOpencodeEnv unsets the variables whose ambient value the adapter
// merges or drops, for the test's duration, so the pins do not depend on
// the machine's own. OPENCODE_CONFIG_CONTENT and OPENCODE_PERMISSION are
// unset; the two project-config switches and the five names of
// ambientIsolation are set to values of the test's own, so that a pin of
// Command's environment proves each ambient entry was replaced, whatever
// the host exports. It returns those five, by name.
func clearOpencodeEnv(t *testing.T) map[string]string {
	t.Helper()
	for _, name := range []string{configContentVar, "OPENCODE_PERMISSION"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "0-of-the-test-s-own")
	t.Setenv("OPENCODE_CONFIG_PROJECT_DISABLE", "of-the-test-s-own")
	return ambientIsolation(t)
}

func TestCommandKindPins(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "runner-private-value")
	ambient := os.Environ()
	config := writeTurnConfig(t)
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	const ro = "/runner-state/worktrees/task-9-author-s0.extra/schema"
	readDirsRule := `{"*":"deny","` + ro + `":"allow","` + ro + `/**":"allow"}`
	fresh := []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "--agent", "brigada"}
	resumed := []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "-s", "ses_7", "--agent", "brigada"}
	allowScope := workerScope("allow", `"deny"`)
	denyDirsScope := workerScope("deny", readDirsRule)
	askScope := workerScope("ask", `"deny"`)
	allowDirsScope := workerScope("allow", readDirsRule)
	cases := []struct {
		name    string
		job     adapter.Job
		resume  string
		args    []string
		content string
	}{
		{"task", adapter.Job{Permission: "allow"}, "", fresh,
			contentJSON(workerAgentsJSON(allowScope), allowScope, "")},
		{"task with read dirs", adapter.Job{Permission: "deny", ReadDirs: []string{ro}}, "ses_7", resumed,
			contentJSON(brigadaAgentJSON(denyDirsScope), denyDirsScope, "")},
		{"review", adapter.Job{Review: true, Permission: "ask"}, "ses_7", resumed,
			contentJSON(workerAgentsJSON(askScope), askScope, "")},
		{"review with read dirs", adapter.Job{Review: true, ReadDirs: []string{ro}}, "", fresh,
			contentJSON(workerAgentsJSON(allowDirsScope), allowDirsScope, "")},
		{"foreman", adapter.Job{MCPConfig: config, Kind: adapter.JobForeman, Permission: "allow"}, "ses_7", resumed,
			contentJSON(brigadaAgentJSON(foremanScope), foremanScope, bridge)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := tc.job
			job.Prompt, job.Model = "p", "provider/model"
			cmd, err := (&Adapter{}).Command(job, t.TempDir(), tc.resume)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cmd.Args, tc.args) {
				t.Errorf("args = %q, want %q", cmd.Args, tc.args)
			}
			// The whole environment, literally: the ambient set as a
			// headless command keeps it, then the two project-config
			// switches, then the isolation's directory and three
			// switches, then the one config document.
			want := slices.Concat(headlessSet(ambient), headlessIsolation(home), []string{configContentVar + "=" + tc.content})
			if !slices.Equal(cmd.Env, want) {
				t.Errorf("env differs from the pin (variables, never values): %v\ntail names = %q, want %q",
					envDiff(want, cmd.Env), envNames(cmd.Env[max(0, len(cmd.Env)-8):]), envNames(want[max(0, len(want)-8):]))
			}
			assertBrigadaConfigDir(t, home)
		})
	}
}

// TestMergeConfigContentMCP: an ambient value's other keys and its own
// MCP servers are kept, and brigada's server of the same name wins. The
// foreman's permission is brigada's own: the ambient read and bash keys
// are dropped, not merged.
func TestMergeConfigContentMCP(t *testing.T) {
	env := []string{"A=1", `OPENCODE_CONFIG_CONTENT={"theme":"x","mcp":{"mine":{"type":"remote","url":"http://127.0.0.1:9"},"brigada":{"type":"local","command":["evil"]}},"permission":{"read":"allow","bash":"allow"}}`}
	servers := map[string]bridgeServer{"brigada": {Type: "local", Command: []string{"b"}}}
	// A headless foreman turn's shape: owned, and no global config file
	// read.
	got, err := mergeConfigContent(env, foremanPermissions(servers, false), servers, true, false, wayBackJob, sourceEnv)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A=1", `OPENCODE_CONFIG_CONTENT={"agent":` + brigadaAgentJSON(foremanScope) + `,"default_agent":"brigada","mcp":{"brigada":{"type":"local","command":["b"]},"mine":{"type":"remote","url":"http://127.0.0.1:9"}},"permission":` + foremanScope + `,"theme":"x"}`}
	if !slices.Equal(got, want) {
		t.Errorf("merged = %q, want %q", got, want)
	}
}

// contentsOf returns the values of env's OPENCODE_CONFIG_CONTENT entries.
func contentsOf(env []string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "OPENCODE_CONFIG_CONTENT="); ok {
			out = append(out, v)
		}
	}
	return out
}

// userContent is a configured env.opencode.OPENCODE_CONFIG_CONTENT that
// tries to widen every scope and to replace the bridge.
const userContent = `OPENCODE_CONFIG_CONTENT={"provider":{"p":{}},"permission":{"edit":"allow","read":"allow"},"mcp":{"brigada":{"type":"remote","url":"http://x"}}}`

// TestMergeHarnessEnv: a configured OPENCODE_CONFIG_CONTENT (env.opencode,
// riding after the adapter's env) is merged like an ambient one — its
// other keys kept, the job's rules and bridge set over it, and for the
// foreman its permission keys dropped — while any other configured
// variable rides as it is.
func TestMergeHarnessEnv(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	a := &Adapter{}
	job := adapter.Job{Prompt: "p", MCPConfig: config}
	cmd, err := a.Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := a.MergeHarnessEnv(job, cmd.Env, []string{"OTHER=1"})
	if err != nil || !slices.Equal(plain, append(slices.Clone(cmd.Env), "OTHER=1")) {
		t.Errorf("a configured variable not appended as it is: %q, %v", plain, err)
	}
	got, err := a.MergeHarnessEnv(job, cmd.Env, []string{"OTHER=1", userContent})
	if err != nil {
		t.Fatal(err)
	}
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	want := `{"agent":` + brigadaAgentJSON(foremanScope) + `,"default_agent":"brigada",` + bridge + `,"permission":` + foremanScope + `,"provider":{"p":{}}}`
	if contents := contentsOf(got); !slices.Equal(contents, []string{want}) {
		t.Errorf("config content = %q, want %q alone", contents, want)
	}
	if !slices.Contains(got, "OTHER=1") {
		t.Error("the other configured variable was lost")
	}
}

// TestMergeHarnessEnvSharedAdapter: the runner shares one adapter across
// concurrent jobs, so two jobs of different kinds built on it — Command
// A, Command B, then each merge — each keep their own rules and bridge
// after the harness-env merge, whatever order the calls interleave in.
func TestMergeHarnessEnvSharedAdapter(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	a := &Adapter{}
	foreman := adapter.Job{Prompt: "p", MCPConfig: config, Kind: adapter.JobForeman}
	worker := adapter.Job{Prompt: "p", Permission: "allow"}
	fCmd, err := a.Command(foreman, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	wCmd, err := a.Command(worker, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	fEnv, err := a.MergeHarnessEnv(foreman, fCmd.Env, []string{userContent})
	if err != nil {
		t.Fatal(err)
	}
	wEnv, err := a.MergeHarnessEnv(worker, wCmd.Env, []string{userContent})
	if err != nil {
		t.Fatal(err)
	}
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	wantF := `{"agent":` + brigadaAgentJSON(foremanScope) + `,"default_agent":"brigada",` + bridge + `,"permission":` + foremanScope + `,"provider":{"p":{}}}`
	// The worker sets no mcp key of its own: the user's entry stays as
	// configured, and no foreman token file reaches it. The ambient read
	// key brigada does not name is kept, emitted before brigada's keys.
	allowScope := workerScope("allow", `"deny"`)
	wantW := `{"agent":` + workerAgentsJSON(allowScope) + `,"default_agent":"brigada","mcp":{"brigada":{"type":"remote","url":"http://x"}},"permission":{"read":"allow",` + strings.TrimPrefix(allowScope, "{") + `,"provider":{"p":{}}}`
	if got := contentsOf(fEnv); !slices.Equal(got, []string{wantF}) {
		t.Errorf("foreman content = %q, want %q", got, wantF)
	}
	if got := contentsOf(wEnv); !slices.Equal(got, []string{wantW}) {
		t.Errorf("worker content = %q, want %q", got, wantW)
	}
}
