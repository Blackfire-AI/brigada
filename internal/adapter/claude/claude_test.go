package claude

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/bridge"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// No unit test in this package runs the claude binary: Command is only
// ever built and inspected, and the stream is the fixtures in testdata/.
// The gated live test (live_test.go) runs the CLI only when
// BRIGADA_TEST_CLAUDE names the binary.

// stubCLI puts a fake claude executable on PATH for the cases that
// exercise the adapter's default binary: building the command resolves
// the name through PATH, so the stub stands in for the CLI. Nothing
// ever runs it — its exit line is there to make that obvious if it ever
// did.
func stubCLI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := testsupport.WriteExecutable(filepath.Join(dir, "claude"), []byte("#!/bin/sh\nexit 111\n")); err != nil {
		t.Fatalf("write the CLI stub: %v", err)
	}
	t.Setenv("PATH", dir)
}

func TestName(t *testing.T) {
	if got := (&Adapter{}).Name(); got != "claude" {
		t.Errorf("Name() = %q, want %q", got, "claude")
	}
}

func TestCommand(t *testing.T) {
	stubCLI(t)
	const prompt = "a long, private worker prompt with\nthe task spec verbatim"
	dir := t.TempDir()
	cases := []struct {
		name    string
		ad      Adapter
		job     adapter.Job
		resume  string
		wantExe string
		wantArg []string // the arguments after the executable
	}{
		{
			name:    "fresh run with model",
			ad:      Adapter{Binary: "/usr/local/bin/claude"},
			job:     adapter.Job{Prompt: prompt, Model: "sonnet"},
			wantExe: "/usr/local/bin/claude",
			wantArg: []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--model", "sonnet", "--permission-mode", "bypassPermissions"},
		},
		{
			name:    "resume run, default binary, no model",
			job:     adapter.Job{Prompt: prompt},
			resume:  "sess-9",
			wantExe: "claude",
			wantArg: []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--resume", "sess-9", "--permission-mode", "bypassPermissions"},
		},
		{
			name:    "the agent's permission passes through verbatim",
			job:     adapter.Job{Prompt: prompt, Permission: "plan"},
			wantExe: "claude",
			wantArg: []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--permission-mode", "plan"},
		},
		{
			// The extra repositories' checkouts (§5.8) are readable
			// through one --add-dir each; the cases above, with no
			// ReadDirs, carry none.
			name: "read dirs add one --add-dir each",
			job: adapter.Job{Prompt: prompt, ReadDirs: []string{
				"/runner-state/worktrees/task-9-author-s0.extra/schema",
				"/runner-state/worktrees/task-9-author-s0.extra/live"}},
			wantExe: "claude",
			wantArg: []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--permission-mode", "bypassPermissions",
				"--add-dir", "/runner-state/worktrees/task-9-author-s0.extra/schema",
				"--add-dir", "/runner-state/worktrees/task-9-author-s0.extra/live"},
		},
	}
	for _, tc := range cases {
		cmd, err := tc.ad.Command(tc.job, dir, tc.resume)
		if err != nil {
			t.Fatalf("%s: build command: %v", tc.name, err)
		}
		if cmd.Dir != dir {
			t.Errorf("%s: working directory = %q, want the worktree %q", tc.name, cmd.Dir, dir)
		}
		if got := append([]string{tc.wantExe}, tc.wantArg...); !slices.Equal(cmd.Args, got) {
			t.Errorf("%s: args = %v\nwant %v", tc.name, cmd.Args, got)
		}
		// The prompt rides on stdin, never argv: the command line is
		// public to anything listing processes.
		if cmd.Stdin == nil {
			t.Fatalf("%s: the command has no stdin", tc.name)
		}
		gotPrompt, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			t.Fatalf("%s: read the command's stdin: %v", tc.name, err)
		}
		if string(gotPrompt) != tc.job.Prompt {
			t.Errorf("%s: stdin = %q, want the prompt", tc.name, gotPrompt)
		}
		if rendered := cmd.String(); strings.Contains(rendered, tc.job.Prompt) {
			t.Errorf("%s: the command renders its prompt: %s", tc.name, rendered)
		}
		for _, arg := range cmd.Args {
			if strings.Contains(arg, "private worker prompt") {
				t.Errorf("%s: argv carries the prompt: %v", tc.name, cmd.Args)
			}
		}
	}
}

// foremanTokenValue stands in for the lease-scoped foreman token
// (§12.2) — distinctive enough that an argument or an environment entry
// carrying it cannot pass for anything else.
const foremanTokenValue = "foreman-token-4b7e2d1a9c"

// wantSettings is the settings JSON the golden argvs carry, built by
// the code under test for the same inputs: TestForemanSettings pins
// what is inside it, so the goldens only need its exact place in argv.
func wantSettings(t *testing.T, root, statusLine string) string {
	t.Helper()
	s, err := foremanSettingsWith(root, statusLine, true)
	if err != nil {
		t.Fatalf("render the foreman settings: %v", err)
	}
	return s
}

// wantAttachSettings is the settings JSON an attach's golden argv
// carries: the headless read scope plus the group refusing the tool
// names the CLI no longer registers.
func wantAttachSettings(t *testing.T, root, statusLine string) string {
	t.Helper()
	s, err := attachSettingsWith(root, statusLine, true)
	if err != nil {
		t.Fatalf("render the attached session's settings: %v", err)
	}
	return s
}

// TestCommandForemanScope is the foreman turn's golden argv (§4, §12.2):
// a job that carries an MCP config gets the bridge — --mcp-config with
// --strict-mcp-config, so no other server rides along — and brigada's
// tool scope in place of the agent config's: the bridge's own tools
// (the one tool table's whole offer, in the CLI's mcp__ spelling) —
// the file tools carry no allow rule, their confinement to the
// checkout rides the session's --settings hook — with the shell, every
// editing tool, the notebook reader and the web tools denied by name.
// The foreman never edits code and reads no wider than the checkout.
//
// The token itself — set in the environment the way the bridge's would
// be — reaches neither the command line nor the worker's environment:
// argv is public to anything listing processes, and the token is the
// bridge's alone.
func TestCommandForemanScope(t *testing.T) {
	stubCLI(t)
	t.Setenv(bridge.EnvToken, foremanTokenValue)
	const prompt = "the foreman's wake prompt"
	const config = "/runner-state/mcp/turn-x1/config.json"
	dir := t.TempDir()
	wantScope := []string{"--tools", "Read,Grep,Glob,ToolSearch",
		"--allowedTools", strings.Join([]string{
			"mcp__brigada__plan_create", "mcp__brigada__plan_amend", "mcp__brigada__plan_accept", "mcp__brigada__answer", "mcp__brigada__task_restart",
			"mcp__brigada__task_cancel", "mcp__brigada__task_retire", "mcp__brigada__land_retry", "mcp__brigada__task_commit_message", "mcp__brigada__task_wait", "mcp__brigada__check_log", "mcp__brigada__result_read", "mcp__brigada__ask_user",
			"mcp__brigada__retro_mark", "mcp__brigada__retro_decline",
			"mcp__brigada__status", "mcp__brigada__history", "mcp__brigada__issue_read", "mcp__brigada__events",
			"mcp__brigada__capacity", "mcp__brigada__stats"}, ","),
		"--disallowedTools", "Bash,Edit,NotebookEdit,NotebookRead,Write,WebFetch,WebSearch"}
	settings := wantSettings(t, dir, "")
	cases := []struct {
		name    string
		ad      Adapter
		perm    string
		wantArg []string
	}{
		{
			name: "bare adapter",
			ad:   Adapter{Binary: "/usr/local/bin/claude"},
			wantArg: append([]string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--permission-mode", "acceptEdits",
				"--mcp-config", config, "--settings", settings}, wantScope...),
		},
		{
			name: "a permission mode does not reach the foreman; mode and scope are brigada's",
			ad:   Adapter{},
			perm: "bypassPermissions",
			wantArg: append([]string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
				"--permission-mode", "acceptEdits",
				"--mcp-config", config, "--settings", settings}, wantScope...),
		},
	}
	for _, tc := range cases {
		cmd, err := tc.ad.Command(adapter.Job{Prompt: prompt, MCPConfig: config, Permission: tc.perm}, dir, "")
		if err != nil {
			t.Fatalf("%s: build command: %v", tc.name, err)
		}
		want := append([]string{"/usr/local/bin/claude"}, tc.wantArg...)
		if tc.ad.Binary == "" {
			want[0] = "claude"
		}
		if !slices.Equal(cmd.Args, want) {
			t.Errorf("%s: args =\n%v\nwant\n%v", tc.name, cmd.Args, want)
		}
		for _, arg := range cmd.Args {
			if strings.Contains(arg, foremanTokenValue) {
				t.Errorf("%s: argv carries the foreman token: %v", tc.name, cmd.Args)
			}
		}
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, bridge.EnvToken+"=") || strings.Contains(kv, foremanTokenValue) {
				t.Errorf("%s: the worker's environment carries the foreman token: %s", tc.name, kv)
			}
		}
	}
}

