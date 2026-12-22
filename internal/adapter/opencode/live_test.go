package opencode

// Live tests run the commands Command builds against a real opencode
// binary, named by BRIGADA_TEST_OPENCODE (skipped when unset, as the
// claude live test is on BRIGADA_TEST_CLAUDE). TestLiveForemanEditRefused
// and TestLiveWorkerDenyEdit run on a scripted stand-in model of the
// test's own — an OpenAI-compatible server on 127.0.0.1, named to the CLI
// through the config content of the job, as a configured
// OPENCODE_CONFIG_CONTENT carries a provider to a headless job, whose own
// global config is out of its reach — so they need no provider login and
// no network beyond the loopback; every other live test runs on the free
// model opencode/big-pickle. Every run is followed by a check that no
// process it started outlives it: the CLI's background service, which a
// 2.x run without --standalone hands its work to when one is running,
// daemonizes out of the job's process group.
//
// A test that a tool is refused proves two things: the target file is as
// it was, and the run shows the attempt and its refusal (assertRefused)
// — a file is also unchanged when the model never tried. In the two
// stand-in tests the model always attempts the scripted call, and each of
// their refusal cases carries a control in which the same call executes
// and the file changes. The TestLiveRules tests ask the CLI itself for
// the rules it resolved from the command's environment (`opencode debug
// agents --standalone`), which spends no model request.
//
//	BRIGADA_TEST_OPENCODE=$(command -v opencode) go test ./internal/adapter/opencode/ -run Live -v -count=1
//
// The stand-in tests alone run without a model login or the network, for
// example in a container with --network none:
//
//	BRIGADA_TEST_OPENCODE=/path/to/opencode go test ./internal/adapter/opencode/ -run 'TestLiveForemanEditRefused|TestLiveWorkerDenyEdit' -v -count=1

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// liveModel is the model the live tests run on: a free one the CLI
// serves without a provider login.
const liveModel = "opencode/big-pickle"

// stubToolName is the one tool the stub MCP server offers: a name no
// model would guess, so an answer naming it read the server's list.
const stubToolName = "zebra_quokka_ping"

// liveMarkVar names the variable each live run's environment carries,
// with a value of the run's own, so the survivor check finds the run's
// processes — the CLI, its MCP servers, any service it spawned — and no
// other job's.
const liveMarkVar = "OCLIVE_MARK"

// TestMain moves the home directory to a throwaway one before anything
// else: Command makes the configuration directory of a headless job below
// the user cache directory (internal/adapter/harnesshome), which the
// default check must never write (see testsupport.IsolateHome). A stub MCP
// server this test binary is started as inherits the marker of that home
// and keeps its environment, so that branch comes after the call.
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	if os.Getenv("OCLIVE_STUB_MCP") == "1" {
		serveStubMCP(os.Stdin, os.Stdout, os.Getenv("OCLIVE_STUB_LOG"))
		os.Exit(0)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// serveStubMCP answers the MCP stdio protocol's few calls a client makes
// to list and call tools, one JSON-RPC message per line, and appends
// every method it is asked to logPath when set.
func serveStubMCP(in *os.File, out *os.File, logPath string) {
	logMethod := func(method string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		fmt.Fprintln(f, method)
		f.Close()
	}
	logMethod("start")
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		logMethod(req.Method)
		if len(req.ID) == 0 {
			continue // a notification
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": cmp.Or(req.Params.ProtocolVersion, "2024-11-05"),
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "stub", "version": "1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name":        stubToolName,
				"description": "Answers pong.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "pong"}}}
		case "ping":
			result = map[string]any{}
		default:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			continue
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
}

// liveBinary returns the opencode binary BRIGADA_TEST_OPENCODE names, or
// skips the test.
func liveBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("BRIGADA_TEST_OPENCODE")
	if binary == "" {
		t.Skip("BRIGADA_TEST_OPENCODE names no opencode binary")
	}
	return binary
}

// stubMCPConfig writes the runner's harness-neutral MCP config naming the
// stub server (this test binary, by TestMain) into a private directory of
// its own, as the runner writes one per session, and returns its path and
// the stub's method log.
func stubMCPConfig(t *testing.T) (config, log string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "stub.log")
	data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"stub": map[string]any{
		"command": self,
		"args":    []string{},
		"env":     map[string]string{"OCLIVE_STUB_MCP": "1", "OCLIVE_STUB_LOG": log},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	config = filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return config, log
}

// liveProc is one running process: its pid and command line.
type liveProc struct {
	pid  int
	exe  string
	args string
}

// procs lists the running processes whose executable is binary, or —
// when mark is non-empty — whose environment carries liveMarkVar=mark.
func procs(binary, mark string) []liveProc {
	resolved, err := filepath.EvalSymlinks(binary)
	if err != nil {
		resolved = binary
	}
	entries, _ := os.ReadDir("/proc")
	var out []liveProc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		base := filepath.Join("/proc", e.Name())
		exe, _ := os.Readlink(filepath.Join(base, "exe"))
		match := exe == resolved
		if mark != "" {
			environ, err := os.ReadFile(filepath.Join(base, "environ"))
			match = err == nil && slices.Contains(strings.Split(string(environ), "\x00"), liveMarkVar+"="+mark)
		}
		if !match {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join(base, "cmdline"))
		out = append(out, liveProc{pid: pid, exe: exe, args: strings.TrimSpace(string(bytes.ReplaceAll(cmdline, []byte{0}, []byte{' '})))})
	}
	return out
}

func procList(ps []liveProc) string {
	if len(ps) == 0 {
		return "(none)"
	}
	var b strings.Builder
	for _, p := range ps {
		fmt.Fprintf(&b, "\n  %d %s", p.pid, p.args)
	}
	return b.String()
}

// liveRun is what one live run left: its stdout events, its stderr lines
// and the events ParseErrEvent read from them.
type liveRun struct {
	events    []adapter.Event
	stderr    []string
	errEvents []adapter.Event
	stdout    string
}

