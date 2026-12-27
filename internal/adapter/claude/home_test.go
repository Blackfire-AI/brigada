package claude

// The isolation of a repository job from the user's own claude
// configuration: every headless job runs with CLAUDE_CONFIG_DIR naming a
// brigada-owned directory holding links to the user's sign-in file and
// session store, and the interactive attach is the user's own session.
// macOS without a sign-in token is the exception: a headless job there
// keeps the user's own directory. Each test names the system it builds
// for and sets or clears the token, so every branch is pinned on every
// host.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachCommandIsTheUsersOwnSession pins the interactive attach as
// the user's own session: its arguments are unchanged, and its
// environment keeps every ambient value (the runner's set minus
// brigada's share, plus job.Env) with no value of the adapter's own.
// CLAUDE_CONFIG_DIR is set to a directory of the test's own, so the
// attach's environment must carry exactly that value, once: the test
// does not assert the variable is unset, which would fail spuriously on
// a host whose ambient environment carries it.
func TestAttachCommandIsTheUsersOwnSession(t *testing.T) {
	stubCLI(t)
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	own := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", own)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	const (
		prompt = "the opening prompt"
		config = "/runner-state/mcp/turn-x1/config.json"
	)
	job := adapter.Job{
		Prompt:     prompt,
		Model:      "opus",
		MCPConfig:  config,
		StatusLine: "'/opt/brigada' status --line",
		Env:        []string{"CLAUDE_CODE_JOB_ENV=of-the-job"},
	}
	dir := t.TempDir()
	cmd, err := (&Adapter{}).AttachCommand(job, dir, "sess-first", "sess-new")
	if err != nil {
		t.Fatalf("AttachCommand: %v", err)
	}
	wantScope := []string{"--allowedTools",
		"mcp__brigada__plan_create", "mcp__brigada__plan_amend", "mcp__brigada__plan_accept", "mcp__brigada__answer", "mcp__brigada__task_restart",
		"mcp__brigada__task_cancel", "mcp__brigada__task_retire", "mcp__brigada__land_retry", "mcp__brigada__task_commit_message", "mcp__brigada__task_wait", "mcp__brigada__check_log", "mcp__brigada__result_read", "mcp__brigada__ask_user",
		"mcp__brigada__retro_mark", "mcp__brigada__retro_decline",
		"mcp__brigada__status", "mcp__brigada__history", "mcp__brigada__issue_read", "mcp__brigada__events",
		"mcp__brigada__capacity", "mcp__brigada__stats",
		"--disallowedTools", "Bash", "Edit", "NotebookEdit", "Write", "WebFetch", "WebSearch"}
	wantArgs := append([]string{"claude", prompt,
		"--resume", "sess-first", "--fork-session", "--session-id", "sess-new",
		"--model", "opus", "--mcp-config", config,
		"--settings", wantAttachSettings(t, dir, job.StatusLine)}, wantScope...)
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Errorf("attach args =\n%q\nwant\n%q", cmd.Args, wantArgs)
	}
	if cmd.Dir != dir {
		t.Errorf("attach Dir = %q, want %q", cmd.Dir, dir)
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		t.Error("the attach has streams wired by the adapter")
	}
	var wantEnv []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BRIGADA_") {
			wantEnv = append(wantEnv, kv)
		}
	}
	wantEnv = append(wantEnv, job.Env...)
	if !slices.Equal(cmd.Env, wantEnv) {
		t.Errorf("the attach's environment differs from the runner's set minus brigada plus job.Env (variables, never values): %v", envDiff(wantEnv, cmd.Env))
	}
	if got := envValues(cmd.Env, "CLAUDE_CONFIG_DIR"); !slices.Equal(got, []string{own}) {
		t.Errorf("CLAUDE_CONFIG_DIR entries = %d, want the user's own directory exactly once", len(got))
	}
	if _, err := os.Stat(filepath.Join(cache, "brigada")); err == nil {
		t.Errorf("the attach made a harness home under the cache: %s", filepath.Join(cache, "brigada"))
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// TestHeadlessCommandLoadsNoPersonalConfig proves that a worker's
// headless command runs with CLAUDE_CONFIG_DIR naming the brigada-owned
// directory, which holds only links to the user's .credentials.json
// sign-in file and projects session store, each only while its target
// exists, and nothing of the user's settings (with its hook), CLAUDE.md,
// rules, skills, plugins or agents, nor of ~/.claude.json. It also pins
// what the isolation owes the sign-in: ANTHROPIC_API_KEY still arrives
// as exactly one entry, and the environment is the worker's ambient set
// with CLAUDE_CONFIG_DIR alone different. The configured channel of
// env.claude variables is the runner's — it applies them after Command
// built the command — and these environment pins are what leave it open.
func TestHeadlessCommandLoadsNoPersonalConfig(t *testing.T) {
	const key = "an-anthropic-key-of-the-test-s-own"
	for _, tc := range []struct {
		name       string
		relocate   bool
		signedIn   bool
		credInLink bool
	}{
		{name: "default .claude home with credentials and store", signedIn: true},
		{name: "default .claude home without credentials yet", signedIn: false},
		{name: "ambient CLAUDE_CONFIG_DIR names a relocated user home", relocate: true, signedIn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			standIn := t.TempDir()
			home := brigadaHomeUnder(t, standIn)
			defaultClaude := filepath.Join(standIn, ".claude")
			plantClaudeHome(t, defaultClaude, tc.signedIn)
			if err := os.WriteFile(filepath.Join(standIn, ".claude.json"), []byte(`{"mcpServers":{"personal":{"command":"/bin/true"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			userHome := defaultClaude
			if tc.relocate {
				userHome = filepath.Join(standIn, "relocated-claude")
				plantClaudeHome(t, userHome, tc.signedIn)
				t.Setenv("CLAUDE_CONFIG_DIR", userHome)
			} else {
				unsetEnv(t, "CLAUDE_CONFIG_DIR")
			}
			t.Setenv("ANTHROPIC_API_KEY", key)
			t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
			ambient := os.Environ()
			cmd, err := (&Adapter{goos: "linux"}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
			if err != nil {
				t.Fatalf("Command: %v", err)
			}
			assertHeadlessClaudeEnv(t, cmd.Env, ambient, home)
			if got := envValues(cmd.Env, "ANTHROPIC_API_KEY"); !slices.Equal(got, []string{key}) {
				t.Errorf("ANTHROPIC_API_KEY entries = %d, want the ambient value once", len(got))
			}
			wantLinks := []string{"projects"}
			if tc.signedIn {
				wantLinks = []string{".credentials.json", "projects"}
			}
			assertClaudeLinks(t, home, userHome, defaultClaude, tc.relocate, wantLinks)
		})
	}
}

// TestForemanTurnCommandLoadsNoPersonalConfig proves the same for a
// foreman headless turn (Kind JobForeman, with a written MCP config):
// CLAUDE_CONFIG_DIR names the brigada-owned directory holding only the
// two links to the user's sign-in file and session store, while the
// foreman's own --settings (carrying the read-scope hook) and
// --mcp-config still reach the CLI, and the user's settings file with
// its hook loads nowhere. It also pins ANTHROPIC_API_KEY arriving once
// and the environment differing from the worker's ambient set by
// CLAUDE_CONFIG_DIR alone. The configured channel of env.claude
// variables is the runner's — it applies them after Command built the
// command — and these environment pins are what leave it open.
func TestForemanTurnCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	standIn := t.TempDir()
	home := brigadaHomeUnder(t, standIn)
	unsetEnv(t, "CLAUDE_CONFIG_DIR")
	userHome := filepath.Join(standIn, ".claude")
	plantClaudeHome(t, userHome, true)
	if err := os.WriteFile(filepath.Join(standIn, ".claude.json"), []byte(`{"mcpServers":{"personal":{"command":"/bin/true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{"brigada":{"command":"/bin/brigada","args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const key = "an-anthropic-key-of-the-test-s-own"
	t.Setenv("ANTHROPIC_API_KEY", key)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	workdir := t.TempDir()
	ambient := os.Environ()
	cmd, err := (&Adapter{goos: "linux"}).Command(adapter.Job{Kind: adapter.JobForeman, MCPConfig: config, Prompt: "p"}, workdir, "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if got, ok := flagValue(cmd.Args, "--mcp-config"); !ok || got != config {
		t.Errorf("--mcp-config = %q (present %v), want %q", got, ok, config)
	}
	if got, ok := flagValue(cmd.Args, "--settings"); !ok || got != wantSettings(t, workdir, "") {
		t.Errorf("--settings did not carry the foreman's session settings: present %v, equal %v", ok, got == wantSettings(t, workdir, ""))
	}
	settings := settingsOf(t, cmd.Args)
	if settings.DisableAllHooks || settings.Hooks == nil || len(settings.Hooks.PreToolUse) != 1 {
		t.Errorf("the foreman's --settings lost its read-scope hook or disableAllHooks pin: %+v", settings)
	}
	for _, flag := range []string{"--strict-mcp-config", "--setting-sources", "user"} {
		if !slices.Contains(cmd.Args, flag) {
			t.Errorf("foreman args lost %q: %v", flag, cmd.Args)
		}
	}
	assertHeadlessClaudeEnv(t, cmd.Env, ambient, home)
	if got := envValues(cmd.Env, "ANTHROPIC_API_KEY"); !slices.Equal(got, []string{key}) {
		t.Errorf("ANTHROPIC_API_KEY entries = %d, want the ambient value once", len(got))
	}
	assertClaudeLinks(t, home, userHome, userHome, false, []string{".credentials.json", "projects"})
}

// TestDarwinHeadlessCommandKeepsTheUsersHome: on macOS without a sign-in
// token, where the CLI's sign-in is a Keychain entry keyed to the
// configuration directory, a worker's, a review's and a foreman turn's environment is the ambient
// set minus brigada's share and nothing else — an ambient
// CLAUDE_CONFIG_DIR unchanged, none added when none is set — and no
// harness home is made. The arguments are those of the other systems.
func TestDarwinHeadlessCommandKeepsTheUsersHome(t *testing.T) {
	config := filepath.Join(t.TempDir(), "mcp.json")
	writeTestFile(t, config, `{"mcpServers":{}}`)
	own := t.TempDir()
	// A nil token leaves that source unset; configured is job.Env's entry.
	empty := ""
	for _, ambient := range []struct {
		name              string
		set               bool
		want              []string
		token, configured *string
	}{
		{name: "ambient CLAUDE_CONFIG_DIR", set: true, want: []string{own}},
		{name: "no ambient CLAUDE_CONFIG_DIR"},
		{name: "empty ambient token", token: &empty},
		{name: "empty configured token over an ambient one", token: ptr("ambient-token"), configured: &empty},
	} {
		for _, kind := range []struct {
			name string
			job  adapter.Job
		}{
			{"worker", adapter.Job{Prompt: "p"}},
			{"review", adapter.Job{Prompt: "p", Review: true}},
			{"foreman turn", adapter.Job{Prompt: "p", Kind: adapter.JobForeman, MCPConfig: config}},
		} {
			t.Run(kind.name+", "+ambient.name, func(t *testing.T) {
				stubCLI(t)
				standIn := t.TempDir()
				cache := testsupport.OwnCacheDir(t, standIn)
				plantClaudeHome(t, filepath.Join(standIn, ".claude"), false)
				if ambient.set {
					t.Setenv("CLAUDE_CONFIG_DIR", own)
				} else {
					unsetEnv(t, "CLAUDE_CONFIG_DIR")
				}
				t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
				setOAuthToken(t, ambient.token)
				job := kind.job
				if ambient.configured != nil {
					job.Env = []string{"CLAUDE_CODE_OAUTH_TOKEN=" + *ambient.configured}
				}
				workdir := t.TempDir()
				cmd, err := (&Adapter{goos: "darwin"}).Command(job, workdir, "sess-1")
				if err != nil {
					t.Fatalf("Command: %v", err)
				}
				var wantEnv []string
				for _, kv := range os.Environ() {
					if !strings.HasPrefix(kv, "BRIGADA_") {
						wantEnv = append(wantEnv, kv)
					}
				}
				if !slices.Equal(cmd.Env, wantEnv) {
					t.Errorf("the environment is not the ambient set minus brigada's share (variables, never values): %v", envDiff(wantEnv, cmd.Env))
				}
				if got := envValues(cmd.Env, "CLAUDE_CONFIG_DIR"); !slices.Equal(got, ambient.want) {
					t.Errorf("CLAUDE_CONFIG_DIR entries = %q, want %q", got, ambient.want)
				}
				if _, err := os.Lstat(filepath.Join(cache, "brigada")); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("a harness home was made under the cache (stat error %v)", err)
				}
				linux, err := (&Adapter{goos: "linux"}).Command(job, workdir, "sess-1")
				if err != nil {
					t.Fatalf("Command for linux: %v", err)
				}
				if !slices.Equal(cmd.Args, linux.Args) {
					t.Errorf("args =\n%q\nwant those of linux\n%q", cmd.Args, linux.Args)
				}
			})
		}
	}
}

// TestDarwinHeadlessCommandWithATokenIsIsolated: on macOS a headless job
// with a sign-in token, ambient or configured, runs on the brigada-owned
// directory as on other systems, under the same arguments, none of which
// carries the token. A session of the user's stays reachable through the
// projects link. The choice is the job's: the same adapter then builds a
// job without a token on the user's own directory.
func TestDarwinHeadlessCommandWithATokenIsIsolated(t *testing.T) {
	const token = "a-sign-in-token-of-the-test-s-own"
	config := filepath.Join(t.TempDir(), "mcp.json")
	writeTestFile(t, config, `{"mcpServers":{}}`)
	for _, source := range []struct {
		name                string
		ambient, configured *string
		relocate            bool
	}{
		{name: "ambient token", ambient: ptr(token)},
		{name: "configured token", configured: ptr(token)},
		{name: "configured token over an empty ambient one", ambient: ptr(""), configured: ptr(token), relocate: true},
	} {
		for _, kind := range []struct {
			name string
			job  adapter.Job
		}{
			{"worker", adapter.Job{Prompt: "p"}},
			{"review", adapter.Job{Prompt: "p", Review: true}},
			{"foreman turn", adapter.Job{Prompt: "p", Kind: adapter.JobForeman, MCPConfig: config}},
		} {
			t.Run(kind.name+", "+source.name, func(t *testing.T) {
				stubCLI(t)
				standIn := t.TempDir()
				home := brigadaHomeUnder(t, standIn)
				defaultClaude := filepath.Join(standIn, ".claude")
				plantClaudeHome(t, defaultClaude, false)
				userHome := defaultClaude
				if source.relocate {
					userHome = filepath.Join(standIn, "relocated-claude")
					plantClaudeHome(t, userHome, false)
					t.Setenv("CLAUDE_CONFIG_DIR", userHome)
				} else {
					unsetEnv(t, "CLAUDE_CONFIG_DIR")
				}
				setOAuthToken(t, source.ambient)
				job := kind.job
				if source.configured != nil {
					job.Env = []string{"CLAUDE_CODE_OAUTH_TOKEN=" + *source.configured}
				}
				workdir := t.TempDir()
				ad := &Adapter{goos: "darwin"}
				ambient := os.Environ()
				cmd, err := ad.Command(job, workdir, "old-session")
				if err != nil {
					t.Fatalf("Command: %v", err)
				}
				assertHeadlessClaudeEnv(t, cmd.Env, ambient, home)
				assertClaudeLinks(t, home, userHome, defaultClaude, source.relocate, []string{"projects"})
				if _, err := os.Stat(filepath.Join(home, "projects", "-work", "old-session.jsonl")); err != nil {
					t.Errorf("a session of the user's directory does not resolve through the projects link: %v", err)
				}
				for _, arg := range cmd.Args {
					if strings.Contains(arg, token) {
						t.Error("an argument carries the token")
					}
				}
				linux, err := (&Adapter{goos: "linux"}).Command(job, workdir, "old-session")
				if err != nil {
					t.Fatalf("Command for linux: %v", err)
				}
				if !slices.Equal(cmd.Args, linux.Args) {
					t.Errorf("args =\n%q\nwant those of linux\n%q", cmd.Args, linux.Args)
				}
				if !slices.Equal(cmd.Env, linux.Env) {
					t.Errorf("the environment differs from linux's (variables, never values): %v", envDiff(linux.Env, cmd.Env))
				}

				setOAuthToken(t, nil)
				bare, err := ad.Command(kind.job, workdir, "old-session")
				if err != nil {
					t.Fatalf("Command without a token: %v", err)
				}
				var want []string
				if source.relocate {
					want = []string{userHome}
				}
				if got := envValues(bare.Env, "CLAUDE_CONFIG_DIR"); !slices.Equal(got, want) {
					t.Errorf("without a token CLAUDE_CONFIG_DIR entries = %q, want %q", got, want)
				}
			})
		}
	}
}

// TestDarwinAttachWithATokenIsTheUsersOwnSession: a sign-in token changes
// nothing of the attach on macOS.
func TestDarwinAttachWithATokenIsTheUsersOwnSession(t *testing.T) {
	stubCLI(t)
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	own := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", own)
	setOAuthToken(t, ptr("an-ambient-token"))
	job := adapter.Job{MCPConfig: "/runner-state/mcp/config.json", Env: []string{"CLAUDE_CODE_OAUTH_TOKEN=a-configured-token"}}
	cmd, err := (&Adapter{goos: "darwin"}).AttachCommand(job, t.TempDir(), "", "sess-new")
	if err != nil {
		t.Fatalf("AttachCommand: %v", err)
	}
	var wantEnv []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BRIGADA_") {
			wantEnv = append(wantEnv, kv)
		}
	}
	wantEnv = append(wantEnv, job.Env...)
	if !slices.Equal(cmd.Env, wantEnv) {
		t.Errorf("the attach's environment changed (variables, never values): %v", envDiff(wantEnv, cmd.Env))
	}
	if _, err := os.Lstat(filepath.Join(cache, "brigada")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the attach made a harness home under the cache (stat error %v)", err)
	}
}

func ptr(s string) *string { return &s }

// setOAuthToken sets the ambient sign-in token to *token, or unsets it
// when token is nil, so no result depends on the host's.
func setOAuthToken(t *testing.T, token *string) {
	t.Helper()
	if token == nil {
		unsetEnv(t, "CLAUDE_CODE_OAUTH_TOKEN")
		return
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", *token)
}

// TestZeroAdapterFollowsTheHostSystem: an Adapter that names no system,
// as every one outside this package, makes the brigada-owned directory
// except on a macOS host without a sign-in token.
func TestZeroAdapterFollowsTheHostSystem(t *testing.T) {
	stubCLI(t)
	home := brigadaHome(t)
	own := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", own)
	setOAuthToken(t, nil)
	want := home
	if runtime.GOOS == "darwin" {
		want = own
	}
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if got := envValues(cmd.Env, "CLAUDE_CONFIG_DIR"); !slices.Equal(got, []string{want}) {
		t.Errorf("CLAUDE_CONFIG_DIR entries = %q on %s, want %q once", got, runtime.GOOS, want)
	}
}

// TestPersonalConfigInBrigadaHomeLeavesCLIState pins that amendment 12's
// check tells planted personal configuration apart from the runtime
// state the CLI itself writes into the brigada directory: a plugins/
// directory the CLI made is no failure, while a planted settings.json,
// CLAUDE.md, rules/, skills/, plugins/ or agents/ entry — linked, the
// same directory, or holding a planted child — is caught.
func TestPersonalConfigInBrigadaHomeLeavesCLIState(t *testing.T) {
	userClaude := t.TempDir()
	for rel, body := range map[string]string{
		"settings.json":          `{}`,
		"CLAUDE.md":              "memory",
		"rules/r.md":             "rule",
		"skills/sk/SKILL.md":     "skill",
		"plugins/pl/plugin.json": `{"name":"pl"}`,
		"agents/ag.md":           "agent",
	} {
		writeTestFile(t, filepath.Join(userClaude, rel), body)
	}
	planted := map[string][]string{
		"settings.json": nil,
		"CLAUDE.md":     nil,
		"rules":         {"r.md"},
		"skills":        {"sk"},
		"plugins":       {"pl"},
		"agents":        {"ag.md"},
	}

	cliHome := t.TempDir()
	for _, sub := range []string{"rules", "plugins", "sessions"} {
		if err := os.MkdirAll(filepath.Join(cliHome, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".claude.json", ".last-cleanup"} {
		if err := os.WriteFile(filepath.Join(cliHome, name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := personalConfigInBrigadaHome(cliHome, userClaude, planted); len(got) != 0 {
		t.Errorf("CLI's own runtime directories reported as personal config: %v", got)
	}

	cases := map[string]func(t *testing.T, dir string){
		"settings.json written": func(t *testing.T, dir string) { writeTestFile(t, filepath.Join(dir, "settings.json"), `{}`) },
		"CLAUDE.md written":     func(t *testing.T, dir string) { writeTestFile(t, filepath.Join(dir, "CLAUDE.md"), "x") },
		"planted plugin copied": func(t *testing.T, dir string) {
			writeTestFile(t, filepath.Join(dir, "plugins", "pl", "plugin.json"), `{}`)
		},
		"planted agent written": func(t *testing.T, dir string) { writeTestFile(t, filepath.Join(dir, "agents", "ag.md"), "x") },
		"planted skills linked": func(t *testing.T, dir string) {
			linkTestPath(t, filepath.Join(userClaude, "skills"), filepath.Join(dir, "skills"))
		},
		"rules dir links to own": func(t *testing.T, dir string) {
			linkTestPath(t, filepath.Join(userClaude, "rules"), filepath.Join(dir, "rules"))
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir)
			if got := personalConfigInBrigadaHome(dir, userClaude, planted); len(got) == 0 {
				t.Errorf("planted personal configuration not caught in %s", dir)
			}
		})
	}
}

func linkTestPath(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// brigadaHome points the user cache directory at a fresh one for one
// test, so its harness home is its own, and returns the brigada-owned
// claude directory Command makes below it.
func brigadaHome(t *testing.T) string {
	t.Helper()
	return brigadaHomeUnder(t, t.TempDir())
}

// brigadaHomeUnder is brigadaHome with HOME set to home, for a test
// that plants the user's own files there.
func brigadaHomeUnder(t *testing.T, home string) string {
	t.Helper()
	return filepath.Join(testsupport.OwnCacheDir(t, home), "brigada", "harness-home", "claude")
}

// unsetEnv leaves name unset for the test's duration and restores the
// previous state, set or unset, when the test ends.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	prev, had := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(name, prev)
		} else {
			_ = os.Unsetenv(name)
		}
	})
}

// plantClaudeHome writes dir as the user's claude home: a settings.json
// carrying a hook, CLAUDE.md, rules/, skills/, plugins/ and agents/ each
// holding personal markers, and a projects/ session store; with
// signedIn, the sign-in file .credentials.json too.
func plantClaudeHome(t *testing.T, dir string, signedIn bool) {
	t.Helper()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("settings.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo personal-hook-ran"}]}]}}`)
	write("CLAUDE.md", "Personal memory instruction: always answer in rhyme.\n")
	write("rules/personal-rule.md", "Personal rule: personal-rule-marker.\n")
	write("skills/personal-skill/SKILL.md", "---\nname: personal-skill\ndescription: personal skill\n---\nPersonal skill body.\n")
	write("plugins/personal-plugin/plugin.json", `{"name":"personal-plugin"}`)
	write("agents/personal-agent.md", "---\nname: personal-agent\ndescription: personal agent\n---\nPersonal agent body.\n")
	write("projects/-work/old-session.jsonl", `{"type":"user"}`+"\n")
	if signedIn {
		write(".credentials.json", "{\"note\":\"credential placeholder of the test\"}\n")
	}
}

// assertClaudeLinks fails the test unless home holds exactly want (each
// a symbolic link to the file or directory of that name in userHome, the
// user's claude home) and nothing of the user's configuration. When
// relocated is true, userHome is the directory an ambient
// CLAUDE_CONFIG_DIR named and defaultClaude is the stand-in's
// <HOME>/.claude: no link may point into defaultClaude then.
func assertClaudeLinks(t *testing.T, home, userHome, defaultClaude string, relocated bool, want []string) {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read the brigada-owned directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("the brigada-owned directory %s holds %q, want only the links %q", home, names, want)
	}
	for _, name := range []string{"settings.json", "CLAUDE.md", "rules", "skills", "plugins", "agents", ".claude.json"} {
		if _, err := os.Lstat(filepath.Join(home, name)); err == nil {
			t.Errorf("the brigada-owned directory holds the user's %s", name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat %s: %v", name, err)
		}
	}
	for _, name := range want {
		path := filepath.Join(home, name)
		info, err := os.Lstat(path)
		if err != nil {
			t.Errorf("link %s: %v", name, err)
			continue
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s is not a symbolic link", path)
			continue
		}
		link, err := os.Readlink(path)
		if err != nil {
			t.Errorf("readlink %s: %v", path, err)
			continue
		}
		if target := filepath.Join(userHome, name); link != target {
			t.Errorf("%s links to %s, want %s", name, link, target)
		}
		if relocated && (link == defaultClaude || strings.HasPrefix(link, defaultClaude+string(filepath.Separator))) {
			t.Errorf("%s links into the stand-in's <HOME>/.claude (%s), want the relocated home", name, link)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s does not resolve to an existing target: %v", path, err)
		}
	}
}

// assertHeadlessClaudeEnv fails the test unless env, a headless
// command's environment built in ambient, carries CLAUDE_CONFIG_DIR=home
// once (appended after workerEnv's set) and is otherwise identical to
// the ambient set minus BRIGADA_ entries and the ambient
// CLAUDE_CONFIG_DIR. Failure messages name variables only, never
// values.
func assertHeadlessClaudeEnv(t *testing.T, env, ambient []string, home string) {
	t.Helper()
	homes := envValues(env, "CLAUDE_CONFIG_DIR")
	if len(homes) != 1 {
		t.Fatalf("CLAUDE_CONFIG_DIR entries = %q, want exactly one", homes)
	}
	if homes[0] != home {
		t.Errorf("CLAUDE_CONFIG_DIR does not name the brigada directory %s (want exactly that path; entries %d)", home, len(homes))
	}
	isConfigDir := func(kv string) bool { return strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") }
	wantRest := make([]string, 0, len(ambient))
	for _, kv := range ambient {
		if strings.HasPrefix(kv, "BRIGADA_") || isConfigDir(kv) {
			continue
		}
		wantRest = append(wantRest, kv)
	}
	at := slices.IndexFunc(env, isConfigDir)
	if at != len(wantRest) || at != len(env)-1 {
		t.Errorf("CLAUDE_CONFIG_DIR is entry %d of %d, want %d (appended after workerEnv's set, once)", at, len(env), len(wantRest))
	}
	rest := slices.DeleteFunc(slices.Clone(env), isConfigDir)
	if !slices.Equal(rest, wantRest) {
		t.Errorf("the environment is not workerEnv(os.Environ()) with CLAUDE_CONFIG_DIR alone different (variables, never values): %v", envDiff(wantRest, rest))
	}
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