// TestAttachCommandGolden is the attached session's golden argv (§4.2
// item 1): the CLI interactive — no -p, nothing to parse — with the
// opening prompt as its initial prompt, the bridge, the session's
// read-scope settings and the foreman's allow and deny lists (never the
// headless turn's closed --tools list), and the session flags that make the
// write-back possible: a first session starts under the client's
// --session-id alone, a resume forks the key's session onto it with
// --fork-session. The prompt leads the argv — the tool-scope flags are
// variadic, and a positional after them would parse as one more tool
// name, leaving the session with no prompt. The streams stay unwired —
// the terminal is the caller's — and the hold token, like every
// brigada secret, reaches neither argv nor the environment.
func TestAttachCommandGolden(t *testing.T) {
	stubCLI(t)
	t.Setenv(bridge.EnvToken, foremanTokenValue)
	const prompt = "the foreman's opening prompt"
	const config = "/runner-state/mcp/turn-x1/config.json"
	const newID = "9f1d2b34-51a6-4c8e-a2d7-0b3c4d5e6f70"
	dir := t.TempDir()
	wantScope := []string{"--allowedTools",
		"mcp__brigada__plan_create", "mcp__brigada__plan_amend", "mcp__brigada__plan_accept", "mcp__brigada__answer", "mcp__brigada__task_restart",
		"mcp__brigada__task_cancel", "mcp__brigada__task_retire", "mcp__brigada__land_retry", "mcp__brigada__task_commit_message", "mcp__brigada__task_wait", "mcp__brigada__check_log", "mcp__brigada__result_read", "mcp__brigada__ask_user",
		"mcp__brigada__retro_mark", "mcp__brigada__retro_decline",
		"mcp__brigada__status", "mcp__brigada__history", "mcp__brigada__issue_read", "mcp__brigada__events",
		"mcp__brigada__capacity", "mcp__brigada__stats",
		"--disallowedTools", "Bash", "Edit", "NotebookEdit", "Write", "WebFetch", "WebSearch"}
	cases := []struct {
		name    string
		ad      Adapter
		job     adapter.Job
		resume  string
		wantArg []string
	}{
		{
			name: "first session, with the model",
			ad:   Adapter{Binary: "/usr/local/bin/claude"},
			job:  adapter.Job{Prompt: prompt, Model: "sonnet", MCPConfig: config},
			wantArg: append([]string{prompt, "--session-id", newID, "--model", "sonnet",
				"--mcp-config", config, "--settings", wantAttachSettings(t, dir, "")}, wantScope...),
		},
		{
			name:   "resume forks onto the new id",
			ad:     Adapter{Binary: "/usr/local/bin/claude"},
			job:    adapter.Job{Prompt: prompt, Model: "sonnet", MCPConfig: config},
			resume: "sess-first",
			wantArg: append([]string{prompt, "--resume", "sess-first", "--fork-session",
				"--session-id", newID, "--model", "sonnet",
				"--mcp-config", config, "--settings", wantAttachSettings(t, dir, "")}, wantScope...),
		},
		{
			name: "model and effort pass through",
			ad:   Adapter{Binary: "/usr/local/bin/claude"},
			job:  adapter.Job{Prompt: prompt, Model: "opus", Effort: "high", MCPConfig: config},
			wantArg: append([]string{prompt, "--session-id", newID, "--model", "opus", "--effort", "high",
				"--mcp-config", config, "--settings", wantAttachSettings(t, dir, "")}, wantScope...),
		},
		{
			// The status bar rides the same settings as the read-scope
			// hook, one --settings flag carrying both.
			name: "a status line rides beside the read-scope hook",
			ad:   Adapter{Binary: "/usr/local/bin/claude"},
			job:  adapter.Job{Prompt: prompt, MCPConfig: config, StatusLine: "'/opt/brigada' status --line"},
			wantArg: append([]string{prompt, "--session-id", newID,
				"--mcp-config", config,
				"--settings", wantAttachSettings(t, dir, "'/opt/brigada' status --line")}, wantScope...),
		},
		{
			name: "no model adds no flag",
			ad:   Adapter{},
			job:  adapter.Job{Prompt: prompt, MCPConfig: config},
			wantArg: append([]string{prompt, "--session-id", newID,
				"--mcp-config", config, "--settings", wantAttachSettings(t, dir, "")}, wantScope...),
		},
	}
	for _, tc := range cases {
		cmd, err := tc.ad.AttachCommand(tc.job, dir, tc.resume, newID)
		if err != nil {
			t.Fatalf("%s: build the attached session: %v", tc.name, err)
		}
		want := append([]string{"/usr/local/bin/claude"}, tc.wantArg...)
		if tc.ad.Binary == "" {
			want[0] = "claude"
		}
		if !slices.Equal(cmd.Args, want) {
			t.Errorf("%s: args =\n%v\nwant\n%v", tc.name, cmd.Args, want)
		}
		// The terminal is the caller's: the adapter wires no stream,
		// unlike the headless command whose stdin carries the prompt.
		if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
			t.Errorf("%s: the attached session has streams wired: stdin %v, stdout %v, stderr %v",
				tc.name, cmd.Stdin, cmd.Stdout, cmd.Stderr)
		}
		for _, arg := range cmd.Args {
			if strings.Contains(arg, foremanTokenValue) {
				t.Errorf("%s: argv carries the foreman token: %v", tc.name, cmd.Args)
			}
		}
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, bridge.EnvToken+"=") || strings.Contains(kv, foremanTokenValue) {
				t.Errorf("%s: the attached environment carries the foreman token: %s", tc.name, kv)
			}
		}
	}
}

// TestAttachCommandRefusesWhatItCannotBuild covers the refusals (§4.2
// item 1): an attach without a generated session id has nothing to
// name to the CLI, and one without the bridge's config is a chat
// without brigada's tools — neither is built half-way.
func TestAttachCommandRefusesWhatItCannotBuild(t *testing.T) {
	stubCLI(t)
	a := &Adapter{}
	if _, err := a.AttachCommand(adapter.Job{Prompt: "p", MCPConfig: "/tmp/config.json"}, "", "", ""); err == nil {
		t.Error("an attach without a new session id was built")
	}
	if _, err := a.AttachCommand(adapter.Job{Prompt: "p"}, "", "", "sess-new"); err == nil {
		t.Error("an attach without an MCP config was built")
	}
}

// TestCommandWorkerPathUnchanged covers the other side of §4: a worker
// job — no MCP config — is built exactly as it always was, with no MCP
// flag.
func TestCommandWorkerPathUnchanged(t *testing.T) {
	stubCLI(t)
	var ad Adapter
	cmd, err := ad.Command(adapter.Job{Prompt: "p", Model: "sonnet"}, t.TempDir(), "sess-9")
	if err != nil {
		t.Fatalf("build command: %v", err)
	}
	want := []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
		"--model", "sonnet", "--resume", "sess-9", "--permission-mode", "bypassPermissions"}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("worker args =\n%v\nwant\n%v", cmd.Args, want)
	}
}