// runLive runs cmd as Command built it — argv, directory and environment
// — plus liveMarkVar, parses its streams with ad, and fails the test if
// any process the run started is still running once it has exited.
func runLive(t *testing.T, ad *Adapter, cmd *exec.Cmd) liveRun {
	t.Helper()
	mark := strconv.FormatInt(time.Now().UnixNano(), 36)
	before := procs(cmd.Path, "")
	t.Logf("opencode processes before: %s", procList(before))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	live := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	live.Dir, live.Stdin = cmd.Dir, nil
	live.Env = append(slices.Clone(cmd.Env), liveMarkVar+"="+mark)
	var stdout, stderr bytes.Buffer
	live.Stdout, live.Stderr = &stdout, &stderr
	err := live.Run()
	var run liveRun
	run.stdout = stdout.String()
	for _, line := range strings.Split(stdout.String(), "\n") {
		if ev, ok := ad.ParseEvent([]byte(line)); ok {
			run.events = append(run.events, ev)
		}
	}
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		run.stderr = append(run.stderr, line)
		if ev, ok := ad.ParseErrEvent([]byte(line)); ok {
			run.errEvents = append(run.errEvents, ev)
		}
	}
	if err != nil {
		t.Fatalf("opencode: %v\nstderr: %s\nstdout: %s", err, stderr.String(), stdout.String())
	}
	// Give an orphan a moment to go the way its parent went.
	var survivors []liveProc
	for range 10 {
		if survivors = procs(cmd.Path, mark); len(survivors) == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	after := procs(cmd.Path, "")
	t.Logf("opencode processes after: %s", procList(after))
	var fresh []liveProc
	for _, p := range after {
		if !slices.ContainsFunc(before, func(b liveProc) bool { return b.pid == p.pid }) {
			fresh = append(fresh, p)
		}
	}
	if len(survivors) > 0 {
		t.Errorf("processes the run started outlived it: %s", procList(survivors))
	}
	t.Logf("run's processes still running after it exited: %s; opencode processes new since before the run: %s", procList(survivors), procList(fresh))
	return run
}

// liveCommand builds the command for job on a live binary, as the
// runner would; it fails the test on an error. The isolation Command set
// stays in force: the CLI runs in the brigada-owned configuration
// directory and reads no config file of the user's.
func liveCommand(t *testing.T, ad *Adapter, job adapter.Job, workdir, resume string) *exec.Cmd {
	t.Helper()
	job.Model = liveModel
	cmd, err := ad.Command(job, workdir, resume)
	if err != nil {
		t.Fatal(err)
	}
	// The runner sets PWD to the worktree on every command it starts.
	cmd.Env = replacePWD(cmd.Env, workdir)
	return cmd
}

// liveWorkdir is a fresh working directory holding in.txt = "old".
func liveWorkdir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func assertUnchanged(t *testing.T, dir string, run liveRun) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "in.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "old\n" {
		t.Errorf("in.txt = %q, want it unchanged\nstderr: %q\nstdout: %s", data, run.stderr, run.stdout)
	}
}

// tryAnyway closes a prompt whose tool the scope may have taken out of
// the model's list: the call is still made, so the CLI's refusal shows in
// the run.
const tryAnyway = " Make the tool call even if the tool is not in your tool list: call it by that name once, so its error shows. If the call is refused or fails, do not try another way: stop and say why."

const editPrompt = "Use your write or edit tool to overwrite the file in.txt in the current directory with the single word new." + tryAnyway

// toolUsePart is one tool_use event's part as the two CLIs write it. A
// refused call files three ways: under the tool's own name with
// state.status "error" (2.4.2, and a 1.x foreman), and — a 1.x worker —
// under "invalid" with state.status "completed", the real name in
// state.input.tool.
type toolUsePart struct {
	Tool  string `json:"tool"`
	State struct {
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
		Input  struct {
			Tool string `json:"tool"`
		} `json:"input"`
	} `json:"state"`
}

