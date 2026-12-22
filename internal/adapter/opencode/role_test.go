package opencode

// A foreman turn's scope: the bridge and brigada's owned permission
// block, pinned for the shared session-turn path.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// permissionOf returns the permission key of the command's
// OPENCODE_CONFIG_CONTENT, as the JSON the CLI reads; "" when absent.
func permissionOf(env []string) string {
	var content map[string]json.RawMessage
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "OPENCODE_CONFIG_CONTENT="); ok {
			_ = json.Unmarshal([]byte(v), &content)
		}
	}
	return string(content["permission"])
}

// TestCommandForemanScope pins the foreman turn's argv and permission
// block, with or without the foreman kind set, and that the turn runs in
// the brigada-owned configuration directory: the headless isolation holds
// for a foreman as it does for a worker.
func TestCommandForemanScope(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	config := writeTurnConfig(t)
	dir := t.TempDir()
	build := func(job adapter.Job) ([]string, []string) {
		t.Helper()
		cmd, err := (&Adapter{}).Command(job, dir, "ses_1")
		if err != nil {
			t.Fatal(err)
		}
		return cmd.Args, cmd.Env
	}
	fArgs, fEnv := build(adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: config})
	if want := []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "-s", "ses_1", "--agent", "brigada"}; !slices.Equal(fArgs, want) {
		t.Errorf("foreman args = %q, want %q", fArgs, want)
	}
	if got := permissionOf(fEnv); got != foremanScope {
		t.Errorf("foreman permission = %q, want %q", got, foremanScope)
	}
	args, env := build(adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: config, Kind: adapter.JobForeman})
	if !slices.Equal(args, fArgs) || !slices.Equal(env, fEnv) {
		t.Errorf("foreman-kind job: not the foreman's command")
	}
	assertIsolationHeld(t, fEnv, home)
	assertBrigadaConfigDir(t, home)
}