// TestCommandPermissionPassThrough pins §5.2: the default mode is
// bypassPermissions with no brigada allowlist, a worker, a fix and a
// review take the same flags for the same permission, a plain mode passes
// verbatim and no mode is "auto" unless the agent names it, and the
// deprecated tools= alias keeps its old meaning.
func TestCommandPermissionPassThrough(t *testing.T) {
	stubCLI(t)
	flags := func(job adapter.Job) []string {
		cmd, err := (&Adapter{}).Command(job, t.TempDir(), "")
		if err != nil {
			t.Fatalf("build command: %v", err)
		}
		i := slices.Index(cmd.Args, "--permission-mode")
		return cmd.Args[i:]
	}
	for _, tc := range []struct {
		perm string
		want []string
	}{
		{"", []string{"--permission-mode", "bypassPermissions"}},
		{"acceptEdits", []string{"--permission-mode", "acceptEdits"}},
		{"plan", []string{"--permission-mode", "plan"}},
		{"none", []string{"--permission-mode", "acceptEdits"}},
		{"Bash(go test:*)+Bash(gofmt:*)", []string{"--permission-mode", "acceptEdits", "--allowedTools", "Bash(go test:*)", "Bash(gofmt:*)"}},
	} {
		worker := flags(adapter.Job{Prompt: "p", Permission: tc.perm})
		review := flags(adapter.Job{Prompt: "p", Permission: tc.perm, Review: true})
		if !slices.Equal(worker, tc.want) {
			t.Errorf("permission %q: worker flags %v, want %v", tc.perm, worker, tc.want)
		}
		if !slices.Equal(review, worker) {
			t.Errorf("permission %q: review flags %v differ from the worker's %v", tc.perm, review, worker)
		}
		if slices.Contains(worker, "default") || slices.Contains(worker, "auto") || slices.Contains(worker, "--disallowedTools") {
			t.Errorf("permission %q: flags %v carry a brigada default", tc.perm, worker)
		}
	}
}

// TestCommandAppendsToolGrants: a task's tool grants widen a
// pattern-scoped claude worker's allowlist — appended, its own patterns
// kept — while a mode-valued permission (bypassPermissions included) keeps
// its scope unchanged (§6.1, §5.2).
func TestCommandAppendsToolGrants(t *testing.T) {
	stubCLI(t)
	flags := func(job adapter.Job) []string {
		cmd, err := (&Adapter{}).Command(job, t.TempDir(), "")
		if err != nil {
			t.Fatalf("build command: %v", err)
		}
		return cmd.Args
	}
	grants := []string{"Bash(git merge --no-commit:*)", "Bash(git checkout:*)"}

	pattern := flags(adapter.Job{Prompt: "p", Permission: "Bash(go test:*)", ToolGrants: grants})
	i := slices.Index(pattern, "--allowedTools")
	if i < 0 {
		t.Fatalf("pattern scope has no --allowedTools: %v", pattern)
	}
	for _, g := range grants {
		if !slices.Contains(pattern[i+1:], g) {
			t.Errorf("pattern scope did not append %q: %v", g, pattern)
		}
	}
	if !slices.Contains(pattern[i+1:], "Bash(go test:*)") {
		t.Errorf("pattern scope lost its own pattern: %v", pattern)
	}

	for _, perm := range []string{"", "acceptEdits", "plan", "none"} {
		got := flags(adapter.Job{Prompt: "p", Permission: perm, ToolGrants: grants})
		if slices.Contains(got, "Bash(git merge --no-commit:*)") || slices.Contains(got, "Bash(git checkout:*)") {
			t.Errorf("permission %q gained a grant: %v", perm, got)
		}
	}
}

// TestCommandForemanPermission: the foreman takes acceptEdits whatever
// mode the agent names, under brigada's own scope.
func TestCommandForemanPermission(t *testing.T) {
	stubCLI(t)
	const config = "/runner-state/mcp/turn-x1/config.json"
	mode := func(perm string) string {
		cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", MCPConfig: config, Permission: perm}, t.TempDir(), "")
		if err != nil {
			t.Fatalf("build command: %v", err)
		}
		return cmd.Args[slices.Index(cmd.Args, "--permission-mode")+1]
	}
	if got := mode(""); got != "acceptEdits" {
		t.Errorf("foreman default mode %q, want acceptEdits", got)
	}
	if got := mode("plan"); got != "acceptEdits" {
		t.Errorf("foreman mode %q, want acceptEdits", got)
	}
}

// TestCommandWorkerHasNoBrigadaScope: a worker carries no allowlist and no
// denylist of brigada's; a foreman turn gets the foreman's scope.
func TestCommandWorkerHasNoBrigadaScope(t *testing.T) {
	stubCLI(t)
	var ad Adapter
	cmd, err := ad.Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatalf("build worker command: %v", err)
	}
	if slices.Contains(cmd.Args, "--allowedTools") || slices.Contains(cmd.Args, "--disallowedTools") || slices.Contains(cmd.Args, "--tools") {
		t.Errorf("worker args carry a brigada tool scope: %v", cmd.Args)
	}

	const config = "/runner-state/mcp/turn-x1/config.json"
	dir := t.TempDir()
	foreman, err := ad.Command(adapter.Job{Prompt: "p", MCPConfig: config}, dir, "")
	if err != nil {
		t.Fatalf("build foreman command: %v", err)
	}
	wantForeman := []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
		"--permission-mode", "acceptEdits", "--mcp-config", config, "--settings", wantSettings(t, dir, ""),
		"--tools", "Read,Grep,Glob,ToolSearch",
		"--allowedTools", strings.Join([]string{
			"mcp__brigada__plan_create", "mcp__brigada__plan_amend", "mcp__brigada__plan_accept", "mcp__brigada__answer", "mcp__brigada__task_restart",
			"mcp__brigada__task_cancel", "mcp__brigada__task_retire", "mcp__brigada__land_retry", "mcp__brigada__task_commit_message", "mcp__brigada__task_wait", "mcp__brigada__check_log", "mcp__brigada__result_read", "mcp__brigada__ask_user",
			"mcp__brigada__retro_mark", "mcp__brigada__retro_decline",
			"mcp__brigada__status", "mcp__brigada__history", "mcp__brigada__issue_read", "mcp__brigada__events",
			"mcp__brigada__capacity", "mcp__brigada__stats"}, ","),
		"--disallowedTools", "Bash,Edit,NotebookEdit,NotebookRead,Write,WebFetch,WebSearch"}
	if !slices.Equal(foreman.Args, wantForeman) {
		t.Errorf("foreman args =\n%v\nwant\n%v", foreman.Args, wantForeman)
	}
}

// TestCommandEnvIsTheRunnersMinusBrigada covers the environment policy
// (§5.1): every headless kind built by Command — a worker, a review and
// a foreman turn — inherits the machine's own variables and the CLI's
// sign-in variables, but not one byte of brigada's — the runner's token,
// the engine's socket, anything BRIGADA-prefixed never reaches the job —
// and runs with CLAUDE_CONFIG_DIR naming the brigada-owned directory,
// never the user's claude home the ambient variable names. It builds for
// linux on every host; TestDarwinHeadlessCommandKeepsTheUsersHome and
// TestDarwinHeadlessCommandWithATokenIsIsolated are the macOS branches.
func TestCommandEnvIsTheRunnersMinusBrigada(t *testing.T) {
	stubCLI(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "runner-secret-9")
	t.Setenv("BRIGADA_ENGINE_SOCKET", "/run/brigada/api.sock")
	t.Setenv("BRIGADA_TOKEN", "engine-secret-9")
	t.Setenv("CLAUDE_CODE_AMBIENT", "keep-me")
	home := brigadaHome(t)
	ambientDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", ambientDir)
	config := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		job  adapter.Job
	}{
		{"worker", adapter.Job{Prompt: "p"}},
		{"review", adapter.Job{Prompt: "p", Review: true}},
		{"foreman turn", adapter.Job{Prompt: "p", Kind: adapter.JobForeman, MCPConfig: config}},
	} {
		cmd, err := (&Adapter{goos: "linux"}).Command(tc.job, t.TempDir(), "")
		if err != nil {
			t.Fatalf("%s: build command: %v", tc.name, err)
		}
		if len(cmd.Env) == 0 {
			t.Fatalf("%s: the command has no environment", tc.name)
		}
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, "BRIGADA_") {
				t.Errorf("%s: brigada's own variable reached the job: %s", tc.name, kv)
			}
			if strings.Contains(kv, "runner-secret-9") || strings.Contains(kv, "engine-secret-9") {
				t.Errorf("%s: a secret value reached the job: %s", tc.name, kv)
			}
		}
		if !slices.Contains(cmd.Env, "CLAUDE_CODE_AMBIENT=keep-me") {
			t.Errorf("%s: the ambient environment did not survive the scrub", tc.name)
		}
		if got := envValues(cmd.Env, "CLAUDE_CONFIG_DIR"); !slices.Equal(got, []string{home}) {
			t.Errorf("%s: CLAUDE_CONFIG_DIR entries = %q, want the brigada directory %q exactly once (ambient %q dropped)", tc.name, got, home, ambientDir)
		}
	}
}

