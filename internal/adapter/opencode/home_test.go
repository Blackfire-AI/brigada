package opencode

// The isolation of a repository job from the user's own opencode
// configuration: a headless job — a worker, a fix, a review, a plan review
// and a foreman turn alike — runs in a brigada-owned configuration
// directory and loads none of the user's global config, and the
// interactive attach is the user's own session. No test here runs the
// opencode binary: the commands are built and inspected.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachCommandIsTheUsersOwnSession pins that the interactive attach
// is the user's own session: the CLI's own arguments, and an environment
// that keeps every ambient value — the runner's set minus brigada's share,
// with both project-config switches set, plus job.Env — and adds none of
// the adapter's isolation. The five names a headless command's environment
// carries by the adapter's own values — OPENCODE_CONFIG_DIR, the three
// switches and OPENCODE_CONFIG — are set to values of the test's own, so
// the ambient value, set or unset, decides nothing: the attach's
// environment carries exactly those, and no harness home is made for it.
func TestAttachCommandIsTheUsersOwnSession(t *testing.T) {
	stubCLI(t)
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	own := clearOpencodeEnv(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	config := writeTurnConfig(t)
	job := adapter.Job{Prompt: "the opening prompt", Model: "provider/model", MCPConfig: config, Env: []string{"JOB_VARIABLE=of-the-job"}}
	dir := t.TempDir()
	ambient := os.Environ()
	cmd, err := (&Adapter{}).AttachCommand(job, dir, "ses_9", "minted-9")
	if err != nil {
		t.Fatalf("AttachCommand: %v", err)
	}
	if want := []string{"opencode", "mini", "--standalone", "-s", "ses_9", "--agent", "brigada", "-m", "provider/model", "--prompt", "the opening prompt"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != dir {
		t.Errorf("Dir = %q, want %q", cmd.Dir, dir)
	}
	// Every ambient value kept, brigada's share out, the two switches set,
	// job.Env appended, PWD naming the checkout, the one config document
	// last: computed here, on no function of the adapter's. The chat keeps
	// the question tool, and the bridge rides the document as a headless
	// foreman turn carries it.
	chatScope := ownedScope(`"deny"`, `"deny"`, "allow")
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	dropped := []string{"OPENCODE_PERMISSION", "OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE", "PWD", "OLDPWD", configContentVar}
	want := make([]string, 0, len(ambient))
	for _, kv := range ambient {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "BRIGADA_") && !slices.Contains(dropped, name) {
			want = append(want, kv)
		}
	}
	want = slices.Concat(want,
		[]string{"OPENCODE_DISABLE_PROJECT_CONFIG=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1"}, job.Env,
		[]string{"PWD=" + dir, configContentVar + "=" + contentJSON(brigadaAgentJSON(chatScope), chatScope, bridge)})
	if !slices.Equal(cmd.Env, want) {
		t.Errorf("the attach's environment differs from the pin (variables, never values): %v", envDiff(want, cmd.Env))
	}
	for name, value := range own {
		if got := envValues(cmd.Env, name); !slices.Equal(got, []string{value}) {
			t.Errorf("%s entries = %d in the attach's environment, want the test's own ambient value alone", name, len(got))
		}
	}
	if got := envValues(cmd.Env, "JOB_VARIABLE"); !slices.Equal(got, []string{"of-the-job"}) {
		t.Errorf("JOB_VARIABLE entries = %d, want the job's own alone", len(got))
	}
	if _, err := os.Stat(filepath.Join(cache, "brigada")); err == nil {
		t.Errorf("the attach made a harness home under the cache: %s", filepath.Join(cache, "brigada"))
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// TestHeadlessCommandLoadsNoPersonalConfig: with the user's own
// configuration planted under a home of the test's own — ~/.config/opencode/
// opencode.json naming a plugin and a default model, that directory's
// AGENTS.md, ~/.claude/CLAUDE.md, a skill under ~/.claude/skills and one
// under ~/.agents/skills — a worker's command carries OPENCODE_CONFIG_DIR
// naming the brigada-owned directory, empty, and the three switches that
// keep the ~/.claude compatibility files out, while the ambient
// OPENCODE_CONFIG, a file of the test's own, is dropped: the CLI is given
// no path to any of it, and the user's default model is not chosen, an
// effort without model= naming no model. What the isolation owes the
// sign-in is pinned: an auth.json planted as $XDG_DATA_HOME/opencode/
// auth.json stays where the CLI reads it, the data directory and a
// provider variable arriving untouched and the planted files left as they
// were. The configured channel stays open the way the runner applies it,
// through MergeHarnessEnv: a configured OPENCODE_CONFIG_CONTENT is merged
// under brigada's rules and another configured variable rides as it is,
// while the four variables stay as Command set them.
func TestHeadlessCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	user := plantUserConfig(t)
	clearOpencodeEnv(t)
	const (
		key    = "a-provider-key-of-the-test-s-own"
		signin = `{"standin":"a-sign-in-of-the-test-s-own"}`
	)
	data := t.TempDir()
	auth := writeConfigFile(t, data, filepath.Join("opencode", "auth.json"), signin)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("STANDIN_API_KEY", key)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	before := snapshot(t, user)
	ambient := os.Environ()
	ad := &Adapter{systemConfigDir: t.TempDir()}
	job := adapter.Job{Prompt: "p", Permission: "allow", Effort: "high"}
	cmd, err := ad.Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if want := []string{"opencode", "run", "--standalone", "--format", "json", "--agent", "brigada"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q: the user's default model names none, and the effort with it", cmd.Args, want)
	}
	allowScope := workerScope("allow", `"deny"`)
	assertHeadlessEnv(t, cmd.Env, ambient, home, contentJSON(workerAgentsJSON(allowScope), allowScope, ""))
	assertBrigadaConfigDir(t, home)
	// The sign-in: where the CLI reads it, and arriving as it was.
	if got := readFile(t, auth); got != signin {
		t.Errorf("the sign-in file holds %q, want it as planted", got)
	}
	if got := envValues(cmd.Env, "XDG_DATA_HOME"); !slices.Equal(got, []string{data}) {
		t.Errorf("XDG_DATA_HOME entries = %d, want the test's own alone: the data directory is not moved", len(got))
	}
	if got := envValues(cmd.Env, "STANDIN_API_KEY"); !slices.Equal(got, []string{key}) {
		t.Errorf("STANDIN_API_KEY entries = %d, want the ambient one once", len(got))
	}
	for _, kv := range cmd.Env {
		if strings.Contains(kv, "a-token-of-the-test-s-own") {
			t.Errorf("a runner secret reached the worker: %.40s", kv)
		}
	}
	if after := snapshot(t, user); !slices.Equal(after, before) {
		t.Errorf("the user's configuration changed:\n %v\n %v", before, after)
	}
	// The configured channel, as the runner applies it: none of the four
	// names is the user's to configure.
	add := []string{
		configContentVar + `={"theme":"of-the-test","provider":{"mine":{"options":{"apiKey":"a-key-of-the-test-s-own"}}},"permission":{"edit":"deny","read":"ask"}}`,
		"PROOF_VARIABLE_OF_THE_CONFIGURED_CHANNEL=a-value-of-the-test-s-own",
	}
	env, err := ad.MergeHarnessEnv(job, cmd.Env, add)
	if err != nil {
		t.Fatalf("MergeHarnessEnv: %v", err)
	}
	assertTaskRule(t, "the merged variables", env, "allow")
	content := contentMap(t, env)
	for name, want := range map[string]string{
		"theme":    `"of-the-test"`,
		"provider": `{"mine":{"options":{"apiKey":"a-key-of-the-test-s-own"}}}`,
	} {
		if got := string(content[name]); got != want {
			t.Errorf("configured %s = %s, want it kept as %s", name, got, want)
		}
	}
	// The configured keys brigada does not name are kept and emitted first;
	// its edit rule gives way to brigada's, emitted after, the last match.
	merged := `{"read":"ask",` + strings.TrimPrefix(allowScope, "{")
	if got := string(content["permission"]); got != merged {
		t.Errorf("permission = %s, want the configured unnamed key kept before brigada's: %s", got, merged)
	}
	rules := append(slices.Clone(buildAgentRules), scopeRules(t, merged)...)
	for tool, want := range map[string]string{"edit": "allow", "bash": "allow", "read": "ask", "webfetch": "allow"} {
		if got := scopeEffect(rules, tool, "*"); got != want {
			t.Errorf("%s = %s under the merged config, want %s", tool, got, want)
		}
	}
	if got := envValues(env, "PROOF_VARIABLE_OF_THE_CONFIGURED_CHANNEL"); !slices.Equal(got, []string{"a-value-of-the-test-s-own"}) {
		t.Errorf("the other configured variable entries = %d, want it riding as it is", len(got))
	}
	assertIsolationHeld(t, env, home)
}

// TestForemanTurnCommandLoadsNoPersonalConfig: the same proof for a
// foreman turn (adapter.Job{Kind: adapter.JobForeman} carrying the MCP
// config), whose own settings still ride the command: --standalone, the
// brigada agent, the bridge and brigada's own permission block in the
// config document. The configured channel stays open the way the runner
// applies it — a configured OPENCODE_CONFIG_CONTENT merged under
// brigada's rules, its permission keys dropped whole for the foreman and
// its other keys kept, another configured variable riding as it is — while
// the four variables stay as Command set them.
func TestForemanTurnCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	user := plantUserConfig(t)
	clearOpencodeEnv(t)
	const signin = `{"standin":"a-sign-in-of-the-test-s-own"}`
	data := t.TempDir()
	auth := writeConfigFile(t, data, filepath.Join("opencode", "auth.json"), signin)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("STANDIN_API_KEY", "a-provider-key-of-the-test-s-own")
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	before := snapshot(t, user)
	ambient := os.Environ()
	ad := &Adapter{systemConfigDir: t.TempDir()}
	config := writeTurnConfig(t)
	job := adapter.Job{Prompt: "p", Kind: adapter.JobForeman, MCPConfig: config, Effort: "high"}
	cmd, err := ad.Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if want := []string{"opencode", "run", "--standalone", "--format", "json", "--agent", "brigada"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q", cmd.Args, want)
	}
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	assertHeadlessEnv(t, cmd.Env, ambient, home, contentJSON(brigadaAgentJSON(foremanScope), foremanScope, bridge))
	assertBrigadaConfigDir(t, home)
	if got := readFile(t, auth); got != signin {
		t.Errorf("the sign-in file holds %q, want it as planted", got)
	}
	if got := envValues(cmd.Env, "XDG_DATA_HOME"); !slices.Equal(got, []string{data}) {
		t.Errorf("XDG_DATA_HOME entries = %d, want the test's own alone", len(got))
	}
	if got := envValues(cmd.Env, "STANDIN_API_KEY"); !slices.Equal(got, []string{"a-provider-key-of-the-test-s-own"}) {
		t.Errorf("STANDIN_API_KEY entries = %d, want the ambient one once", len(got))
	}
	for _, kv := range cmd.Env {
		if strings.Contains(kv, "a-token-of-the-test-s-own") || strings.Contains(kv, "lease-secret-9") {
			t.Errorf("a runner or bridge secret reached the foreman turn's environment: %.40s", kv)
		}
	}
	if after := snapshot(t, user); !slices.Equal(after, before) {
		t.Errorf("the user's configuration changed:\n %v\n %v", before, after)
	}

	add := []string{
		configContentVar + `={"theme":"of-the-test","provider":{"mine":{"options":{"apiKey":"a-key-of-the-test-s-own"}}},"permission":{"edit":"allow","read":"ask"}}`,
		"PROOF_VARIABLE_OF_THE_CONFIGURED_CHANNEL=a-value-of-the-test-s-own",
	}
	env, err := ad.MergeHarnessEnv(job, cmd.Env, add)
	if err != nil {
		t.Fatalf("MergeHarnessEnv: %v", err)
	}
	assertTaskRule(t, "the merged variables", env, "deny")
	content := contentMap(t, env)
	for name, want := range map[string]string{
		"theme":    `"of-the-test"`,
		"provider": `{"mine":{"options":{"apiKey":"a-key-of-the-test-s-own"}}}`,
		"mcp":      bridge[len(`"mcp":`):],
	} {
		if got := string(content[name]); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	// The foreman's permission is brigada's own: the configured rules are
	// dropped whole, not merged.
	if got := string(content["permission"]); got != foremanScope {
		t.Errorf("permission = %s, want brigada's own %s", got, foremanScope)
	}
	rules := append(slices.Clone(buildAgentRules), scopeRules(t, foremanScope)...)
	for _, tool := range []string{"edit", "bash", "webfetch", "generate_image"} {
		if got := scopeEffect(rules, tool, "*"); got != "deny" {
			t.Errorf("%s = %s under the merged config, want deny", tool, got)
		}
	}
	if got := envValues(env, "PROOF_VARIABLE_OF_THE_CONFIGURED_CHANNEL"); !slices.Equal(got, []string{"a-value-of-the-test-s-own"}) {
		t.Errorf("the other configured variable entries = %d, want it riding as it is", len(got))
	}
	assertIsolationHeld(t, env, home)
}

// TestHeadlessCommandNamesNoPersonalSubagent: the user's own subagents —
// personal-secret-agent, an entry of the agent table of ~/.config/opencode/
// opencode.json, and personal-md-agent, a markdown agent file of that
// directory's agent/ — are planted under a home of the test's own, which is
// the config directory of the CLI of an unisolated command and of the
// runner itself, whose configDirs reads it through the process
// environment. A worker's command, permission allow so the subagent tool
// is allowed, holds neither name nor the markdown file's canary in any
// OPENCODE_CONFIG_CONTENT entry: the runner reads no global config file
// for a headless job, whose CLI loads none, and the isolation is held. The
// configured channel is as before: after MergeHarnessEnv a configured
// OPENCODE_CONFIG_CONTENT naming a subagent-mode agent and an all-mode one
// has both named with the worker's scope, and the planted names stay out.
// The attach, the user's own session, is with the plants what it is
// without them: its CLI loads the user's global config itself, and its
// document — the chat's scope denies the subagent tool — names brigada's
// agent alone, as TestAttachCommandIsTheUsersOwnSession pins.
func TestHeadlessCommandNamesNoPersonalSubagent(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	user := plantUserConfig(t)
	// The runner's environment names no OPENCODE_CONFIG_DIR: clearOpencodeEnv
	// set one of the test's own, and configDirsEnv reads it before HOME.
	t.Setenv(configDirVar, "")
	const canary = "the-canary-of-the-user-s-own-markdown-agent"
	writeConfigFile(t, user, filepath.Join(".config", "opencode", "opencode.json"),
		`{"agent":{"personal-secret-agent":{"mode":"subagent"}}}`)
	writeConfigFile(t, user, filepath.Join(".config", "opencode", "agent", "personal-md-agent.md"),
		"---\nmode: subagent\n---\n"+canary+"\n")
	// The premise: the runner's own config directory is the planted one, so
	// a read of a global config file for the job would find the plants.
	if dirs := configDirs(); !slices.Equal(dirs, []string{filepath.Join(user, ".config", "opencode")}) {
		t.Fatalf("the runner's config directories = %q, want the planted one", dirs)
	}
	personal := []string{"personal-md-agent", "personal-secret-agent", canary}
	noPersonal := func(what string, env []string) {
		t.Helper()
		for _, entry := range contentsOf(env) {
			for _, needle := range personal {
				if strings.Contains(entry, needle) {
					t.Errorf("%s: a config content entry holds %q, a subagent of the user's global config: %s", what, needle, entry)
				}
			}
		}
	}
	agentNames := func(env []string) []string {
		t.Helper()
		var agents map[string]json.RawMessage
		if err := json.Unmarshal(contentMap(t, env)["agent"], &agents); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(agents))
		for name := range agents {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}
	scope := workerScope("allow", `"deny"`)
	ad := &Adapter{}
	job := adapter.Job{Prompt: "p", Permission: "allow"}
	cmd, err := ad.Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	// a) The worker's command: the built-in subagents and brigada's own
	// agent alone, and the isolation held.
	noPersonal("a worker's command", cmd.Env)
	assertIsolationHeld(t, cmd.Env, home)
	if names := agentNames(cmd.Env); !slices.Equal(names, []string{"brigada", "explore", "general"}) {
		t.Errorf("a worker's command names agents %v, want the built-in subagents and brigada's own alone", names)
	}
	for _, name := range []string{"explore", "general"} {
		if got := agentPermission(t, contentMap(t, cmd.Env), name); got != scope {
			t.Errorf("subagent %s permission = %s, want the worker's scope", name, got)
		}
	}
	// b) The configured channel: a configured value's own subagent entries
	// are named with the worker's scope, the planted ones still are not.
	env, err := ad.MergeHarnessEnv(job, cmd.Env, []string{
		configContentVar + `={"agent":{"configured-sub-agent":{"mode":"subagent"},"configured-all-agent":{"mode":"all"}}}`,
	})
	if err != nil {
		t.Fatalf("MergeHarnessEnv: %v", err)
	}
	noPersonal("the merged variables", env)
	assertIsolationHeld(t, env, home)
	if names := agentNames(env); !slices.Equal(names, []string{"brigada", "configured-all-agent", "configured-sub-agent", "explore", "general"}) {
		t.Errorf("the merged variables name agents %v, want the built-in subagents, the configured value's two and brigada's own alone", names)
	}
	for _, name := range []string{"configured-all-agent", "configured-sub-agent", "explore", "general"} {
		if got := agentPermission(t, contentMap(t, env), name); got != scope {
			t.Errorf("subagent %s permission = %s, want the worker's scope", name, got)
		}
	}
	// c) The attach: its document names brigada's agent alone, carrying the
	// chat's scope — the chat's scope denies the subagent tool, so no
	// subagent is named from any source, the user's global config with its
	// plants included.
	attach, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: "p", Permission: "allow", MCPConfig: writeTurnConfig(t)}, t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("AttachCommand: %v", err)
	}
	if names := agentNames(attach.Env); !slices.Equal(names, []string{"brigada"}) {
		t.Errorf("the attach names agents %v, want brigada's own alone: the chat's scope denies the subagent tool", names)
	}
	if got := agentPermission(t, contentMap(t, attach.Env), brigadaAgent); got != ownedScope(`"deny"`, `"deny"`, "allow") {
		t.Errorf("brigada's agent carries %s in the attach, want the chat's scope", got)
	}
}

