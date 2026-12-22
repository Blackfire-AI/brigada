package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The relative-state-directory attach tests run the client command
// against the in-process engine with a --state-dir (or a config file's
// state_dir) that names the engine's directory relatively from the
// working directory. The chat runs in the foreman checkout, so every
// path the client hands the chat — the MCP config, the socket inside
// it, the working directory itself — must be
// absolute to be found from there.

// shortCloneParent clones the remote into a short directory and puts
// the state directory inside it: the working directory names the
// project, the state directory's base name is a relative path naming it
// from there, and the socket stays under its cap.
func shortCloneParent(t *testing.T, remote string) (clone, state string) {
	t.Helper()
	clone, err := os.MkdirTemp("", "bs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(clone) })
	if out, err := exec.Command("git", "clone", "-q", remote, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone %s: %v: %s", remote, err, out)
	}
	state = filepath.Join(clone, "s")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	return clone, state
}

// claudeConfigStandIn offers a claude adapter whose binary records its
// argv and copies the MCP config its --mcp-config names into the
// checkout, so the test reads the config the chat was given even after
// the attach removed it.
func claudeConfigStandIn(t *testing.T) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "claude")
	body := `#!/bin/sh
printf '%s\0' "$@" > argv.txt
prev=
for a in "$@"; do
  if [ "$prev" = --mcp-config ] && [ -f "$a" ]; then cp "$a" mcp.tmp && mv mcp.tmp mcp.txt; fi
  prev="$a"
done
`
	if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	orig := adapterForAttach
	adapterForAttach = func(harness string) (adapter.Adapter, bool) {
		return &claude.Adapter{Binary: script}, harness == "claude"
	}
	t.Cleanup(func() { adapterForAttach = orig })
}

// opencodeChatStandIn offers an opencode adapter whose binary answers
// --version with version, lists one used session of its working
// directory, records the chat's environment there, and makes one
// request with the hold's token — the sign that the chat was used, so
// the release stores the session id even when the chat ends at once.
func opencodeChatStandIn(t *testing.T, version, session string) {
	t.Helper()
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	script := filepath.Join(t.TempDir(), "opencode")
	body := `#!/bin/sh
case " $* " in
*' --version '*) echo '` + version + `'; exit 0 ;;
*' session list '*) printf '[{"id":"` + session + `","directory":"%s","created":1,"updated":9999999999999}]' "$(pwd -P)"; exit 0 ;;
esac
env > env.tmp
mv env.tmp env.txt
sock=$(printf '%s' "$OPENCODE_CONFIG_CONTENT" | sed -n 's/.*"--socket","\([^"]*\)".*/\1/p')
tok=$(printf '%s' "$OPENCODE_CONFIG_CONTENT" | sed -n 's/.*{file:\([^}]*\)}.*/\1/p')
curl -s --unix-socket "$sock" -H "Authorization: Bearer $(cat "$tok")" http://localhost/v1/status > /dev/null
`
	if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	orig := adapterForAttach
	adapterForAttach = func(string) (adapter.Adapter, bool) { return &opencode.Adapter{Binary: script}, true }
	t.Cleanup(func() { adapterForAttach = orig })
}

// recordedEnv reads one variable out of a session's recorded environment.
func recordedEnv(t *testing.T, env, name string) string {
	t.Helper()
	for _, kv := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	t.Fatalf("the recorded environment has no %s", name)
	return ""
}

// waitAttachEnd waits the attach command out, failing on a nonzero exit.
func waitAttachEnd(t *testing.T, errOut *syncBuffer, done chan int) {
	t.Helper()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("attach exit %d: %s", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("attach did not end")
	}
}

// checkClaudeConfigAbsolute asserts the --mcp-config argument and the
// socket inside the copied config are absolute and name the caller's
// state directory, and that the config died with the chat.
func checkClaudeConfigAbsolute(t *testing.T, e *attachEnv, argv []string) {
	t.Helper()
	i := slices.Index(argv, "--mcp-config")
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("attach lacks --mcp-config: %v", argv)
	}
	config := argv[i+1]
	if !filepath.IsAbs(config) {
		t.Fatalf("the --mcp-config argument = %q, want an absolute path", config)
	}
	if !strings.HasPrefix(config, e.stateDir+string(filepath.Separator)) {
		t.Errorf("the --mcp-config argument = %q, want it under the caller's state directory %s", config, e.stateDir)
	}
	var cfg struct {
		Servers map[string]struct {
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(e.scratchFile(t, "mcp.txt")), &cfg); err != nil {
		t.Fatalf("decode the copied MCP config: %v", err)
	}
	args := cfg.Servers["brigada"].Args
	j := slices.Index(args, "--socket")
	if j < 0 || j+1 >= len(args) {
		t.Fatalf("the config's bridge args = %v, want --socket", args)
	}
	if socket := args[j+1]; !filepath.IsAbs(socket) || socket != e.socket {
		t.Errorf("the socket in the config = %q, want the caller's absolute %s", socket, e.socket)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Errorf("the MCP config outlived the attach: %v", err)
	}
}