func TestParseEvent(t *testing.T) {
	a := &Adapter{}
	cases := []struct {
		name string
		line string
		want adapter.Event
		ok   bool
	}{
		{"init session", `{"type":"system","subtype":"init","session_id":"sess-7"}`,
			adapter.Event{Kind: adapter.EvSession, SessionID: "sess-7"}, true},
		{"init without session id", `{"type":"system","subtype":"init"}`, adapter.Event{}, false},
		{"system other than init", `{"type":"system","subtype":"compact_border"}`, adapter.Event{}, false},
		{"assistant text", `{"type":"assistant","message":{"content":[{"type":"text","text":"working on it"}]}}`,
			adapter.Event{Kind: adapter.EvMessage, Text: "working on it"}, true},
		// A message that calls a tool is the tool call, whatever prose
		// rides beside it.
		{"assistant tool use wins", `{"type":"assistant","message":{"content":[{"type":"text","text":"let me look"},{"type":"tool_use","name":"Read","id":"toolu-1"}]}}`,
			adapter.Event{Kind: adapter.EvToolStart, Text: "Read"}, true},
		// The call's arguments ride along when the stream carries
		// them: with the name they identify the call (§5.6).
		{"tool use with input", `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"toolu-1","input":{"file_path":"README.md"}}]}}`,
			adapter.Event{Kind: adapter.EvToolStart, Text: "Read", Args: `{"file_path":"README.md"}`}, true},
		{"assistant without content", `{"type":"assistant","message":{"role":"assistant"}}`, adapter.Event{}, false},
		{"tool result ends by id", `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu-1","is_error":false}]}}`,
			adapter.Event{Kind: adapter.EvToolEnd, Text: "toolu-1"}, true},
		// A user line speaking text is the CLI's echo of input, not the
		// worker's progress.
		{"user text is not progress", `{"type":"user","message":{"content":[{"type":"text","text":"the prompt"}]}}`,
			adapter.Event{}, false},
		{"result success carries session and text", `{"type":"result","subtype":"success","is_error":false,"result":"all done","session_id":"sess-7"}`,
			adapter.Event{Kind: adapter.EvSession, SessionID: "sess-7", Text: "all done"}, true},
		{"result success without session id", `{"type":"result","subtype":"success","result":"all done"}`,
			adapter.Event{Kind: adapter.EvMessage, Text: "all done"}, true},
		{"error result by is_error only", `{"type":"result","is_error":true,"result":"the CLI gave up"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "the CLI gave up"}, true},
		{"error result names its subtype when silent", `{"type":"result","subtype":"error_max_turns","is_error":true}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "error_max_turns"}, true},
		{"limit result, mixed case", `{"type":"result","subtype":"error_limit","is_error":true,"result":"Usage LIMIT reached"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: "Usage LIMIT reached"}, true},
		{"auth result", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Not logged in: please run /login"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth, Text: "Not logged in: please run /login"}, true},
		{"resume result", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"No conversation found with session ID: x"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: "No conversation found with session ID: x"}, true},
		// Made shape, not captured: Claude Code 2.1.350 prints this wording
		// on stderr beside a stdout result whose errors array carries it.
		{"resume result, non-UUID made shape (not captured)", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Error: --resume requires a valid session ID or session title when used with --print. Provided value \"ses_0123456789abcdefghijklmnop\" is not a UUID and does not match any session title."}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: `Error: --resume requires a valid session ID or session title when used with --print. Provided value "ses_0123456789abcdefghijklmnop" is not a UUID and does not match any session title.`}, true},
		// The CLI also puts failures on stderr as plain text; on stdout
		// prose the broad table still reads them, the error result's own
		// vocabulary.
		{"plain-text limit line", `⏺ You've hit your usage limit. Try again at 9pm.`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: `⏺ You've hit your usage limit. Try again at 9pm.`}, true},
		{"plain-text auth line", `error: unauthorized (401)`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth, Text: `error: unauthorized (401)`}, true},
		{"plain-text resume line", `No session found: conversation not found for sess-9`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: `No session found: conversation not found for sess-9`}, true},
		{"banner prose", `claude-code 2.0.1 — starting session`, adapter.Event{}, false},
		{"blank line", `   `, adapter.Event{}, false},
		{"unknown type", `{"type":"stream_event","data":"…"}`, adapter.Event{}, false},
		{"not json", `oops`, adapter.Event{}, false},
		{"broken json", `{"type":"assistant","message":`, adapter.Event{}, false},
		{"json that is not an object", `[{"type":"assistant"}]`, adapter.Event{}, false},
	}
	for _, tc := range cases {
		got, ok := a.ParseEvent([]byte(tc.line))
		if ok != tc.ok {
			t.Errorf("%s: ok = %v, want %v", tc.name, ok, tc.ok)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: event = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestParseErrEvent(t *testing.T) {
	fixResetClock(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
	a := &Adapter{}
	pm := "2026-10-15T21:00:00+03:00" // 9pm the machine's zone, the pinned clock's day
	cases := []struct {
		name string
		line string
		want adapter.Event
		ok   bool
	}{
		// The failures the CLI prints only to stderr, before any JSON:
		// plain text named in full, sorted by the strict table — stderr
		// also carries the CLI's warnings, so only a phrase that names
		// the failure itself counts there.
		{"resume failure", `No conversation found with session ID: sess-gone`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: `No conversation found with session ID: sess-gone`}, true},
		{"resume non-UUID failure", `Error: --resume requires a valid session ID or session title when used with --print. Usage: claude -p --resume <session-id|title>. Provided value "ses_0123456789abcdefghijklmnop" is not a UUID and does not match any session title.`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: `Error: --resume requires a valid session ID or session title when used with --print. Usage: claude -p --resume <session-id|title>. Provided value "ses_0123456789abcdefghijklmnop" is not a UUID and does not match any session title.`}, true},
		{"limit, mixed case", `⏺ Usage LIMIT reached — resets at 9pm`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: `⏺ Usage LIMIT reached — resets at 9pm`, LimitUntil: pm}, true},
		{"auth, not logged in", `error: not logged in`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth, Text: `error: not logged in`}, true},
		{"auth, invalid key", `Invalid API key provided`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth, Text: `Invalid API key provided`}, true},
		// A JSON error line parses as it would on stdout: an error
		// result by the broad table, an error object by the strict one.
		{"json error result", `{"type":"result","subtype":"error_limit","is_error":true,"result":"Usage limit reached"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: "Usage limit reached"}, true},
		{"json error naming no known failure", `{"type":"result","is_error":true,"result":"the CLI gave up"}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "the CLI gave up"}, true},
		{"json error object", `{"type":"error","error":{"message":"Usage limit reached — resets at 9pm"}}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, LimitUntil: pm,
				Text: `{"type":"error","error":{"message":"Usage limit reached — resets at 9pm"}}`}, true},
		{"json error object naming no failure", `{"type":"error","error":{"message":"MCP server requires authentication"}}`,
			adapter.Event{}, false},
		// Stderr carries failures only: the CLI's other events belong to
		// its stdout stream, and a line there is not one of them.
		{"json success on stderr", `{"type":"result","subtype":"success","result":"all done","session_id":"sess-7"}`,
			adapter.Event{}, false},
		{"json assistant on stderr", `{"type":"assistant","message":{"content":[{"type":"text","text":"working on it"}]}}`,
			adapter.Event{}, false},
		// Warnings and banners carry nothing to act on: the broad
		// substrings — "authentication", "rate limit", "unauthorized" —
		// are exactly what a harmless stderr line mentions.
		{"mcp server requires authentication", `Warning: MCP server "github" requires authentication; its tools are unavailable`,
			adapter.Event{}, false},
		{"rate-limited retry", `⏳ Rate limited — retrying in 2s (attempt 2/5)`, adapter.Event{}, false},
		{"unauthorized telemetry note", `debug: telemetry push unauthorized (401); skipped`, adapter.Event{}, false},
		{"old limit wording is not the failure", `⏺ You've hit your usage limit. Try again at 9pm.`, adapter.Event{}, false},
		{"unknown session option", `Warning: unknown session option 'strict' ignored`, adapter.Event{}, false},
		{"config file not found", `debug: config file not found, using defaults`, adapter.Event{}, false},
		{"banner", `claude-code 2.0.1 — starting headless session`, adapter.Event{}, false},
		{"blank line", `   `, adapter.Event{}, false},
		{"not json", `oops`, adapter.Event{}, false},
		{"broken json", `{"type":"assistant","message":`, adapter.Event{}, false},
	}
	for _, tc := range cases {
		got, ok := a.ParseErrEvent([]byte(tc.line))
		if ok != tc.ok {
			t.Errorf("%s: ok = %v, want %v", tc.name, ok, tc.ok)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: event = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// TestStderrFixtures reads the CLI's stderr transcripts from testdata/:
// the failure each names is the event it yields, however much noise
// rides around it, and noise alone yields nothing.
func TestStderrFixtures(t *testing.T) {
	fixResetClock(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
	a := &Adapter{}
	pm := "2026-10-15T21:00:00+03:00" // 9pm the machine's zone, the pinned clock's day
	cases := []struct {
		name    string
		fixture string
		events  []adapter.Event
	}{
		{
			name:    "a resume that finds no conversation",
			fixture: "stderr-resume.txt",
			events: []adapter.Event{
				{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed,
					Text: "No conversation found with session ID: sess-gone. Please check the session ID and try again."},
			},
		},
		{
			name:    "a limit hit",
			fixture: "stderr-limit.txt",
			events: []adapter.Event{
				{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, LimitUntil: pm,
					Text: "⏺ Usage limit reached — resets at 9pm."},
			},
		},
		{
			name:    "an auth failure",
			fixture: "stderr-auth.txt",
			events: []adapter.Event{
				{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth,
					Text: "error: Invalid API key provided. Please run /login to authenticate, then try again."},
			},
		},
		{
			// Warnings alone — the harmless lines that mention
			// authentication and rate limits among them — yield nothing.
			name:    "warnings only, auth and rate-limit mentions included",
			fixture: "stderr-noise.txt",
		},
	}
	for _, tc := range cases {
		data, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		var events []adapter.Event
		for _, line := range strings.Split(string(data), "\n") {
			if ev, ok := a.ParseErrEvent([]byte(line)); ok {
				events = append(events, ev)
			}
		}
		if !reflect.DeepEqual(events, tc.events) {
			t.Errorf("%s: events =\n%+v\nwant\n%+v", tc.name, events, tc.events)
		}
	}
}

// parseFixture reads one fixture transcript and returns the events its
// lines produce, in order. The lines that are not events are simply
// absent — which is what the fixtures' malformed lines are there to
// prove.
func parseFixture(t *testing.T, a *Adapter, name string) []adapter.Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var events []adapter.Event
	for _, line := range strings.Split(string(data), "\n") {
		if ev, ok := a.ParseEvent([]byte(line)); ok {
			events = append(events, ev)
		}
	}
	return events
}

// lastSession is the id the runner would write back (§4.2): the last
// session the stream carried.
func lastSession(events []adapter.Event) string {
	id := ""
	for _, e := range events {
		if e.Kind == adapter.EvSession && e.SessionID != "" {
			id = e.SessionID
		}
	}
	return id
}

func TestTranscripts(t *testing.T) {
	a := &Adapter{}
	const normalResult = "Added work.txt.\n\n```json\n{\"status\": \"done\", \"summary\": \"added work.txt\", \"branch\": \"task-7-1\"}\n```"
	const forkedResult = "Applied the review's change.\n\n{\"status\": \"done\", \"summary\": \"applied the review change\"}"
	cases := []struct {
		name       string
		fixture    string
		events     []adapter.Event
		session    string
		resultText string
	}{
		{
			name:    "a normal run with tool calls, malformed lines interleaved",
			fixture: "normal.jsonl",
			events: []adapter.Event{
				{Kind: adapter.EvSession, SessionID: "sess-1"},
				{Kind: adapter.EvMessage, Text: "Reading the task, then adding the file."},
				{Kind: adapter.EvToolStart, Text: "Read", Args: `{"file_path":"README.md"}`},
				{Kind: adapter.EvToolEnd, Text: "toolu-1"},
				{Kind: adapter.EvToolStart, Text: "Edit", Args: `{"file_path":"work.txt"}`},
				{Kind: adapter.EvToolEnd, Text: "toolu-2"},
				{Kind: adapter.EvMessage, Text: "Added work.txt."},
				{Kind: adapter.EvSession, SessionID: "sess-1", Text: normalResult, Usage: &adapter.Usage{InputTokens: usageInt(120), OutputTokens: usageInt(80)}},
			},
			session:    "sess-1",
			resultText: normalResult,
		},
		{
			name:    "a limit hit",
			fixture: "limit.jsonl",
			events: []adapter.Event{
				{Kind: adapter.EvSession, SessionID: "sess-2"},
				{Kind: adapter.EvMessage, Text: "Working on the fix."},
				{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: "You've hit your usage limit. Try again at 9pm."},
			},
			session: "sess-2",
			// No result line came; the last assistant message stands in.
			resultText: "Working on the fix.",
		},
		{
			name:    "an auth failure",
			fixture: "auth.jsonl",
			events: []adapter.Event{
				{Kind: adapter.EvSession, SessionID: "sess-3"},
				{Kind: adapter.EvError, ErrorKind: adapter.ErrAuth, Text: "Invalid API key provided. Please run /login to authenticate, then try again."},
			},
			session: "sess-3",
		},
		{
			// A resume forks the session id: the id the run ends with is
			// the one the next round must resume (§4.2), not the one it
			// started from.
			name:    "a resume that forks the session id",
			fixture: "resume-fork.jsonl",
			events: []adapter.Event{
				{Kind: adapter.EvSession, SessionID: "sess-first"},
				{Kind: adapter.EvMessage, Text: "Continuing the task with the review feedback."},
				{Kind: adapter.EvToolStart, Text: "Edit", Args: `{"file_path":"work.txt"}`},
				{Kind: adapter.EvToolEnd, Text: "toolu-7"},
				{Kind: adapter.EvSession, SessionID: "sess-forked", Text: forkedResult, Usage: &adapter.Usage{InputTokens: usageInt(90), OutputTokens: usageInt(40)}},
			},
			session:    "sess-forked",
			resultText: forkedResult,
		},
		{
			name:    "a resume that finds no session",
			fixture: "resume-not-found.jsonl",
			events: []adapter.Event{
				{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed,
					Text: "No conversation found with session ID: sess-gone. Please check the session ID and try again."},
			},
			session: "",
		},
	}
	for _, tc := range cases {
		events := parseFixture(t, a, tc.fixture)
		if !reflect.DeepEqual(events, tc.events) {
			t.Errorf("%s: events =\n%+v\nwant\n%+v", tc.name, events, tc.events)
		}
		if got := lastSession(events); got != tc.session {
			t.Errorf("%s: session id = %q, want %q", tc.name, got, tc.session)
		}
		if got := a.ResultText(events); got != tc.resultText {
			t.Errorf("%s: ResultText = %q, want %q", tc.name, got, tc.resultText)
		}
	}
}

// TestResultTextNoEvents covers the stream that died saying nothing.
func TestResultTextNoEvents(t *testing.T) {
	if got := (&Adapter{}).ResultText(nil); got != "" {
		t.Errorf("ResultText(nil) = %q, want empty", got)
	}
}

// fixResetClock pins the wall clock and the machine's zone the reset
// reader reads, so a note without a zone has a known answer.
func fixResetClock(t *testing.T, at time.Time) {
	t.Helper()
	oldNow, oldZone := now, localZone
	t.Cleanup(func() { now, localZone = oldNow, oldZone })
	now = func() time.Time { return at }
	loc, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatalf("load Europe/Moscow: %v", err)
	}
	localZone = loc
}

// TestSessionLimit covers the CLI's session-limit message: a limit on
// both streams, with the reset time when it parses and empty when not.
func TestSessionLimit(t *testing.T) {
	fixResetClock(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
	a := &Adapter{}
	live := "You've hit your session limit · resets 6:40pm (Europe/Moscow)"
	monday := "2026-10-19T00:00:00+03:00" // the next Monday, midnight Moscow
	cases := []struct {
		name, line, until string
		at                time.Time // a different clock for this case; zero keeps the pinned one
	}{
		{"live message", live, "2026-10-15T18:40:00+03:00", time.Time{}},
		{"live message as error result", `{"type":"result","is_error":true,"result":"` + live + `"}`, "2026-10-15T18:40:00+03:00", time.Time{}},
		// The CLI's 2026-11 wording, seen live on 2026-11-09: the window
		// named by its span, not by "session".
		{"five-hour message", "You've hit your 5-hour limit · resets 12:30am (Europe/Moscow)", "2026-10-16T00:30:00+03:00", time.Time{}},
		// The errors page's weekly wording: the weekday with a clock,
		// short or full, the zone optional — without one it is the
		// machine's own.
		{"weekly message, full weekday", "You've hit your weekly limit · resets Monday 12:00am (Europe/Moscow)", monday, time.Time{}},
		{"weekly message, short weekday", "You've hit your weekly limit · resets Mon 12:00am (Europe/Moscow)", monday, time.Time{}},
		{"weekly message, no zone is the machine's", "You've hit your weekly limit · resets Monday 12:00am", monday, time.Time{}},
		{"clock message, no zone is the machine's", "You've hit your session limit · resets 6:40pm", "2026-10-15T18:40:00+03:00", time.Time{}},
		// A printed time at or just before now is a retry soon; further
		// past, the weekly note is next week's.
		{"weekly just past, within the grace", "You've hit your weekly limit · resets Monday 12:00am (Europe/Moscow)", "2026-10-19T00:12:00+03:00",
			time.Date(2026, 10, 19, 0, 10, 0, 0, time.FixedZone("MSK", 3*3600))},
		{"weekly past the grace is next week's", "You've hit your weekly limit · resets Monday 12:00am (Europe/Moscow)", "2026-10-26T00:00:00+03:00",
			time.Date(2026, 10, 19, 0, 20, 0, 0, time.FixedZone("MSK", 3*3600))},
		// The errors page's dated spend-cap wording: 00:00 of the day,
		// the next day when it is today, next year's when it is back.
		// Both streams name it in full. A date followed by a clock, a
		// year, or a day the calendar does not have is not this form: it
		// gives no time, never a guess.
		{"dated reset", "spend limit reached · resets Dec 1", "2026-12-01T00:00:00+03:00", time.Time{}},
		{"dated reset today rolls to tomorrow", "spend limit reached · resets Oct 15", "2026-10-16T00:00:00+03:00", time.Time{}},
		{"dated reset back is next year's", "spend limit reached · resets Oct 14", "2027-10-14T00:00:00+03:00", time.Time{}},
		{"dated reset with a clock is no time", "spend limit reached · resets Dec 1, 4pm (Europe/Moscow)", "", time.Time{}},
		{"dated reset with a year is no time", "spend limit reached · resets Jan 2027", "", time.Time{}},
		{"impossible day is no time", "spend limit reached · resets Feb 30", "", time.Time{}},
		// A printed time at or just before now is a retry soon, even
		// across midnight: the occurrence just gone belongs to
		// yesterday, or to the previous week for a weekday.
		{"clock just past, across midnight", "You've hit your session limit · resets 11:55pm", "2026-10-16T00:07:00+03:00",
			time.Date(2026, 10, 16, 0, 5, 0, 0, time.FixedZone("MSK", 3*3600))},
		{"weekly just past, across midnight", "You've hit your weekly limit · resets Sunday 11:55pm (Europe/Moscow)", "2026-10-19T00:07:00+03:00",
			time.Date(2026, 10, 19, 0, 5, 0, 0, time.FixedZone("MSK", 3*3600))},
		{"time already past rolls to tomorrow", "You've hit your session limit · resets 9:00am (Europe/Moscow)", "2026-10-16T09:00:00+03:00", time.Time{}},
		{"no time suffix", "You've hit your session limit", "", time.Time{}},
		{"unknown zone", "You've hit your session limit · resets 6:40pm (Mars/Olympus)", "", time.Time{}},
		{"bad hour", "You've hit your session limit · resets 13:40pm (Europe/Moscow)", "", time.Time{}},
	}
	parsers := map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent}
	for _, tc := range cases {
		if !tc.at.IsZero() {
			at := tc.at
			now = func() time.Time { return at }
		}
		for name, parse := range parsers {
			ev, ok := parse([]byte(tc.line))
			if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != adapter.ErrLimit {
				t.Errorf("%s/%s: event = %+v, ok = %v, want a limit error", tc.name, name, ev, ok)
				continue
			}
			if ev.LimitUntil != tc.until {
				t.Errorf("%s/%s: LimitUntil = %q, want %q", tc.name, name, ev.LimitUntil, tc.until)
			}
		}
		if !tc.at.IsZero() {
			pinned := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
			now = func() time.Time { return pinned }
		}
	}
}

func TestModelLimitNamesOnlyTheLimitPhrase(t *testing.T) {
	fixResetClock(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name, text, model string
	}{
		{"Opus", "You've hit your Opus limit · resets 6:40pm (Europe/Moscow)", "opus"},
		{"Sonnet", "You've hit your Sonnet limit · resets 6:40pm (Europe/Moscow)", "sonnet"},
		{"the hint is not the limit", "You've hit your Opus limit · resets 6:40pm (Europe/Moscow); switch to Sonnet", "opus"},
		{"a usage limit hint does not hide Opus", "You've hit your Opus limit · resets 6:40pm (Europe/Moscow) · /upgrade to increase your usage limit", "opus"},
		{"a rate limit hint does not hide Opus", "You've hit your Opus limit · resets 6:40pm (Europe/Moscow) · this is not a rate limit", "opus"},
		{"a usage limit reached hint does not hide Opus", "You've hit your Opus limit · resets 6:40pm (Europe/Moscow) · usage limit reached", "opus"},
		{"a usage limit hint does not hide Sonnet", "You've hit your Sonnet limit · resets 6:40pm (Europe/Moscow) · /upgrade to increase your usage limit", "sonnet"},
		{"a session limit names no model", "You've hit your session limit · resets 6:40pm (Europe/Moscow); switch to Sonnet", ""},
		{"a hint repeating a limit phrase is not the limit", "You've hit your session limit · resets 6:40pm (Europe/Moscow); later hit your Opus limit", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, parse := range map[string]func([]byte) (adapter.Event, bool){
				"stdout": (&Adapter{}).ParseEvent, "stderr": (&Adapter{}).ParseErrEvent,
			} {
				ev, ok := parse([]byte(tc.text))
				if !ok || ev.ErrorKind != adapter.ErrLimit || ev.LimitModel != tc.model {
					t.Errorf("%s: event = %+v, ok = %v, want limit model %q", name, ev, ok, tc.model)
				}
			}
		})
	}
}

