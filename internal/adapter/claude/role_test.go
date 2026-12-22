package claude

// TestMain first moves the home directory to a throwaway one (see
// testsupport.IsolateHome): Command makes a brigada-owned configuration
// directory below the user cache directory, which the default check
// must never reach. It then lets the test binary stand in for brigada
// as the scope hooks' command: the settings name os.Executable() — this
// binary in a test — with the readscope subcommand, so a hook run by a
// test is judged by ScopeDeny as the real subcommand judges it.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	if len(os.Args) > 1 && os.Args[1] == ReadScopeSubcommand {
		os.Exit(testHookMain(os.Args[2:], os.Stdin, os.Stderr))
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// testHookMain is cmd/brigada's runReadScope reduced to its decision:
// repeatable --root, the payload on stdin, exit 2 to block.
func testHookMain(args []string, stdin io.Reader, stderr io.Writer) int {
	var roots []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if i+1 >= len(args) {
				return 2
			}
			roots = append(roots, args[i+1])
			i++
		default:
			return 2
		}
	}
	payload, err := io.ReadAll(stdin)
	if err != nil {
		return 2
	}
	if reason, deny := ScopeDeny(roots, payload); deny {
		fmt.Fprintln(stderr, reason)
		return 2
	}
	return 0
}

// flagList returns the values following flag in args, up to the next
// flag.
func flagList(args []string, flag string) []string {
	i := slices.Index(args, flag)
	if i < 0 {
		return nil
	}
	var out []string
	for _, a := range args[i+1:] {
		if strings.HasPrefix(a, "--") {
			break
		}
		out = append(out, a)
	}
	return out
}

// csvFlag returns the tools of a flag given as one comma-separated value.
func csvFlag(args []string, flag string) []string {
	vals := flagList(args, flag)
	if len(vals) != 1 {
		return nil
	}
	var out []string
	for _, v := range strings.Split(vals[0], ",") {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// settingsOf decodes the --settings JSON of an argv.
func settingsOf(t *testing.T, args []string) foremanSettings {
	t.Helper()
	i := slices.Index(args, "--settings")
	if i < 0 {
		t.Fatalf("argv carries no --settings: %v", args)
	}
	var s foremanSettings
	if err := json.Unmarshal([]byte(args[i+1]), &s); err != nil {
		t.Fatalf("decode settings %q: %v", args[i+1], err)
	}
	return s
}

// TestCommandForemanArgvPinned pins the foreman turn's argv byte for
// byte, its settings JSON spelled out literally: the shared session-turn
// path serves the foreman turn alone.
func TestCommandForemanArgvPinned(t *testing.T) {
	stubCLI(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const config = "/runner-state/mcp/turn-x1/config.json"
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Model: "opus", MCPConfig: config, ReadDirs: []string{"/extra/one"}}, dir, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	settings := `{"disableAllHooks":false,"hooks":{"PreToolUse":[{"matcher":"^(Read|Grep|Glob)$","hooks":[{"type":"command","command":"'` +
		exe + `' readscope --root '` + dir + `'"}]}]}}`
	want := []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "user", "--strict-mcp-config",
		"--model", "opus", "--resume", "sess-1",
		"--permission-mode", "acceptEdits", "--mcp-config", config, "--settings", settings,
		"--tools", "Read,Grep,Glob,ToolSearch",
		"--allowedTools", strings.Join([]string{
			"mcp__brigada__plan_create", "mcp__brigada__plan_amend", "mcp__brigada__plan_accept", "mcp__brigada__answer", "mcp__brigada__task_restart",
			"mcp__brigada__task_cancel", "mcp__brigada__task_retire", "mcp__brigada__land_retry", "mcp__brigada__task_commit_message", "mcp__brigada__task_wait", "mcp__brigada__check_log", "mcp__brigada__result_read", "mcp__brigada__ask_user",
			"mcp__brigada__retro_mark", "mcp__brigada__retro_decline",
			"mcp__brigada__status", "mcp__brigada__history", "mcp__brigada__issue_read", "mcp__brigada__events",
			"mcp__brigada__capacity", "mcp__brigada__stats"}, ","),
		"--disallowedTools", "Bash,Edit,NotebookEdit,NotebookRead,Write,WebFetch,WebSearch",
		"--add-dir", "/extra/one"}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("foreman args =\n%q\nwant\n%q", cmd.Args, want)
	}
	kindCmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Model: "opus", MCPConfig: config, Kind: adapter.JobForeman, ReadDirs: []string{"/extra/one"}}, dir, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kindCmd.Args, want) {
		t.Errorf("foreman-kind args =\n%q\nwant the foreman's\n%q", kindCmd.Args, want)
	}
}

// runHook runs a settings hook command through the shell, as the CLI
// does, with payload on stdin, and returns its exit code.
func runHook(t *testing.T, command string, payload []byte) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Stdin = bytes.NewReader(payload)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	t.Fatalf("run hook %q: %v", command, err)
	return -1
}