// TestAttachRelativeStateDirClaudeConfigIsAbsolute: a foreman attach
// with a relative --state-dir hands the claude CLI an absolute
// --mcp-config whose socket is the caller's absolute one, and the
// config is removed when the chat ends.
func TestAttachRelativeStateDirClaudeConfigIsAbsolute(t *testing.T) {
	remote := testsupport.NewGitRemote(t)
	clone, state := shortCloneParent(t, remote)
	e := newAttachEnvIn(t, state, remote, "claude", "sonnet")
	t.Chdir(clone)
	claudeConfigStandIn(t)
	_, errOut, done := e.runAttachCmdOn(t, filepath.Base(state))
	waitAttachEnd(t, errOut, done)
	checkClaudeConfigAbsolute(t, e, strings.Split(e.scratchFile(t, "argv.txt"), "\x00"))
}

// TestAttachRelativeStateDirOpencodeSocketIsAbsolute: the same on an
// opencode chat — the bridge's socket and the token's value file inside
// the config content are absolute and name the caller's state directory.
func TestAttachRelativeStateDirOpencodeSocketIsAbsolute(t *testing.T) {
	remote := testsupport.NewGitRemote(t)
	clone, state := shortCloneParent(t, remote)
	e := newAttachEnvIn(t, state, remote, "opencode", "p/m")
	t.Chdir(clone)
	opencodeChatStandIn(t, "opencode v2.4.2", "ses_used")
	_, errOut, done := e.runAttachCmdOn(t, filepath.Base(state))
	waitAttachEnd(t, errOut, done)
	content := recordedEnv(t, e.scratchFile(t, "env.txt"), "OPENCODE_CONFIG_CONTENT")
	var doc struct {
		MCP map[string]struct {
			Command     []string          `json:"command"`
			Environment map[string]string `json:"environment"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("decode the config content: %v", err)
	}
	cmd := doc.MCP["brigada"].Command
	i := slices.Index(cmd, "--socket")
	if i < 0 || i+1 >= len(cmd) {
		t.Fatalf("the bridge's command = %v, want --socket", cmd)
	}
	if socket := cmd[i+1]; !filepath.IsAbs(socket) || socket != e.socket {
		t.Errorf("the bridge's socket = %q, want the caller's absolute %s", socket, e.socket)
	}
	token := doc.MCP["brigada"].Environment["BRIGADA_TOKEN"]
	path, ok := strings.CutPrefix(token, "{file:")
	if !ok || !strings.HasSuffix(path, "}") {
		t.Fatalf("the bridge's token = %q, want a {file:...} substitution", token)
	}
	if p := strings.TrimSuffix(path, "}"); !filepath.IsAbs(p) || !strings.HasPrefix(p, e.stateDir+string(filepath.Separator)) {
		t.Errorf("the token's file = %q, want it absolute under %s", p, e.stateDir)
	}
}

// TestAttachRelativeConfigStateDirIsAbsolute: a relative state_dir in a
// config file passed via --config is resolved the same way.
func TestAttachRelativeConfigStateDirIsAbsolute(t *testing.T) {
	remote := testsupport.NewGitRemote(t)
	clone, state := shortCloneParent(t, remote)
	e := newAttachEnvIn(t, state, remote, "claude", "sonnet")
	t.Chdir(clone)
	cfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfg, []byte("state_dir = "+filepath.Base(state)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeConfigStandIn(t)
	_, errOut, done := e.runAttachCmdOn(t, "", "--config", cfg)
	waitAttachEnd(t, errOut, done)
	checkClaudeConfigAbsolute(t, e, strings.Split(e.scratchFile(t, "argv.txt"), "\x00"))
}

// TestAttachRelativeStateDirOpencodeV1InstructionsAbsolute: a resumed
// chat on opencode 1.x with a relative --state-dir names its instructions
// file — the opening prompt the TUI reads no other way — by an absolute
// path under the caller's state directory.
func TestAttachRelativeStateDirOpencodeV1InstructionsAbsolute(t *testing.T) {
	remote := testsupport.NewGitRemote(t)
	clone, state := shortCloneParent(t, remote)
	e := newAttachEnvIn(t, state, remote, "opencode", "p/m")
	const stored = "5f0c2a4e-9d3b-4c61-8a57-2b1e6f7d9c10"
	key := fmt.Sprintf("foreman:%d", e.project)
	if err := e.st.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, ?, 'active', '2026-01-01T00:00:00Z')`, key, stored)
		return err
	}); err != nil {
		t.Fatalf("seed the session: %v", err)
	}
	t.Chdir(clone)
	opencodeChatStandIn(t, "1.19.6", "ses_unused")
	_, errOut, done := e.runAttachCmdOn(t, filepath.Base(state))
	waitAttachEnd(t, errOut, done)
	content := recordedEnv(t, e.scratchFile(t, "env.txt"), "OPENCODE_CONFIG_CONTENT")
	var doc struct {
		Instructions []string `json:"instructions"`
	}
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("decode the config content: %v", err)
	}
	promptFile := ""
	for _, f := range doc.Instructions {
		if strings.HasSuffix(f, "opencode-prompt") {
			promptFile = f
		}
	}
	if promptFile == "" {
		t.Fatalf("the config content names no instructions file: %s", content)
	}
	if !filepath.IsAbs(promptFile) || !strings.HasPrefix(promptFile, e.stateDir+string(filepath.Separator)) {
		t.Errorf("the instructions file = %q, want it absolute under the caller's state directory %s", promptFile, e.stateDir)
	}
	if written := e.queryRow1(t, "SELECT harness_session_id FROM sessions WHERE key = ?", key); written != stored {
		t.Errorf("the key's session id = %q, want the resumed %s written back", written, stored)
	}
}