// TestThrottleLimit: the errors page's server-side throttle messages —
// "Server is temporarily limiting requests" and "Request rejected
// (429)" — are a limit held thirty minutes, unless the text names a
// reset time of its own.
func TestThrottleLimit(t *testing.T) {
	fixResetClock(t, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))
	a := &Adapter{}
	cases := []struct {
		name, line, until string
	}{
		{"throttle", `API Error: Server is temporarily limiting requests (not your usage limit)`, "2026-10-15T12:30:00Z"},
		{"rejected 429", `API Error: Request rejected (429) · this may be a temporary capacity issue. If it persists, check https://status.claude.com.`, "2026-10-15T12:30:00Z"},
		{"a reset time in the text wins", `API Error: Server is temporarily limiting requests (not your usage limit), resets 6:40pm (Europe/Moscow)`, "2026-10-15T18:40:00+03:00"},
		{"stdout prose", `Server is temporarily limiting requests (not your usage limit)`, "2026-10-15T12:30:00Z"},
	}
	// Both tables name the throttles in full: stderr prints them once
	// automatic retries end, and the runner still weighs stderr against
	// a non-zero exit.
	parsers := map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent}
	for _, tc := range cases {
		for name, parse := range parsers {
			ev, ok := parse([]byte(tc.line))
			if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != adapter.ErrLimit {
				t.Errorf("%s/%s: event = %+v, ok = %v, want a limit error", tc.name, name, ev, ok)
				continue
			}
			if ev.LimitUntil != tc.until {
				t.Errorf("%s/%s: LimitUntil = %q, want %q", tc.name, name, ev.LimitUntil, tc.until)
			}
		}
	}
}