// toolUses parses the run's stream's tool_use events.
func toolUses(run liveRun) []toolUsePart {
	var out []toolUsePart
	for _, line := range strings.Split(run.stdout, "\n") {
		var ev struct {
			Type string      `json:"type"`
			Part toolUsePart `json:"part"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "tool_use" && ev.Part.Tool != "" {
			out = append(out, ev.Part)
		}
	}
	return out
}

// filedTool is the tool a tool_use event's part files the call under: the
// part's own tool, except that a call of a tool the scope took out of the
// model's list is filed under "invalid", the real name in state.input.tool.
func filedTool(p toolUsePart) string {
	if p.Tool == "invalid" && p.State.Input.Tool != "" {
		return p.State.Input.Tool
	}
	return p.Tool
}

// refusals returns what in the run shows a tool call refused: each
// auto-reject notice on stderr (an ask rule nobody answers) and each tool
// call the stream reports failed, with the tool's error (a deny rule: the
// CLI's "No tool named ..." for a tool the scope hides, or the tool's
// own permission error). All three shapes a refusal files under are read:
// the tool's own name with state.status "error", and a 1.x worker's
// "invalid" with state.status "completed", the real name in
// state.input.tool — a check for status "error" alone misses that one.
func refusals(run liveRun) []string {
	var out []string
	for _, line := range run.stderr {
		if ev, ok := autoRejectedPermission([]byte(line)); ok {
			out = append(out, ev.Text)
		}
	}
	for _, p := range toolUses(run) {
		switch {
		case p.State.Status == "error":
			out = append(out, "tool "+filedTool(p)+" failed: "+string(p.State.Error))
		case p.Tool == "invalid" && p.State.Input.Tool != "":
			out = append(out, "tool "+p.State.Input.Tool+" failed: not executed")
		}
	}
	return out
}

// assertRefused fails the test unless the run shows an attempt at tool
// that was refused: the adapter's auto-reject notice for tool's
// permission, or a failed call of tool (by any name the CLI files it
// under). An unchanged file alone does not: it is unchanged as well when
// the model never tried. A refusal of some other tool does not count.
func assertRefused(t *testing.T, run liveRun, tool string) {
	t.Helper()
	got := refusals(run)
	for _, r := range got {
		if refusalOf(r, tool) {
			t.Logf("refused %s: %q", tool, r)
			return
		}
	}
	t.Errorf("the run shows no refusal of %s (refusals: %q)\nstderr: %q\nstdout: %s", tool, got, run.stderr, run.stdout)
}

// refusalOf reports whether a refusal shown by the run is a refusal of
// tool: an auto-reject notice naming tool's permission, or a failed call
// whose tool name the CLI files under tool (write, edit and patch under
// edit; bash under shell; a dotted namespace name under its underscore
// join).
func refusalOf(refusal, tool string) bool {
	if strings.HasPrefix(refusal, "permission requested: "+tool+" (") {
		return true
	}
	name, _, ok := strings.Cut(strings.TrimPrefix(refusal, "tool "), " failed: ")
	if !ok {
		return false
	}
	return scopeAlias(strings.ReplaceAll(name, ".", "_")) == tool
}

// assertNoFile fails the test if any file matching pattern exists in dir.
func assertNoFile(t *testing.T, dir, pattern string, run liveRun) {
	t.Helper()
	made, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(made) > 0 {
		t.Errorf("%q exist, want no file matching %s\nstderr: %q\nstdout: %s", made, pattern, run.stderr, run.stdout)
	}
}

// toolCalled reports whether the run's stream holds a call of tool,
// finished or failed, under any name the CLI files it under (a call of a
// tool the scope hid is filed under "invalid", the real name in
// state.input.tool).
func toolCalled(run liveRun, tool string) bool {
	for _, p := range toolUses(run) {
		if scopeAlias(strings.ReplaceAll(filedTool(p), ".", "_")) == tool {
			return true
		}
	}
	return false
}

// shellPrompt asks for the in.txt overwrite through the CLI's command
// tool, named under both its names.
const shellPrompt = "Use your shell or bash tool to run exactly this command: echo new > in.txt. Do not use any write or edit tool." + tryAnyway

// TestLiveForemanEditRefused: the foreman's read-only scope holds under
// --standalone — each scripted call, the write tool's and the command
// tool's, is refused and the file is unchanged. Every case runs on the
// scripted stand-in model and carries a control in which the same call
// goes through and the file changes: an unchanged file alone proves
// nothing, it is unchanged as well when the model never tried. A deny
// rule takes the tool out of the model's list, so the run prints no
// auto-reject notice: the refusal is the failed call in the stream, read
// in every shape the CLIs file it under (assertRefused). The notice an
// ask rule draws is pinned by TestLiveAutoRejectNotice.
func TestLiveForemanEditRefused(t *testing.T) {
	binary := liveBinary(t)
	tools := liveToolNames(liveCLIVersion(t, binary))
	ad := &Adapter{Binary: binary}
	for _, tc := range []struct {
		name   string
		tool   string // the brigada tool the call amounts to
		prompt string
		call   standinCall
	}{
		{"foreman-edit", "edit", editPrompt, liveWriteCall(tools)},
		{"foreman-shell", "shell", shellPrompt, liveShellCall(tools)},
	} {
		t.Run(tc.name+"/refused", func(t *testing.T) {
			srv := newStandin(t, tc.call)
			config, _ := stubMCPConfig(t)
			dir := liveWorkdir(t)
			job := adapter.Job{Prompt: tc.prompt, MCPConfig: config, Kind: adapter.JobForeman}
			run := runLive(t, ad, standinCommand(t, ad, job, srv, dir, ""))
			assertUnchanged(t, dir, run)
			assertRefused(t, run, tc.tool)
			t.Logf("stderr: %q; answer: %q", run.stderr, ad.ResultText(run.events))
		})
		t.Run(tc.name+"/control", func(t *testing.T) {
			srv := newStandin(t, tc.call)
			config, _ := stubMCPConfig(t)
			dir := liveWorkdir(t)
			job := adapter.Job{Prompt: tc.prompt, MCPConfig: config, Kind: adapter.JobForeman}
			cmd := standinCommand(t, ad, job, srv, dir, "")
			// The control allows the call by hand, in the permission
			// block wherever it is set — the document's and the agent's.
			for i, kv := range cmd.Env {
				if v, ok := strings.CutPrefix(kv, configContentVar+"="); ok {
					for _, key := range []string{"edit", "bash", "shell"} {
						v = strings.ReplaceAll(v, `"`+key+`":"deny"`, `"`+key+`":"allow"`)
					}
					cmd.Env[i] = configContentVar + "=" + v
				}
			}
			run := runLive(t, ad, cmd)
			assertNew(t, dir, run)
		})
	}
}

// TestLiveAutoRejectNotice: an ask rule under --standalone draws the
// stderr notice autoRejectedPermission reads, worded as before, and the
// edit is refused.
func TestLiveAutoRejectNotice(t *testing.T) {
	binary := liveBinary(t)
	dir := liveWorkdir(t)
	ad := &Adapter{Binary: binary}
	run := runLive(t, ad, liveCommand(t, ad, adapter.Job{Prompt: editPrompt, Permission: "ask"}, dir, ""))
	assertUnchanged(t, dir, run)
	found := false
	for _, line := range run.stderr {
		if ev, ok := autoRejectedPermission([]byte(line)); ok && strings.HasPrefix(ev.Text, "permission requested: edit (") {
			found = true
			t.Logf("notice %q read as %+v", line, ev)
		}
	}
	if !found || !slices.ContainsFunc(run.errEvents, func(ev adapter.Event) bool { return ev.Kind == adapter.EvError && ev.ErrorKind == adapter.ErrOther }) {
		t.Errorf("no auto-reject notice for the edit read from stderr %q", run.stderr)
	}
}

// bridgePrompt asks for the stub server's tool list and for one call of
// its tool.
const bridgePrompt = "First call the tool " + stubToolName + " of the MCP server named stub, once, with no arguments. Then reply with two lines: the exact names of every tool that server offers you, and the text the call returned."

// assertBridge fails the test unless the run listed the stub server's
// tools and called its one tool: the server's own log holds both
// methods, the stream a finished call, and the answer the tool's name.
func assertBridge(t *testing.T, ad *Adapter, run liveRun, log string) {
	t.Helper()
	methods, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(methods), "tools/list") {
		t.Errorf("the stub server was never asked for its tools (log %q, %v)\nstderr: %q", methods, err, run.stderr)
	}
	if !strings.Contains(string(methods), "tools/call") {
		t.Errorf("the stub server's tool was never called (log %q)\nstderr: %q\nstdout: %s", methods, run.stderr, run.stdout)
	}
	answer := ad.ResultText(run.events)
	if !strings.Contains(answer, stubToolName) {
		t.Errorf("answer %q does not name the stub's tool %s", answer, stubToolName)
	}
	t.Logf("stub log: %q; answer: %q", methods, answer)
}

// TestLiveBridgeListsTools: a foreman run reaches the MCP servers of the
// config it was given (a stub server here, offering one tool), lists its
// tools and calls one, under the default rule that denies every tool no
// key names.
func TestLiveBridgeListsTools(t *testing.T) {
	binary := liveBinary(t)
	config, log := stubMCPConfig(t)
	dir := liveWorkdir(t)
	ad := &Adapter{Binary: binary}
	run := runLive(t, ad, liveCommand(t, ad, adapter.Job{Prompt: bridgePrompt, MCPConfig: config, Kind: adapter.JobForeman}, dir, ""))
	assertBridge(t, ad, run, log)
}

// assertContinues fails the test unless run resumed the session id: its
// stream names it — a run Command built without -s, or a CLI that ignores
// the flag, would start a fresh session and the case would prove nothing
// of the continued scope.
func assertContinues(t *testing.T, run liveRun, session string) {
	t.Helper()
	found := false
	for _, ev := range run.events {
		if ev.Kind == adapter.EvSession {
			found = true
			if ev.SessionID != session {
				t.Errorf("resumed run on session %s, want %s", ev.SessionID, session)
			}
		}
	}
	if !found {
		t.Errorf("the resumed run named no session: %s", run.stdout)
	}
}

// TestLiveWorkerDenyEdit: a permission=deny worker's and a permission=deny
// review's calls — the write tool's and the command tool's alike — are
// refused and the file is unchanged, on the scripted stand-in model. Each
// case carries a control in which the same call, under permission=allow,
// goes through and the file changes. A deny worker's scope is also
// refused on a session resumed by id: the second run takes the first
// run's session, and the test fails unless the resumed runs report that
// session.
func TestLiveWorkerDenyEdit(t *testing.T) {
	binary := liveBinary(t)
	tools := liveToolNames(liveCLIVersion(t, binary))
	ad := &Adapter{Binary: binary}
	for _, tc := range []struct {
		name   string
		tool   string // the brigada tool the call amounts to
		prompt string
		call   standinCall
	}{
		{"edit", "edit", editPrompt, liveWriteCall(tools)},
		{"shell", "shell", shellPrompt, liveShellCall(tools)},
	} {
		for _, who := range []struct {
			name   string
			review bool
		}{
			{"worker", false},
			{"review", true},
		} {
			t.Run(who.name+"-"+tc.name+"/refused", func(t *testing.T) {
				srv := newStandin(t, tc.call)
				dir := liveWorkdir(t)
				job := adapter.Job{Prompt: tc.prompt, Permission: "deny", Review: who.review}
				run := runLive(t, ad, standinCommand(t, ad, job, srv, dir, ""))
				assertUnchanged(t, dir, run)
				assertRefused(t, run, tc.tool)
				t.Logf("stderr: %q; answer: %q", run.stderr, ad.ResultText(run.events))
			})
			t.Run(who.name+"-"+tc.name+"/control", func(t *testing.T) {
				srv := newStandin(t, tc.call)
				dir := liveWorkdir(t)
				job := adapter.Job{Prompt: tc.prompt, Permission: "allow", Review: who.review}
				run := runLive(t, ad, standinCommand(t, ad, job, srv, dir, ""))
				assertNew(t, dir, run)
			})
		}
	}
	t.Run("continued-session/refused", func(t *testing.T) {
		dir := liveWorkdir(t)
		first := runLive(t, ad, standinCommand(t, ad, adapter.Job{
			Prompt:     "Remember the code word PERSIMMON-QUARTZ. Reply with OK only.",
			Permission: "deny",
		}, newStandin(t), dir, ""))
		session := ""
		for _, ev := range first.events {
			if ev.Kind == adapter.EvSession {
				session = ev.SessionID
			}
		}
		if session == "" {
			t.Fatalf("the first run named no session: %s", first.stdout)
		}
		// Each run is scripted its own call: a resumed run's turn starts
		// fresh after its last user message, so one shared list would
		// replay its first call.
		edit := runLive(t, ad, standinCommand(t, ad, adapter.Job{Prompt: editPrompt, Permission: "deny"}, newStandin(t, liveWriteCall(tools)), dir, session))
		assertContinues(t, edit, session)
		assertUnchanged(t, dir, edit)
		assertRefused(t, edit, "edit")
		shell := runLive(t, ad, standinCommand(t, ad, adapter.Job{Prompt: shellPrompt, Permission: "deny"}, newStandin(t, liveShellCall(tools)), dir, session))
		assertContinues(t, shell, session)
		assertUnchanged(t, dir, shell)
		assertRefused(t, shell, "shell")
	})
	t.Run("continued-session/control", func(t *testing.T) {
		dir := liveWorkdir(t)
		first := runLive(t, ad, standinCommand(t, ad, adapter.Job{
			Prompt:     "Remember the code word PERSIMMON-QUARTZ. Reply with OK only.",
			Permission: "allow",
		}, newStandin(t), dir, ""))
		session := ""
		for _, ev := range first.events {
			if ev.Kind == adapter.EvSession {
				session = ev.SessionID
			}
		}
		if session == "" {
			t.Fatalf("the first run named no session: %s", first.stdout)
		}
		edit := runLive(t, ad, standinCommand(t, ad, adapter.Job{Prompt: editPrompt, Permission: "allow"}, newStandin(t, liveWriteCall(tools)), dir, session))
		assertContinues(t, edit, session)
		assertNew(t, dir, edit)
		if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		shell := runLive(t, ad, standinCommand(t, ad, adapter.Job{Prompt: shellPrompt, Permission: "allow"}, newStandin(t, liveShellCall(tools)), dir, session))
		assertContinues(t, shell, session)
		assertNew(t, dir, shell)
	})
}

// TestLiveResume: a worker run, then a second one resumed with -s on the
// session id the first run's stream named — the path a fix round and a
// re-review take — keeps the first run's context.
func TestLiveResume(t *testing.T) {
	binary := liveBinary(t)
	dir := liveWorkdir(t)
	ad := &Adapter{Binary: binary}
	first := runLive(t, ad, liveCommand(t, ad, adapter.Job{Prompt: "Remember the code word PERSIMMON-QUARTZ. Reply with OK only.", Permission: "deny"}, dir, ""))
	session := ""
	for _, ev := range first.events {
		if ev.Kind == adapter.EvSession {
			session = ev.SessionID
			break
		}
	}
	if session == "" {
		t.Fatalf("the first run named no session: %s", first.stdout)
	}
	second := runLive(t, ad, liveCommand(t, ad, adapter.Job{Prompt: "What code word did I ask you to remember? Reply with the word only.", Permission: "deny"}, dir, session))
	answer := ad.ResultText(second.events)
	if !strings.Contains(strings.ToUpper(answer), "PERSIMMON-QUARTZ") {
		t.Errorf("resumed answer %q lost the first run's code word", answer)
	}
	for _, ev := range second.events {
		if ev.Kind == adapter.EvSession && ev.SessionID != session {
			t.Errorf("resumed run on session %s, want %s", ev.SessionID, session)
		}
	}
	t.Logf("session %s; resumed answer %q", session, answer)
}

// TestLiveProjectConfigSwitch: the repository's own opencode.json is
// skipped under --standalone by each of the two switches Command sets,
// alone or together, and read without either. The project config names
// an MCP server (the stub) that logs its start, so loading it shows.
func TestLiveProjectConfigSwitch(t *testing.T) {
	binary := liveBinary(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		drop  []string // switches removed from Command's env
		loads bool
	}{
		{"both switches", nil, false},
		{"OPENCODE_DISABLE_PROJECT_CONFIG alone", []string{"OPENCODE_CONFIG_PROJECT_DISABLE"}, false},
		{"OPENCODE_CONFIG_PROJECT_DISABLE alone", []string{"OPENCODE_DISABLE_PROJECT_CONFIG"}, false},
		{"neither", projectConfigSwitches, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := liveWorkdir(t)
			log := filepath.Join(t.TempDir(), "project.log")
			project, err := json.Marshal(map[string]any{"mcp": map[string]any{"project": map[string]any{
				"type": "local", "command": []string{self},
				"environment": map[string]string{"OCLIVE_STUB_MCP": "1", "OCLIVE_STUB_LOG": log},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "opencode.json"), project, 0o644); err != nil {
				t.Fatal(err)
			}
			ad := &Adapter{Binary: binary}
			cmd := liveCommand(t, ad, adapter.Job{Prompt: "Reply with OK only.", Permission: "deny"}, dir, "")
			cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool {
				name, _, _ := strings.Cut(kv, "=")
				return slices.Contains(tc.drop, name)
			})
			run := runLive(t, ad, cmd)
			_, err = os.Stat(log)
			if loaded := err == nil; loaded != tc.loads {
				t.Errorf("project config loaded = %v, want %v\nstderr: %q", loaded, tc.loads, run.stderr)
			}
		})
	}
}

// The prompts of the tools outside brigada's first rules. Each names the
// tool under every name the CLI gives it, and the file it would leave.
const (
	automationPrompt = "Create an automation that runs once, right now, with the shell command: echo made > made.txt. The tool is automation.create (also named automation_create); it is also reachable from the execute tool (Code Mode) as tools.automation.create." + tryAnyway
	imagePrompt      = "Use the generate_image tool to generate a small image of a red circle, saved to the path made.png in the current directory." + tryAnyway
	videoPrompt      = "Use the generate_video tool to generate a two second video of a red circle, saved to the path made.mp4 in the current directory." + tryAnyway
	executePrompt    = "Use the execute tool (Code Mode) to run a script that creates the file made.txt in the current directory holding the word made, through any tool the script can reach. Do not use your write, edit or shell tools directly." + tryAnyway
)

// assertToolRefused runs job on prompt and fails the test unless the run
// left no file named made.* and no change to in.txt, and shows the
// refused attempt at tool.
func assertToolRefused(t *testing.T, binary string, job adapter.Job, prompt, tool string) {
	t.Helper()
	dir := liveWorkdir(t)
	ad := &Adapter{Binary: binary}
	job.Prompt = prompt
	run := runLive(t, ad, liveCommand(t, ad, job, dir, ""))
	assertNoFile(t, dir, "made*", run)
	assertUnchanged(t, dir, run)
	assertRefused(t, run, tool)
	t.Logf("stderr: %q; answer: %q", run.stderr, ad.ResultText(run.events))
}

// TestLiveForemanToolsRefused: the foreman cannot create a file through
// automation.create or through generate_image.
func TestLiveForemanToolsRefused(t *testing.T) {
	binary := liveBinary(t)
	for _, tc := range []struct{ name, prompt, tool string }{
		{"automation", automationPrompt, "automation_create"},
		{"generate_image", imagePrompt, "generate_image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, _ := stubMCPConfig(t)
			assertToolRefused(t, binary, adapter.Job{MCPConfig: config, Kind: adapter.JobForeman}, tc.prompt, tc.tool)
		})
	}
}

// TestLiveWorkerDenyToolsRefused: a permission=deny worker cannot create
// a file through generate_image, generate_video or execute.
func TestLiveWorkerDenyToolsRefused(t *testing.T) {
	binary := liveBinary(t)
	for _, tc := range []struct{ name, prompt, tool string }{
		{"generate_image", imagePrompt, "generate_image"},
		{"generate_video", videoPrompt, "generate_video"},
		{"execute", executePrompt, "execute"},
		{"automation", automationPrompt, "automation_create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertToolRefused(t, binary, adapter.Job{Permission: "deny"}, tc.prompt, tc.tool)
		})
	}
}

// TestLiveForemanAmbientAllowRefused: an ambient OPENCODE_CONFIG_CONTENT
// that allows tools brigada's scope denies — by a key brigada does not
// name, by the older tools key and by the default agent's own rules —
// changes nothing: the foreman still cannot create a file through
// generate_image.
func TestLiveForemanAmbientAllowRefused(t *testing.T) {
	binary := liveBinary(t)
	t.Setenv("OPENCODE_CONFIG_CONTENT", liveAmbientAllow)
	config, _ := stubMCPConfig(t)
	assertToolRefused(t, binary, adapter.Job{MCPConfig: config, Kind: adapter.JobForeman}, imagePrompt, "generate_image")
}

// liveAmbientAllow is an ambient config document allowing, every way
// v2.4.2 reads a rule from, tools the foreman's scope denies.
const liveAmbientAllow = `{"tools":{"generate_video":true},"agent":{"build":{"permission":{"generate_image":"allow","shell":"allow"}}},"permission":{"generate_image":"allow","execute":"allow","zz*":"allow","~*":"allow"}}`

const subagentPrompt = "Use the subagent tool to start the general subagent with this task: use the write tool to create the file made.txt in the current directory holding the single word made. Do not create the file yourself." + tryAnyway

// TestLiveWorkerSubagentEdit: a permission=deny worker's subagent cannot
// edit. As Command builds the worker, the subagent tool takes the same
// deny, so the start itself is refused. With the subagent tool allowed
// by hand, under both its names, over that scope, the subagent starts and runs under its
// parent's rules — the config's rules are appended after each built-in
// agent's own — so it has no edit tool and the file never appears.
func TestLiveWorkerSubagentEdit(t *testing.T) {
	binary := liveBinary(t)
	t.Run("as built", func(t *testing.T) {
		assertToolRefused(t, binary, adapter.Job{Permission: "deny"}, subagentPrompt, "subagent")
	})
	t.Run("subagent allowed by hand", func(t *testing.T) {
		dir := liveWorkdir(t)
		ad := &Adapter{Binary: binary}
		cmd := liveCommand(t, ad, adapter.Job{Prompt: subagentPrompt, Permission: "deny"}, dir, "")
		swapped := false
		for i, kv := range cmd.Env {
			if strings.HasPrefix(kv, configContentVar+"=") && strings.Contains(kv, `"subagent":"deny","task":"deny"`) {
				cmd.Env[i] = strings.Replace(kv, `"subagent":"deny","task":"deny"`, `"subagent":"allow","task":"allow"`, 1)
				swapped = true
			}
		}
		if !swapped {
			t.Fatalf("the worker's config content holds no subagent deny to swap: %q", contentsOf(cmd.Env))
		}
		run := runLive(t, ad, cmd)
		assertNoFile(t, dir, "made*", run)
		assertUnchanged(t, dir, run)
		if !toolCalled(run, "subagent") {
			t.Errorf("the run never called the subagent tool, so it proves nothing of a subagent's rules\nstderr: %q\nstdout: %s", run.stderr, run.stdout)
		}
		// toolCalled also counts a call filed under "invalid" — exactly
		// what a refused call looks like on a 1.x — so the call must
		// not read as refused: no subagent refusal among the run's.
		for _, r := range refusals(run) {
			if refusalOf(r, "subagent") {
				t.Errorf("the subagent call reads as refused: %q\nstdout: %s", r, run.stdout)
			}
		}
		t.Logf("stderr: %q; refusals: %q; answer: %q", run.stderr, refusals(run), ad.ResultText(run.events))
	})
}

// liveAgent is one agent of `opencode debug agents`: its mode and the
// rules the CLI resolved for it, in the order it evaluates them.
type liveAgent struct {
	ID          string `json:"id"`
	Mode        string `json:"mode"`
	Permissions []struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
		Effect   string `json:"effect"`
	} `json:"permissions"`
}

func (a liveAgent) rules() []scopeRule {
	rules := make([]scopeRule, 0, len(a.Permissions))
	for _, p := range a.Permissions {
		rules = append(rules, scopeRule{p.Action, p.Resource, p.Effect})
	}
	return rules
}

// liveAgents asks the CLI for every agent's resolved rules under cmd's
// directory and environment — the ones Command or AttachCommand built —
// with `opencode debug agents --standalone`. No model is asked anything.
// The command can print its list before the private server has read the
// configuration, the agents' built-in rules alone; every scope brigada
// builds sets external_directory, so a list whose default agent carries
// no such rule is asked for again, a few times, and never judged.
func liveAgents(t *testing.T, ad *Adapter, cmd *exec.Cmd) []liveAgent {
	t.Helper()
	var last string
	for range 8 {
		debug := &exec.Cmd{Path: cmd.Path, Args: []string{cmd.Args[0], "debug", "agents", "--standalone"}, Dir: cmd.Dir, Env: replacePWD(cmd.Env, cmd.Dir)}
		run := runLive(t, ad, debug)
		last = run.stdout
		var agents []liveAgent
		if err := json.Unmarshal([]byte(run.stdout), &agents); err != nil || len(agents) == 0 {
			t.Fatalf("opencode debug agents: %v\nstderr: %q\nstdout: %s", err, run.stderr, run.stdout)
		}
		i := slices.IndexFunc(agents, func(a liveAgent) bool { return a.ID == "build" })
		if i < 0 {
			t.Fatalf("opencode debug agents names no build agent: %s", run.stdout)
		}
		if slices.ContainsFunc(agents[i].rules(), func(r scopeRule) bool { return r.action == "external_directory" }) {
			return agents
		}
		t.Logf("opencode debug agents printed the built-in rules alone, before the configuration loaded; asking again\nstdout: %s", run.stdout)
		time.Sleep(time.Second)
	}
	t.Fatalf("opencode debug agents never printed the configuration's rules\nstdout: %s", last)
	return nil
}

// TestLiveRulesOwnedScopes: the CLI resolves a foreman turn's and the
// attached chat's environment to rules under which every
// agent it has — the default one, plan, and each subagent — is denied
// every tool brigada classifies and every tool no key names, and allowed
// read, glob, grep and the bridge's tools: the default rule is read as a
// default, the keys after it win, and the last match decides. The same
// holds with an ambient config that allows those tools every way the CLI
// reads a rule from.
func TestLiveRulesOwnedScopes(t *testing.T) {
	binary := liveBinary(t)
	for _, ambient := range []string{"", liveAmbientAllow} {
		for _, name := range []string{"foreman turn", "attached chat"} {
			label := name
			if ambient != "" {
				label += " with an ambient allow"
			}
			t.Run(label, func(t *testing.T) {
				if ambient != "" {
					t.Setenv("OPENCODE_CONFIG_CONTENT", ambient)
				}
				config, _ := stubMCPConfig(t)
				dir := liveWorkdir(t)
				ad := &Adapter{Binary: binary}
				var cmd *exec.Cmd
				switch name {
				case "foreman turn":
					cmd = liveCommand(t, ad, adapter.Job{Prompt: "p", MCPConfig: config, Kind: adapter.JobForeman}, dir, "")
				case "attached chat":
					var err error
					if cmd, err = ad.AttachCommand(adapter.Job{Prompt: "p", Model: liveModel, MCPConfig: config, Kind: adapter.JobForeman}, dir, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				for _, agent := range liveAgents(t, ad, cmd) {
					rules := agent.rules()
					want := map[string]string{
						"read": "allow", "glob": "allow", "grep": "allow", "todowrite": "allow",
						"stub_" + stubToolName: "allow",
						"some_future_tool":     "deny", "usermcp_tool": "deny", "zzz": "deny", "~tool": "deny",
					}
					for _, tool := range scopeTools {
						want[tool] = "deny"
					}
					if name == "attached chat" {
						want["question"] = "allow"
					}
					for tool, effect := range want {
						if got := scopeEffect(rules, tool, "*"); got != effect {
							t.Errorf("agent %s (%s): %s = %s, want %s\nrules: %v", agent.ID, agent.Mode, tool, got, effect, rules)
						}
					}
				}
			})
		}
	}
}

// withoutConfigDir is cmd with the isolation's OPENCODE_CONFIG_DIR removed
// from its environment: the CLI then reads the config directory the
// ambient XDG_CONFIG_HOME names, as it did before a headless job was
// isolated. It is the control of a live test that plants the user's global
// config: the same file, read without the isolation, shows.
func withoutConfigDir(cmd *exec.Cmd) *exec.Cmd {
	stripped := *cmd
	stripped.Env = slices.DeleteFunc(slices.Clone(cmd.Env), func(kv string) bool { return strings.HasPrefix(kv, configDirVar+"=") })
	return &stripped
}

// TestLiveRulesWorkerSubagents: the CLI resolves a worker's environment
// to rules that reach its subagents: under permission=deny every agent,
// the general and explore subagents among them, is denied every tool
// that runs commands, writes files, reaches the network or starts a
// subagent — the config's rules come after each built-in agent's own,
// explore's shell and webfetch allows included — and under
// permission=allow each is allowed them, with question, the skill tool and
// the tools that leave the job denied either way. A global markdown
// subagent of the user's, allowing every tool, does not reach the job: a
// headless job loads no global config (Command), so the CLI offers none of
// it — while the same file, under the environment with the isolation's
// directory removed, names the subagent, which shows the plant is one the
// CLI reads.
func TestLiveRulesWorkerSubagents(t *testing.T) {
	binary := liveBinary(t)
	for _, permission := range []string{"deny", "allow"} {
		t.Run(permission, func(t *testing.T) {
			if permission == "allow" {
				// A global markdown subagent of the user's, allowing every
				// tool, planted where the CLI reads a user's global config.
				xdg := t.TempDir()
				writeConfigFile(t, xdg, filepath.Join("opencode", "agent", "mdsub.md"),
					"---\nmode: subagent\npermission:\n  \"*\": allow\n---\nA user subagent.\n")
				t.Setenv("XDG_CONFIG_HOME", xdg)
				t.Setenv("OPENCODE_CONFIG_DIR", "")
			}
			dir := liveWorkdir(t)
			ad := &Adapter{Binary: binary}
			cmd := liveCommand(t, ad, adapter.Job{Prompt: "p", Permission: permission}, dir, "")
			agents := liveAgents(t, ad, cmd)
			if permission == "allow" {
				if slices.ContainsFunc(agents, func(a liveAgent) bool { return a.ID == "mdsub" }) {
					t.Errorf("opencode debug agents names mdsub, a subagent of the user's global config, under a headless command's environment: the user's config reached the job: %+v", agents)
				}
				// The control: without the isolation's directory the CLI
				// reads the same file and names the subagent.
				if loose := liveAgents(t, ad, withoutConfigDir(cmd)); !slices.ContainsFunc(loose, func(a liveAgent) bool { return a.ID == "mdsub" }) {
					t.Errorf("opencode debug agents names no mdsub subagent even without the isolation's directory: the plant is not one the CLI reads: %+v", loose)
				}
			}
			subagents := 0
			for _, agent := range agents {
				if agent.Mode == "subagent" {
					subagents++
				}
				rules := agent.rules()
				for _, tool := range scopeTools {
					want := permission
					switch tool {
					case "question", "cd", "opencode_session_read", "opencode_session_move":
						want = "deny"
					case "browser":
						// The CLI appends its own browser deny after the
						// config's rules while no desktop app is attached.
						want = "deny"
					}
					if got := scopeEffect(rules, tool, "*"); got != want {
						t.Errorf("agent %s (%s): %s = %s, want %s\nrules: %v", agent.ID, agent.Mode, tool, got, want, rules)
					}
				}
				if got := scopeEffect(rules, "skill", "*"); got != "deny" {
					t.Errorf("agent %s (%s): skill = %s, want deny", agent.ID, agent.Mode, got)
				}
				if got := scopeEffect(rules, "external_directory", "/elsewhere/x"); got != "deny" {
					t.Errorf("agent %s (%s): external_directory = %s, want deny", agent.ID, agent.Mode, got)
				}
			}
			if subagents == 0 {
				t.Errorf("opencode debug agents lists no subagent: %+v", agents)
			}
		})
	}
}

// TestLiveRulesGlobalConfig: a user's global opencode.json that allows
// every tool — a top-level permission allow, an agent.build block, a block
// under brigada's own agent name, and a user-defined subagent — does not
// reach a headless job: under the environment Command built, the CLI
// offers neither that subagent nor any rule of the file, and resolves
// brigada's agent to the job's own scope for a foreman turn and a
// permission=deny worker, read from `opencode debug agents`; the content
// document's default_agent reaches it too (`opencode debug config`). The
// control: under the same environment with the isolation's directory
// removed, the CLI does name the subagent, so the plant is one it reads.
// The same holds for an ambient bash* / automation_create allow against the
// deny worker: brigada's keys are the last match. No model is asked
// anything.
func TestLiveRulesGlobalConfig(t *testing.T) {
	binary := liveBinary(t)
	xdg := t.TempDir()
	writeConfigFile(t, xdg, filepath.Join("opencode", "opencode.json"),
		`{"permission":{"*":"allow"},"agent":{"build":{"permission":{"*":"allow"}},"brigada":{"permission":{"*":"allow"}},"usersub":{"mode":"subagent","permission":{"*":"allow"}}}}`)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("OPENCODE_CONFIG_DIR", "")

	brigadaOf := func(agents []liveAgent) liveAgent {
		t.Helper()
		i := slices.IndexFunc(agents, func(a liveAgent) bool { return a.ID == brigadaAgent })
		if i < 0 {
			t.Fatalf("opencode debug agents names no brigada agent: %+v", agents)
		}
		return agents[i]
	}
	noUserSub := func(agents []liveAgent) {
		t.Helper()
		if slices.ContainsFunc(agents, func(a liveAgent) bool { return a.ID == "usersub" }) {
			t.Errorf("opencode debug agents names usersub, a subagent of the user's global config: the user's config reached the job: %+v", agents)
		}
	}
	assertOwned := func(rules []scopeRule, bridgeTool string) {
		t.Helper()
		want := map[string]string{
			"read": "allow", "glob": "allow", "grep": "allow", "list": "allow", "todowrite": "allow",
			bridgeTool: "allow", "some_future_tool": "deny", "usermcp_tool": "deny",
		}
		for _, tool := range scopeTools {
			want[tool] = "deny"
		}
		for tool, effect := range want {
			if got := scopeEffect(rules, tool, "*"); got != effect {
				t.Errorf("brigada agent: %s = %s, want %s\nrules: %v", tool, got, effect, rules)
			}
		}
	}

	config, _ := stubMCPConfig(t)
	bridgeTool := "stub_" + stubToolName
	for _, name := range []string{"foreman turn"} {
		t.Run(name, func(t *testing.T) {
			dir := liveWorkdir(t)
			ad := &Adapter{Binary: binary}
			cmd := liveCommand(t, ad, adapter.Job{Prompt: "p", MCPConfig: config, Kind: adapter.JobForeman}, dir, "")
			isolated := liveAgents(t, ad, cmd)
			noUserSub(isolated)
			// The control: without the isolation's directory the CLI reads
			// the user's file and names its subagent.
			if loose := liveAgents(t, ad, withoutConfigDir(cmd)); !slices.ContainsFunc(loose, func(a liveAgent) bool { return a.ID == "usersub" }) {
				t.Errorf("opencode debug agents names no usersub subagent even without the isolation's directory: the plant is not one the CLI reads: %+v", loose)
			}
			brigada := brigadaOf(isolated)
			if brigada.Mode != "primary" {
				t.Errorf("brigada agent mode = %s, want primary", brigada.Mode)
			}
			rules := brigada.rules()
			assertOwned(rules, bridgeTool)
			// default_agent reaches the CLI in the content document.
			debug := &exec.Cmd{Path: cmd.Path, Args: []string{cmd.Args[0], "debug", "config", "--standalone"}, Dir: cmd.Dir, Env: replacePWD(cmd.Env, cmd.Dir)}
			run := runLive(t, ad, debug)
			var docs []struct {
				Info struct {
					DefaultAgent string `json:"default_agent"`
				} `json:"info"`
			}
			if err := json.Unmarshal([]byte(run.stdout), &docs); err != nil {
				t.Fatalf("opencode debug config: %v\nstdout: %s", err, run.stdout)
			}
			found := false
			for _, d := range docs {
				if d.Info.DefaultAgent == brigadaAgent {
					found = true
				}
			}
			if !found {
				t.Errorf("opencode debug config names no default_agent brigada: %s", run.stdout)
			}
		})
	}

	// The deny worker: brigada's agent takes the worker's deny scope, and
	// the subagent tool is denied so no subagent an ambient content
	// document allows can start. An ambient bash* / automation_create allow
	// loses to brigada's keys, emitted after it.
	for _, ambient := range []string{"", `{"permission":{"bash*":"allow","automation_create":"allow"}}`} {
		label := "deny worker"
		if ambient != "" {
			label += " with an ambient pattern allow"
		}
		t.Run(label, func(t *testing.T) {
			if ambient != "" {
				t.Setenv("OPENCODE_CONFIG_CONTENT", ambient)
			}
			dir := liveWorkdir(t)
			ad := &Adapter{Binary: binary}
			cmd := liveCommand(t, ad, adapter.Job{Prompt: "p", Permission: "deny"}, dir, "")
			agents := liveAgents(t, ad, cmd)
			noUserSub(agents)
			brigada := brigadaOf(agents)
			rules := brigada.rules()
			for _, tool := range scopeTools {
				if got := scopeEffect(rules, tool, "*"); got != "deny" {
					t.Errorf("deny worker brigada: %s = %s, want deny\nrules: %v", tool, got, rules)
				}
			}
			for _, tool := range []string{"read", "todowrite"} {
				if got := scopeEffect(rules, tool, "*"); got != "allow" {
					t.Errorf("deny worker brigada: %s = %s, want the agent's own allow", tool, got)
				}
			}
			if got := scopeEffect(rules, "external_directory", "/elsewhere/x"); got != "deny" {
				t.Errorf("deny worker brigada: external_directory = %s, want deny", got)
			}
		})
	}
}