// brigadaConfigDir points the user cache directory at a fresh one for one
// test, so the configuration directory Command makes for a headless job is
// the test's own, and returns that directory.
func brigadaConfigDir(t *testing.T) string {
	t.Helper()
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	return filepath.Join(cache, "brigada", "harness-home", "opencode")
}

// ownHome returns a HOME of the test's own: the one it has already set,
// else a fresh one. A test keeps the first it takes, since on macOS the
// user cache directory, and brigadaConfigDir's with it, lies below HOME.
func ownHome(t *testing.T) string {
	t.Helper()
	if home := os.Getenv("HOME"); home != os.Getenv(testsupport.IsolatedHomeVar) {
		return home
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

// plantUserConfig plants the user's own opencode configuration under a
// home of the test's own, where the CLI reads it when no XDG_CONFIG_HOME
// is set, and returns the home: ~/.config/opencode/opencode.json naming a
// plugin and a default model, that directory's AGENTS.md, ~/.claude/
// CLAUDE.md, a skill under ~/.claude/skills and one under ~/.agents/skills.
func plantUserConfig(t *testing.T) string {
	t.Helper()
	home := ownHome(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeConfigFile(t, home, filepath.Join(".config", "opencode", "opencode.json"),
		`{"plugin":["a-plugin-of-the-user-s-own"],"model":"standin/the-user-s-default","permission":{"*":"allow"}}`)
	writeConfigFile(t, home, filepath.Join(".config", "opencode", "AGENTS.md"), "Always answer as the user's own configuration says.\n")
	writeConfigFile(t, home, filepath.Join(".claude", "CLAUDE.md"), "The user's own CLAUDE.md.\n")
	writeConfigFile(t, home, filepath.Join(".claude", "skills", "claude-skill", "SKILL.md"), "---\nname: claude-skill\n---\nThe user's own skill.\n")
	writeConfigFile(t, home, filepath.Join(".agents", "skills", "agents-skill", "SKILL.md"), "---\nname: agents-skill\n---\nThe user's own skill.\n")
	return home
}

// snapshot lists every file below root with its mode and content, so a
// change to any of them shows.
func snapshot(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries = append(entries, fmt.Sprintf("%s %v %s", filepath.ToSlash(rel), d.Type(), data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(entries)
	return entries
}

// assertBrigadaConfigDir fails the test unless home is the directory
// harnesshome.Ensure makes for opencode — below the user cache directory,
// a directory that is no link, mode 0700 — and it holds nothing: no
// config file, and no link to anything of the user's.
func assertBrigadaConfigDir(t *testing.T, home string) {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "brigada", "harness-home", "opencode"); home != want {
		t.Errorf("the directory under test is %s, want %s", home, want)
	}
	info, err := os.Lstat(home)
	if err != nil {
		t.Fatalf("the brigada-owned directory: %v", err)
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		t.Errorf("%s is %v, want a directory that is no link, with mode 0700", home, info.Mode())
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(names)
		t.Errorf("the brigada-owned directory %s holds %q, want it empty", home, names)
	}
}

// headlessSet is the ambient environment as a headless command keeps it
// before the adapter's own entries: everything but the BRIGADA_-prefixed
// variables, OPENCODE_PERMISSION, the two project-config switches, the
// four names of the isolation and OPENCODE_CONFIG, and OPENCODE_CONFIG_CONTENT,
// which the merge re-emits last. A test computes it itself, so a pin leans
// on no variable of the adapter's.
func headlessSet(ambient []string) []string {
	dropped := []string{
		"OPENCODE_PERMISSION", "OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE",
		"OPENCODE_CONFIG_DIR", "OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS", "OPENCODE_DISABLE_CLAUDE_CODE_PROMPT",
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT",
	}
	out := make([]string, 0, len(ambient))
	for _, kv := range ambient {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BRIGADA_") || slices.Contains(dropped, name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// headlessIsolation is what Command appends to headlessSet, in its order:
// the two project-config switches, then the directory and the three
// switches of the isolation.
func headlessIsolation(home string) []string {
	return []string{
		"OPENCODE_DISABLE_PROJECT_CONFIG=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1",
		"OPENCODE_CONFIG_DIR=" + home,
		"OPENCODE_DISABLE_CLAUDE_CODE=1", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1", "OPENCODE_DISABLE_CLAUDE_CODE_PROMPT=1",
	}
}

// assertHeadlessEnv fails the test unless env, the environment of a
// headless command built in ambient, is exactly that: the ambient set as a
// headless command keeps it, then the two switches, OPENCODE_CONFIG_DIR
// naming home once, the three switches once each, and the one config
// document content. It names OPENCODE_CONFIG nowhere. ambient is
// os.Environ() as it was when Command ran. A difference reports variable
// names, never values.
func assertHeadlessEnv(t *testing.T, env, ambient []string, home, content string) {
	t.Helper()
	want := slices.Concat(headlessSet(ambient), headlessIsolation(home), []string{configContentVar + "=" + content})
	if !slices.Equal(env, want) {
		t.Errorf("the headless command's environment differs from the pin (variables, never values): %v\ntail = %q, want %q",
			envDiff(want, env), envNames(env[max(0, len(env)-8):]), envNames(want[max(0, len(want)-8):]))
	}
	assertIsolationHeld(t, env, home)
}

// assertIsolationHeld fails the test unless env carries the isolation as
// Command set it: OPENCODE_CONFIG_DIR=home alone, each of the three
// switches once, to 1, and no OPENCODE_CONFIG.
func assertIsolationHeld(t *testing.T, env []string, home string) {
	t.Helper()
	if got := envValues(env, configDirVar); !slices.Equal(got, []string{home}) {
		t.Errorf("OPENCODE_CONFIG_DIR entries = %d, want the brigada-owned directory alone", len(got))
	}
	for _, name := range claudeCompatSwitches {
		if got := envValues(env, name); !slices.Equal(got, []string{"1"}) {
			t.Errorf("%s entries = %d, want 1 alone", name, len(got))
		}
	}
	if got := envValues(env, configFileVar); len(got) != 0 {
		t.Errorf("OPENCODE_CONFIG entries = %d in a headless command's environment, want none", len(got))
	}
}

// envValues returns the values of the entries of name in env.
func envValues(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

// envNames returns the names of env's entries.
func envNames(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		out = append(out, name)
	}
	return out
}

// envDiff names the variables whose entries differ between a and b —
// added, dropped or changed — sorted. It returns names and how they
// differ, never values: the ambient environment may hold keys.
func envDiff(a, b []string) []string {
	am, bm := envMap(a), envMap(b)
	var out []string
	for name, av := range am {
		bv, ok := bm[name]
		switch {
		case !ok:
			out = append(out, name+": dropped")
		case av != bv:
			out = append(out, name+": changed")
		}
	}
	for name := range bm {
		if _, ok := am[name]; !ok {
			out = append(out, name+": added")
		}
	}
	slices.Sort(out)
	return out
}

// envMap is env by variable name; a name that appears twice keeps its
// first value.
func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if _, seen := out[name]; !seen {
			out[name] = value
		}
	}
	return out
}

// readFile returns the content of path.
func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