// TestCommandReviewHasNoReadOnlyDefault: a reviewer runs under the agent's
// permission like a worker (the runner discards its tree), and the
// isolation flags stay.
func TestCommandReviewHasNoReadOnlyDefault(t *testing.T) {
	stubCLI(t)
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Review: true}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(cmd.Args, " ")
	for _, want := range []string{"--permission-mode bypassPermissions", "--setting-sources user", "--strict-mcp-config"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q: %s", want, args)
		}
	}
	for _, bad := range []string{"--allowedTools", "--disallowedTools", "--tools", "--permission-mode default", "auto"} {
		if strings.Contains(args, bad) {
			t.Errorf("review args carry %q: %s", bad, args)
		}
	}
}

// TestForemanRunsInTheCheckout: both foreman bodies run in the working
// directory they are given — the reading checkout — with no extra
// directory to read, no additional-CLAUDE.md switch, the edit denials
// kept, --strict-mcp-config only on the headless turn, and the
// read-scope hook's root bound to that same checkout on both.
func TestForemanRunsInTheCheckout(t *testing.T) {
	stubCLI(t)
	ad := &Adapter{}
	job := adapter.Job{MCPConfig: "/runner/mcp/config.json", Model: "opus", Effort: "high", Permission: "bypassPermissions"}
	const checkout = "/runner/foreman/1/repo"
	headless, err := ad.Command(job, checkout, "saved")
	if err != nil {
		t.Fatal(err)
	}
	attached, err := ad.AttachCommand(job, checkout, "saved", "new")
	if err != nil {
		t.Fatal(err)
	}
	for name, strict := range map[string]bool{"headless": true, "attached": false} { // attach loads the user's own servers
		cmd := headless
		if name == "attached" {
			cmd = attached
		}
		if slices.Contains(cmd.Args, "--strict-mcp-config") != strict {
			t.Errorf("%s: --strict-mcp-config present = %v, want %v: %v", name, !strict, strict, cmd.Args)
		}
		if i := slices.Index(cmd.Args, "--mcp-config"); i < 0 || cmd.Args[i+1] != job.MCPConfig {
			t.Errorf("%s: bridge config missing: %v", name, cmd.Args)
		}
		for flag, want := range map[string]string{"--model": "opus", "--effort": "high"} {
			if i := slices.Index(cmd.Args, flag); i < 0 || cmd.Args[i+1] != want {
				t.Errorf("%s: %s %s missing: %v", name, flag, want, cmd.Args)
			}
		}
	}
	for name, cmd := range map[string]*exec.Cmd{"headless": headless, "attached": attached} {
		if slices.Contains(cmd.Args, "--add-dir") {
			t.Errorf("--add-dir survived: %v", cmd.Args)
		}
		i := slices.Index(cmd.Args, "--disallowedTools")
		if i < 0 {
			t.Fatalf("missing edit denials: %v", cmd.Args)
		}
		deniedList := flagList(cmd.Args, "--disallowedTools")
		wantGroups := 1
		if name == "headless" {
			if got := flagList(cmd.Args, "--tools"); !slices.Equal(got, []string{"Read,Grep,Glob,ToolSearch"}) {
				t.Errorf("headless: --tools = %v, want [Read,Grep,Glob,ToolSearch]", got)
			}
			deniedList = csvFlag(cmd.Args, "--disallowedTools")
		} else {
			wantGroups = 2
			if slices.Contains(cmd.Args, "--tools") {
				t.Errorf("attached: unexpected --tools: %v", cmd.Args)
			}
		}
		denied := []string{"Bash", "Edit", "NotebookEdit", "Write", "WebFetch", "WebSearch"}
		if name == "headless" {
			denied = append(denied, "NotebookRead")
		}
		for _, tool := range denied {
			if !slices.Contains(deniedList, tool) {
				t.Errorf("%s: %s no longer denied: %v", name, tool, cmd.Args)
			}
		}
		if slices.Contains(cmd.Env, "CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=1") {
			t.Error("additional CLAUDE.md loading still switched on")
		}
		if cmd.Dir != checkout {
			t.Errorf("session cwd = %s, want the checkout %s", cmd.Dir, checkout)
		}
		// The read scope is bound to the checkout itself: the hook the
		// settings carry names it as the one root.
		i = slices.Index(cmd.Args, "--settings")
		if i < 0 {
			t.Fatalf("the foreman session carries no settings: %v", cmd.Args)
		}
		var doc foremanSettings
		if err := json.Unmarshal([]byte(cmd.Args[i+1]), &doc); err != nil {
			t.Fatalf("the settings are not JSON: %v", err)
		}
		var groups int
		if doc.Hooks != nil {
			groups = len(doc.Hooks.PreToolUse)
		}
		if groups != wantGroups || len(doc.Hooks.PreToolUse[0].Hooks) != 1 {
			t.Fatalf("the settings carry %d PreToolUse groups, want %d: %s", groups, wantGroups, cmd.Args[i+1])
		}
		want := shellQuote(checkout)
		if got := doc.Hooks.PreToolUse[0].Hooks[0].Command; !strings.Contains(got, ReadScopeSubcommand+" --root "+want) {
			t.Errorf("the read-scope hook's root = %q, want the checkout %q", got, checkout)
		}
		if name == "attached" {
			group := doc.Hooks.PreToolUse[1]
			if group.Matcher != unregisteredToolsMatcherPattern || len(group.Hooks) != 1 ||
				group.Hooks[0].Command != doc.Hooks.PreToolUse[0].Hooks[0].Command {
				t.Errorf("attached: the unregistered-tools hook = %+v, want the checkout's readscope command", group)
			}
		}
	}
}

// TestForemanSettings pins what the foreman session's settings carry
// (§4.1): a PreToolUse hook on Read, Grep and Glob — the one mechanism
// that binds every agent in the session, subagents included, and whose
// block no allow rule lifts — with the session's working directory, the
// reading checkout, as its one allowed root, and brigada's own binary
// as the hook command. The status line, when one is set, rides the same
// settings beside the hook; a headless turn carries the hook alone. The
// decisions the hook makes are TestReadScopeDeny's, in readscope_test.
func TestForemanSettings(t *testing.T) {
	stubCLI(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("find the test binary: %v", err)
	}
	root := t.TempDir()
	const statusLine = "'/opt/brigada' status --line"
	for name, tc := range map[string]struct {
		statusLine string
		job        adapter.Job
	}{
		"headless turn": {"", adapter.Job{Prompt: "p", MCPConfig: "/runner/mcp/config.json"}},
		"attach":        {statusLine, adapter.Job{Prompt: "p", MCPConfig: "/runner/mcp/config.json", StatusLine: statusLine}},
	} {
		var settings string
		if tc.statusLine == "" {
			cmd, err := (&Adapter{}).Command(tc.job, root, "")
			if err != nil {
				t.Fatalf("%s: build command: %v", name, err)
			}
			i := slices.Index(cmd.Args, "--settings")
			if i < 0 {
				t.Fatalf("%s: the headless turn carries no settings: %v", name, cmd.Args)
			}
			settings = cmd.Args[i+1]
		} else {
			cmd, err := (&Adapter{}).AttachCommand(tc.job, root, "", "sess-new")
			if err != nil {
				t.Fatalf("%s: build attached session: %v", name, err)
			}
			i := slices.Index(cmd.Args, "--settings")
			if i < 0 {
				t.Fatalf("%s: the attached session carries no settings: %v", name, cmd.Args)
			}
			settings = cmd.Args[i+1]
		}
		var doc foremanSettings
		if err := json.Unmarshal([]byte(settings), &doc); err != nil {
			t.Fatalf("%s: the settings are not JSON: %v", name, err)
		}
		// The user's own settings, which a headless turn loads through
		// --setting-sources user and an attach loads anyway, could
		// switch every hook off with disableAllHooks; the session's own
		// settings pin it back on, and outrank theirs.
		if doc.DisableAllHooks {
			t.Errorf("%s: the session settings do not pin disableAllHooks off: %s", name, settings)
		}
		if !strings.Contains(settings, `"disableAllHooks":false`) {
			t.Errorf("%s: the settings JSON leaves disableAllHooks unsaid: %s", name, settings)
		}
		wantGroups := 1
		if tc.statusLine != "" {
			wantGroups = 2
		}
		if doc.Hooks == nil || len(doc.Hooks.PreToolUse) != wantGroups {
			t.Fatalf("%s: got %d PreToolUse groups, want %d: %s", name, len(doc.Hooks.PreToolUse), wantGroups, settings)
		}
		group := doc.Hooks.PreToolUse[0]
		if group.Matcher != "^(Read|Grep|Glob)$" {
			t.Errorf("%s: matcher = %q, want the three file tools anchored", name, group.Matcher)
		}
		if len(group.Hooks) != 1 || group.Hooks[0].Type != "command" {
			t.Fatalf("%s: the hook group is not one command: %s", name, settings)
		}
		wantCommand := shellQuote(exe) + " " + ReadScopeSubcommand + " --root " + shellQuote(root)
		if got := group.Hooks[0].Command; got != wantCommand {
			t.Errorf("%s: hook command = %q, want %q", name, got, wantCommand)
		}
		if tc.statusLine != "" {
			extra := doc.Hooks.PreToolUse[1]
			if extra.Matcher != "^(NotebookRead|MultiEdit)$" || len(extra.Hooks) != 1 || extra.Hooks[0].Command != wantCommand {
				t.Errorf("%s: unregistered-tools group = %+v, want the readscope command on the checkout", name, extra)
			}
		}
		if tc.statusLine == "" {
			if doc.StatusLine != nil {
				t.Errorf("%s: a headless turn carries a status line: %s", name, settings)
			}
			continue
		}
		if doc.StatusLine == nil || doc.StatusLine.Command != statusLine ||
			doc.StatusLine.Type != "command" || doc.StatusLine.RefreshInterval != statusLineRefreshSeconds {
			t.Errorf("%s: the status line did not survive beside the hook: %s", name, settings)
		}
	}
}

// TestAttachOmitsUnregisteredToolsFromDenyList: an attach leaves
// NotebookRead and MultiEdit off --disallowedTools — Claude Code 2.1.350
// warns that each deny rule matches no tool — while keeping the shell,
// the registered editing tools and the web tools denied, and the whole
// bridge allowed, whatever the read-scope switch says.
func TestAttachOmitsUnregisteredToolsFromDenyList(t *testing.T) {
	stubCLI(t)
	const config = "/runner-state/mcp/turn-x1/config.json"
	for _, noReadScope := range []bool{false, true} {
		cmd, err := (&Adapter{NoReadScope: noReadScope}).AttachCommand(adapter.Job{Prompt: "p", MCPConfig: config}, t.TempDir(), "", "sess-new")
		if err != nil {
			t.Fatalf("NoReadScope=%v: build attached session: %v", noReadScope, err)
		}
		denied := flagList(cmd.Args, "--disallowedTools")
		for _, tool := range []string{"Bash", "Edit", "NotebookEdit", "Write", "WebFetch", "WebSearch"} {
			if !slices.Contains(denied, tool) {
				t.Errorf("NoReadScope=%v: %s is not denied: %v", noReadScope, tool, denied)
			}
		}
		for _, tool := range []string{"NotebookRead", "MultiEdit"} {
			if slices.Contains(denied, tool) {
				t.Errorf("NoReadScope=%v: %s is on the deny list, where the CLI warns it matches no tool: %v", noReadScope, tool, denied)
			}
		}
		if allowed, wantAllowed := flagList(cmd.Args, "--allowedTools"), func() []string {
			a, _ := foremanToolScope()
			return a
		}(); !slices.Equal(allowed, wantAllowed) {
			t.Errorf("NoReadScope=%v: allowed tools = %v, want the foreman's %v", noReadScope, allowed, wantAllowed)
		}
	}
}

// TestAttachSettingsRefuseUnregisteredTools: every attach carries a
// PreToolUse group matching NotebookRead and MultiEdit with the
// readscope command rooted at the working directory — even with
// NoReadScope, where the file-tools group is absent.
func TestAttachSettingsRefuseUnregisteredTools(t *testing.T) {
	stubCLI(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	wantCommand := shellQuote(exe) + " " + ReadScopeSubcommand + " --root " + shellQuote(root)
	for _, noReadScope := range []bool{false, true} {
		cmd, err := (&Adapter{NoReadScope: noReadScope}).AttachCommand(
			adapter.Job{Prompt: "p", MCPConfig: "/c.json", StatusLine: "true"}, root, "", "sess-new")
		if err != nil {
			t.Fatalf("NoReadScope=%v: %v", noReadScope, err)
		}
		doc := settingsOf(t, cmd.Args)
		if doc.DisableAllHooks {
			t.Errorf("NoReadScope=%v: disableAllHooks is not pinned off", noReadScope)
		}
		if doc.Hooks == nil {
			t.Fatalf("NoReadScope=%v: no hooks in the attach's settings", noReadScope)
		}
		groups := doc.Hooks.PreToolUse
		if len(groups) == 0 || groups[len(groups)-1].Matcher != unregisteredToolsMatcherPattern ||
			len(groups[len(groups)-1].Hooks) != 1 || groups[len(groups)-1].Hooks[0].Command != wantCommand {
			t.Fatalf("NoReadScope=%v: unregistered-tools group missing or wrong: %+v", noReadScope, groups)
		}
		if noReadScope && len(groups) != 1 {
			t.Errorf("NoReadScope=true: got %d groups, want only the unregistered-tools group", len(groups))
		}
		if !noReadScope && (len(groups) != 2 || groups[0].Matcher != readScopeMatcherPattern || groups[0].Hooks[0].Command != wantCommand) {
			t.Errorf("NoReadScope=false: got %+v, want the file-tools group then the unregistered-tools group", groups)
		}
	}
}

// TestAttachReadScopeStillJudgesFileTools: running the attach's hook
// commands as the CLI does still admits Read, Grep and Glob inside the
// working directory and refuses them outside it.
func TestAttachReadScopeStillJudgesFileTools(t *testing.T) {
	stubCLI(t)
	root, outside := t.TempDir(), t.TempDir()
	cmd, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: "p", MCPConfig: "/c.json"}, root, "", "sess-new")
	if err != nil {
		t.Fatal(err)
	}
	doc := settingsOf(t, cmd.Args)
	if doc.Hooks == nil || len(doc.Hooks.PreToolUse) != 2 {
		t.Fatalf("attach settings groups = %+v, want the read-scope and unregistered-tools groups", doc.Hooks)
	}
	for _, group := range doc.Hooks.PreToolUse {
		hook := group.Hooks[0].Command
		for _, tc := range []struct {
			tool, input string
			want        int
		}{
			{"Read", readInput(filepath.Join(root, "a.md")), 0},
			{"Grep", `{"pattern":"a","path":` + mustJSON(t, root) + `}`, 0},
			{"Glob", `{"pattern":"*.go","path":` + mustJSON(t, root) + `}`, 0},
			{"Read", readInput(filepath.Join(outside, "a.md")), 2},
			{"Grep", `{"pattern":"a","path":` + mustJSON(t, outside) + `}`, 2},
			{"Glob", `{"pattern":"*.go","path":` + mustJSON(t, outside) + `}`, 2},
		} {
			if got := runHook(t, hook, hookJSON(tc.tool, root, tc.input)); got != tc.want {
				t.Errorf("matcher %s: %s: hook exit = %d, want %d", group.Matcher, tc.tool, got, tc.want)
			}
		}
	}
}

func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestScopeText pins the registration's spelling of a worker scope.
func TestScopeText(t *testing.T) {
	if got := ScopeText(nil); got != "" {
		t.Errorf("unset scope text = %q, want empty: no tools= means no scope to show", got)
	}
	if got := ScopeText([]string{}); got != "none" {
		t.Errorf("explicit none text = %q, want none", got)
	}
	if got := ScopeText([]string{"Bash(npm test:*)", "Bash(npx jest:*)"}); got != "Bash(npm test:*)+Bash(npx jest:*)" {
		t.Errorf("override text = %q", got)
	}
}
