package qwencode

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// No test here runs qwen: Command is only built and inspected, and the
// stream is the fixtures in testdata/.

func stubCLI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := testsupport.WriteExecutable(filepath.Join(dir, "qwen"), []byte("#!/bin/sh\nexit 111\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestNameAndForemanCapability(t *testing.T) {
	a := &Adapter{}
	if a.Name() != "qwen-code" {
		t.Errorf("Name() = %q", a.Name())
	}
	if !adapter.ResumeCapable(a.Name()) {
		t.Fatal("qwen-code must be a harness the foreman can run on: it resumes headless and carries the bridge")
	}
	var _ adapter.Interactive = a
	// The attach forks onto the client's minted id: no write-back.
	if _, ok := any(a).(adapter.SessionWriteback); ok {
		t.Error("qwen-code implements SessionWriteback; its attach names the minted id itself")
	}
}

func TestProbeCommand(t *testing.T) {
	stubCLI(t)
	cmd := (&Adapter{}).ProbeCommand(t.Context())
	if got := cmd.Args[1:]; !reflect.DeepEqual(got, []string{"--version"}) {
		t.Errorf("probe args = %v", got)
	}
}

func TestCommand(t *testing.T) {
	stubCLI(t)
	isolateQwenHome(t)
	const prompt = "the task spec\nverbatim"
	dir := t.TempDir()
	base := []string{"-p", "-o", "stream-json"}
	// The flags every run carries, as `qwen --help` (1.0.0-preview.2) names
	// them: the approval flag, then --setting-sources with the empty list,
	// so no settings file loads. The home holds no user's settings file
	// here, so no --settings follows (TestHeadlessCommandSettingsByJob);
	// the model a job names rides --settings beside its -m.
	skip := []string{"--dangerously-skip-permissions", "--setting-sources", ""}
	mode := func(name string) []string { return []string{"--permission-mode", name, "--setting-sources", ""} }
	const model = "qwen-subscription/qwen3.8-flash"
	modelArgs := []string{"-m", model}
	modelSettings := []string{"--settings", `{"model":{"name":"qwen-subscription/qwen3.8-flash"}}`}
	cases := []struct {
		name   string
		job    adapter.Job
		resume string
		want   []string
	}{
		{"fresh", adapter.Job{Prompt: prompt}, "", append(slicesClone(base), skip...)},
		{"default model omits -m", adapter.Job{Prompt: prompt, Model: DefaultModel}, "", append(slicesClone(base), skip...)},
		{"model", adapter.Job{Prompt: prompt, Model: model}, "", append(append(append(slicesClone(base), modelArgs...), skip...), modelSettings...)},
		{"resume", adapter.Job{Prompt: prompt}, "sess-1", append(append(slicesClone(base), skip...), "--resume", "sess-1")},
		{"read dirs ignored, no permission keeps the default flag", adapter.Job{Prompt: prompt, ReadDirs: []string{"/x"}}, "", append(slicesClone(base), skip...)},
		{"default reaches --permission-mode", adapter.Job{Prompt: prompt, Permission: "default"}, "", append(slicesClone(base), mode("default")...)},
		{"accept_edits replaces the skip flag", adapter.Job{Prompt: prompt, Permission: "accept_edits"}, "sess-1", append(append(slicesClone(base), mode("accept_edits")...), "--resume", "sess-1")},
		{"bypass_permissions", adapter.Job{Prompt: prompt, Permission: "bypass_permissions"}, "", append(slicesClone(base), mode("bypass_permissions")...)},
		{"dont_ask", adapter.Job{Prompt: prompt, Permission: "dont_ask"}, "", append(slicesClone(base), mode("dont_ask")...)},
		{"auto", adapter.Job{Prompt: prompt, Permission: "auto"}, "", append(slicesClone(base), mode("auto")...)},
		{"a review runs on the same path", adapter.Job{Prompt: prompt, Review: true, Permission: "accept_edits"}, "", append(slicesClone(base), mode("accept_edits")...)},
		{"a review with no permission keeps the default flag", adapter.Job{Prompt: prompt, Review: true}, "", append(slicesClone(base), skip...)},
		// A foreman turn never reads permission=.
		{"mcp ignores permission", adapter.Job{Prompt: prompt, MCPConfig: "/tmp/mcp.json", Permission: "plan"}, "", append(append(slicesClone(base), skip...), "--mcp-config", "/tmp/mcp.json", "--strict-mcp-config")},
		// A foreman turn: the bridge, strict, then the resume.
		{"mcp", adapter.Job{Prompt: prompt, MCPConfig: "/tmp/mcp.json"}, "sess-1", append(append(slicesClone(base), skip...), "--mcp-config", "/tmp/mcp.json", "--strict-mcp-config", "--resume", "sess-1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := (&Adapter{}).Command(tc.job, dir, tc.resume)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(cmd.Path) != "qwen" {
				t.Errorf("exe = %q", cmd.Path)
			}
			if !reflect.DeepEqual(cmd.Args[1:], tc.want) {
				t.Errorf("args = %q, want %q", cmd.Args[1:], tc.want)
			}
			if cmd.Dir != dir {
				t.Errorf("Dir = %q", cmd.Dir)
			}
			if cmd.Stdin == nil {
				t.Fatal("the headless prompt is not on stdin")
			}
			got, err := io.ReadAll(cmd.Stdin)
			if err != nil || string(got) != prompt {
				t.Errorf("stdin = %q, %v; want the prompt verbatim", got, err)
			}
		})
	}
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

func TestCommandEnvDropsBrigada(t *testing.T) {
	stubCLI(t)
	t.Setenv("BRIGADA_TOKEN", "secret")
	t.Setenv("QWEN_KEEP", "1")
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	var kept bool
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "BRIGADA_") {
			t.Errorf("env leaks %q", kv)
		}
		kept = kept || kv == "QWEN_KEEP=1"
	}
	if !kept {
		t.Error("ambient env dropped")
	}
}

func TestCommandRefusals(t *testing.T) {
	stubCLI(t)
	cases := []struct {
		name string
		job  adapter.Job
		want string
	}{
		{"plan is preview.1's name", adapter.Job{Prompt: "p", Permission: "plan"}, `permission "plan" is not one of qwen's permission modes (default, accept_edits, bypass_permissions, dont_ask, auto)`},
		{"auto-edit is preview.1's name", adapter.Job{Prompt: "p", Permission: "auto-edit"}, `permission "auto-edit" is not one of qwen's permission modes`},
		{"yolo is preview.1's name", adapter.Job{Prompt: "p", Permission: "yolo"}, `permission "yolo" is not one of qwen's permission modes`},
		{"a camelCase mode qwen has none for", adapter.Job{Prompt: "p", Permission: "bypassPermissions"}, `permission "bypassPermissions" is not one of qwen's permission modes`},
		{"the deprecated tools= alias", adapter.Job{Prompt: "p", Review: true, Permission: adapter.ToolsAliasPermission([]string{"Read", "Grep"})}, `permission "Read+Grep" is not one of qwen's permission modes`},
		{"the empty tools= alias", adapter.Job{Prompt: "p", Permission: adapter.ToolsAliasPermission(nil)}, `permission "none" is not one of qwen's permission modes`},
		{"effort", adapter.Job{Prompt: "p", Effort: "high"}, "effort"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := (&Adapter{}).Command(tc.job, t.TempDir(), "")
			if err == nil || cmd != nil {
				t.Fatalf("Command = %v, %v; want refusal", cmd, err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "qwen-code: ") {
				t.Errorf("err = %q", err)
			}
		})
	}
}

// TestCommandMCPConfig is the foreman turn's bridge as an argv assertion:
// a job carrying an MCP config is no longer refused, and the headless
// turn is strict.
func TestCommandMCPConfig(t *testing.T) {
	stubCLI(t)
	isolateQwenHome(t)
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", MCPConfig: "/tmp/mcp.json"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-p", "-o", "stream-json", "--dangerously-skip-permissions", "--setting-sources", "", "--mcp-config", "/tmp/mcp.json", "--strict-mcp-config"}
	if !reflect.DeepEqual(cmd.Args[1:], want) {
		t.Errorf("args = %q, want %q", cmd.Args[1:], want)
	}
}

func TestAttachCommand(t *testing.T) {
	stubCLI(t)
	const (
		prompt = "the opening prompt\nverbatim"
		config = "/state/mcp/turn-1/config.json"
		newID  = "11111111-2222-4333-8444-555555555555"
		status = `brigada status --line --state-dir "/x y"`
	)
	statusJSON := `{"statusLine":{"type":"command","command":"brigada status --line --state-dir \"/x y\""}}`
	// The attach is the user's own session: its source filter is user, the
	// value a headless job no longer passes
	// (TestAttachCommandIsTheUsersOwnSession).
	tail := []string{"--setting-sources", "user", "--mcp-config", config}
	cases := []struct {
		name   string
		job    adapter.Job
		resume string
		want   []string
	}{
		{"fresh chat", adapter.Job{Prompt: prompt, MCPConfig: config}, "",
			append([]string{"-i", prompt, "--session-id", newID}, tail...)},
		{"resumed chat", adapter.Job{Prompt: prompt, MCPConfig: config}, "old-1",
			append([]string{"-i", prompt, "--resume", "old-1", "--fork-session", "--session-id", newID}, tail...)},
		{"fresh chat with status line", adapter.Job{Prompt: prompt, MCPConfig: config, StatusLine: status}, "",
			append(append([]string{"-i", prompt, "--session-id", newID}, tail...), "--settings", statusJSON)},
		{"resumed chat with status line and model", adapter.Job{Prompt: prompt, Model: "qwen-subscription/qwen3.8-max", MCPConfig: config, StatusLine: status}, "old-1",
			append(append([]string{"-i", prompt, "--resume", "old-1", "--fork-session", "--session-id", newID, "-m", "qwen-subscription/qwen3.8-max"}, tail...), "--settings", statusJSON)},
		{"default model and no prompt", adapter.Job{Model: DefaultModel, MCPConfig: config}, "",
			append([]string{"--session-id", newID}, tail...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd, err := (&Adapter{}).AttachCommand(tc.job, dir, tc.resume, newID)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(cmd.Path) != "qwen" {
				t.Errorf("exe = %q", cmd.Path)
			}
			if !reflect.DeepEqual(cmd.Args[1:], tc.want) {
				t.Errorf("args = %q, want %q", cmd.Args[1:], tc.want)
			}
			if cmd.Dir != dir {
				t.Errorf("Dir = %q", cmd.Dir)
			}
			if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
				t.Error("the attach wired a stream; they are the caller's")
			}
		})
	}
}

// TestAttachCommandIsTheUsersOwnSession pins what a headless job's isolation
// must leave alone: the attach is the user's own session. Under a home
// holding the user's whole config directory it reads the user's settings
// (--setting-sources user), carries no settings object of brigada's beyond
// the status line, and runs on the ambient environment minus brigada's
// variables plus the harness's configured ones: the adapter sets no
// variable that would move or filter what the CLI loads.
func TestAttachCommandIsTheUsersOwnSession(t *testing.T) {
	stubCLI(t)
	configDir := isolateQwenHome(t)
	plantPersonalConfig(t, configDir)
	t.Setenv("BRIGADA_TOKEN", "secret")
	t.Setenv("QWEN_AMBIENT", "kept")
	const newID = "11111111-2222-4333-8444-555555555555"
	job := adapter.Job{Prompt: "p", Model: "qwen3.8-max", MCPConfig: "/state/mcp/turn-1/config.json", Env: []string{"QWEN_CONFIGURED=1"}}
	cmd, err := (&Adapter{}).AttachCommand(job, filepath.Dir(configDir), "old-1", newID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-i", "p", "--resume", "old-1", "--fork-session", "--session-id", newID, "-m", "qwen3.8-max", "--setting-sources", "user", "--mcp-config", "/state/mcp/turn-1/config.json"}
	if !reflect.DeepEqual(cmd.Args[1:], want) {
		t.Errorf("args = %q, want %q", cmd.Args[1:], want)
	}
	if cmd.Dir != filepath.Dir(configDir) {
		t.Errorf("Dir = %q", cmd.Dir)
	}
	if !reflect.DeepEqual(cmd.Env, append(workerEnv(os.Environ()), job.Env...)) {
		t.Error("env is not the ambient set minus BRIGADA_* plus the harness's configured variables")
	}
	assertEnv(t, cmd.Env, "HOME", filepath.Dir(configDir))
	assertEnv(t, cmd.Env, "QWEN_AMBIENT", "kept")
	assertEnv(t, cmd.Env, "QWEN_CONFIGURED", "1")
	if _, ok := envEntry(cmd.Env, "BRIGADA_TOKEN"); ok {
		t.Error("the attach's environment leaks a BRIGADA_ variable")
	}
	for _, name := range qwenDirVars {
		if _, ok := envEntry(cmd.Env, name); ok {
			t.Errorf("the attach's environment sets %s: it is the user's own session", name)
		}
	}
	for _, flag := range []string{"--settings", "--strict-mcp-config", "-p"} {
		if slices.Contains(cmd.Args, flag) {
			t.Errorf("the attach carries %s", flag)
		}
	}
}

// TestStrictMCPConfigHeadlessOnly: the headless turn offers the bridge
// alone, while the attach loads the user's own servers beside it; neither
// the TUI nor the stream flags leak into the other.
func TestStrictMCPConfigHeadlessOnly(t *testing.T) {
	stubCLI(t)
	job := adapter.Job{Prompt: "p", MCPConfig: "/tmp/mcp.json"}
	headless, err := (&Adapter{}).Command(job, t.TempDir(), "s")
	if err != nil {
		t.Fatal(err)
	}
	attach, err := (&Adapter{}).AttachCommand(job, t.TempDir(), "s", "new")
	if err != nil {
		t.Fatal(err)
	}
	has := func(args []string, flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	if !has(headless.Args, "--strict-mcp-config") {
		t.Errorf("headless turn not strict: %q", headless.Args)
	}
	for _, flag := range []string{"--strict-mcp-config", "-p", "-o", "--dangerously-skip-permissions"} {
		if has(attach.Args, flag) {
			t.Errorf("attach carries %s: %q", flag, attach.Args)
		}
	}
}

func TestAttachCommandRefusals(t *testing.T) {
	stubCLI(t)
	cases := []struct {
		name  string
		job   adapter.Job
		newID string
		want  string
	}{
		{"no new id", adapter.Job{MCPConfig: "/c"}, "", "new session id"},
		{"no bridge", adapter.Job{}, "n", "no MCP config"},
		{"effort", adapter.Job{MCPConfig: "/c", Effort: "high"}, "n", "effort"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := (&Adapter{}).AttachCommand(tc.job, t.TempDir(), "", tc.newID)
			if err == nil || cmd != nil {
				t.Fatalf("AttachCommand = %v, %v; want refusal", cmd, err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "qwen-code: ") {
				t.Errorf("err = %q", err)
			}
		})
	}
}

func TestBinaryOverride(t *testing.T) {
	cmd, err := (&Adapter{Binary: "/bin/sh"}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != "/bin/sh" {
		t.Errorf("Path = %q", cmd.Path)
	}
}

func readLines(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestParseNormal(t *testing.T) {
	a := &Adapter{}
	var events []adapter.Event
	for _, l := range readLines(t, "normal.jsonl") {
		if ev, ok := a.ParseEvent([]byte(l)); ok {
			events = append(events, ev)
		}
	}
	kinds := []adapter.EventKind{adapter.EvSession, adapter.EvMessage, adapter.EvToolStart, adapter.EvToolEnd, adapter.EvToolStart, adapter.EvToolEnd, adapter.EvMessage, adapter.EvSession}
	if len(events) != len(kinds) {
		t.Fatalf("got %d events: %+v", len(events), events)
	}
	for i, k := range kinds {
		if events[i].Kind != k {
			t.Errorf("event %d kind = %q, want %q", i, events[i].Kind, k)
		}
	}
	const session = "4bd8be37-d417-483f-80fa-6a3b99eeaf5b"
	if events[0].SessionID != session {
		t.Errorf("init session = %q", events[0].SessionID)
	}
	if events[2].Text != "Write" || events[2].Args == "" {
		t.Errorf("tool start = %+v", events[2])
	}
	if events[3].Text != "call_92a561522cdc4830865427a8" {
		t.Errorf("tool end = %+v", events[3])
	}
	if events[7].SessionID != session {
		t.Errorf("result session = %q", events[7].SessionID)
	}
	if got := a.ResultText(events); got != "done" {
		t.Errorf("ResultText = %q", got)
	}
}

func TestResultTextFallback(t *testing.T) {
	a := &Adapter{}
	events := []adapter.Event{
		{Kind: adapter.EvMessage, Text: "first"},
		{Kind: adapter.EvToolStart, Text: "x"},
		{Kind: adapter.EvMessage, Text: "last"},
	}
	if got := a.ResultText(events); got != "last" {
		t.Errorf("ResultText = %q", got)
	}
	if got := a.ResultText(nil); got != "" {
		t.Errorf("ResultText(nil) = %q", got)
	}
}

func TestParseIgnoresNoise(t *testing.T) {
	a := &Adapter{}
	for _, l := range []string{"", "  ", "qwen 1.0.0-preview.1", `{"type":"system","subtype":"other","session_id":"s"}`, `{"type":"mystery"}`, `{"type":"assistant","message":{"content":[]}}`} {
		if ev, ok := a.ParseEvent([]byte(l)); ok {
			t.Errorf("ParseEvent(%q) = %+v, want none", l, ev)
		}
	}
}

// weeklyLimitResult is the 402 result line of a real transcript: the
// subscription's weekly limit, with its reset time in quota.reset_at.
const weeklyLimitResult = `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":1,"errors":["inference.chatCompletions.stream: HTTP 402: {\"error\":{\"type\":\"billing_error\",\"code\":\"insufficient_quota\",\"message\":\"insufficient credits: top up and retry\",\"retryable\":false,\"quota\":{\"member_type\":\"plus\",\"reset_at\":1795080981}}}"],"error_code":"insufficient_quota"}`

// balanceResult is the same 402 line without quota.reset_at: a spent balance.
const balanceResult = `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":1,"errors":["inference.chatCompletions.stream: HTTP 402: {\"error\":{\"type\":\"billing_error\",\"code\":\"insufficient_quota\",\"message\":\"insufficient credits: top up and retry\",\"retryable\":false,\"quota\":{\"member_type\":\"plus\"}}}"],"error_code":"insufficient_quota"}`

// pinNow pins the package clock to a time before the fixture's reset.
func pinNow(t *testing.T) {
	t.Helper()
	old := now
	now = func() time.Time { return time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = old })
}

// TestWeeklyLimitFixtureStdout runs the weekly-limit stdout through
// ParseEvent: the last error event is a limit until the 402's reset time.
func TestWeeklyLimitFixtureStdout(t *testing.T) {
	pinNow(t)
	a := &Adapter{}
	var last adapter.Event
	var found bool
	for _, l := range readLines(t, "failure-weekly-limit.jsonl") {
		if ev, ok := a.ParseEvent([]byte(l)); ok && ev.Kind == adapter.EvError {
			last, found = ev, true
		}
	}
	if !found {
		t.Fatal("no error event")
	}
	if last.ErrorKind != adapter.ErrLimit {
		t.Errorf("kind = %q, want %q", last.ErrorKind, adapter.ErrLimit)
	}
	if want := "2026-11-19T09:36:21Z"; last.LimitUntil != want {
		t.Errorf("LimitUntil = %q, want %q", last.LimitUntil, want)
	}
	if !strings.Contains(last.Text, "HTTP 402") {
		t.Errorf("Text = %q, want the errors text", last.Text)
	}
}

func TestPlainErrorWeeklyLimit(t *testing.T) {
	pinNow(t)
	var result lineJSON
	if err := json.Unmarshal([]byte(weeklyLimitResult), &result); err != nil {
		t.Fatal(err)
	}
	a := &Adapter{}
	for name, parse := range map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent} {
		ev, ok := parse([]byte(result.Errors[0]))
		if !ok || ev.ErrorKind != adapter.ErrLimit || ev.LimitUntil != "2026-11-19T09:36:21Z" {
			t.Errorf("%s plain error = %+v, %v; want the weekly limit until its reset", name, ev, ok)
		}
	}
}

func TestWeeklyCreditsRelativeReset(t *testing.T) {
	pinNow(t)
	const message = "You've used up your weekly credits. Your credits are expected to reset in 1 day and 9 hours. You can wait or run /upgrade to get more credits."
	lines := []string{
		message,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["You've used up your weekly credits. Your credits are expected to reset in 1 day and 9 hours. You can wait or run /upgrade to get more credits."],"error_code":"insufficient_quota"}`,
	}
	a := &Adapter{}
	for _, line := range lines {
		for name, parse := range map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent} {
			ev, ok := parse([]byte(line))
			if !ok || ev.ErrorKind != adapter.ErrLimit || ev.LimitUntil != "2026-11-14T09:00:00Z" {
				t.Errorf("%s %q = %+v, %v; want the weekly limit until now+1d9h", name, line, ev, ok)
			}
		}
	}
}

func TestBalanceResetAtMalformed(t *testing.T) {
	pinNow(t)
	a := &Adapter{}
	for _, l := range []string{
		`{"type":"result","is_error":true,"errors":["HTTP 402: {\"error\":{\"type\":\"billing_error\",\"quota\":{\"reset_at\":\"soon\"}}}"]}`,
		`{"type":"result","is_error":true,"errors":["HTTP 402: {not json"]}`,
		`{"type":"result","is_error":true,"errors":["HTTP 402: billing_error"]}`,
		// 1700000000 is 2023-11-14, before the pinned clock.
		`{"type":"result","is_error":true,"errors":["HTTP 402: {\"error\":{\"type\":\"billing_error\",\"quota\":{\"reset_at\":1700000000}}}"]}`,
	} {
		ev, ok := a.ParseEvent([]byte(l))
		if !ok || ev.ErrorKind != adapter.ErrBalance || ev.LimitUntil != "" {
			t.Errorf("%s = %+v, %v; want balance with no LimitUntil", l, ev, ok)
		}
	}
}

func TestErrorResult(t *testing.T) {
	pinNow(t)
	a := &Adapter{}
	cases := []struct {
		line  string
		want  adapter.ErrorKind
		until string
	}{
		{`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Usage limit reached"}`, adapter.ErrLimit, ""},
		{`{"type":"result","is_error":true,"result":"something odd happened"}`, adapter.ErrOther, ""},
		{`{"type":"result","subtype":"error_max_turns","is_error":true}`, adapter.ErrOther, ""},
		{weeklyLimitResult, adapter.ErrLimit, "2026-11-19T09:36:21Z"},
		{balanceResult, adapter.ErrBalance, ""},
		{`{"type":"result","subtype":"error_during_execution","is_error":true,"error_code":"insufficient_quota"}`, adapter.ErrLimit, ""},
	}
	for _, tc := range cases {
		for name, parse := range map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent} {
			ev, ok := parse([]byte(tc.line))
			if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != tc.want || ev.LimitUntil != tc.until {
				t.Errorf("%s %s = %+v, %v; want %q until %q", name, tc.line, ev, ok, tc.want, tc.until)
			}
		}
	}
}

func TestFailureFixtures(t *testing.T) {
	a := &Adapter{}
	cases := map[string]adapter.ErrorKind{
		"failure-auth.txt":   adapter.ErrAuth,
		"failure-limit.txt":  adapter.ErrLimit,
		"failure-resume.txt": adapter.ErrResumeFailed,
		"failure-infra.txt":  adapter.ErrInfra,
		"failure-model.txt":  adapter.ErrModel,
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			var got adapter.ErrorKind
			for _, l := range readLines(t, name) {
				if ev, ok := a.ParseErrEvent([]byte(l)); ok && ev.Kind == adapter.EvError {
					got = ev.ErrorKind
				}
			}
			if got != want {
				t.Errorf("kind = %q, want %q", got, want)
			}
		})
	}
}

func TestStderrChatterIsNotAnEvent(t *testing.T) {
	a := &Adapter{}
	for _, l := range []string{"rate limited, retrying in 2s", "warning: deprecated flag", "MCP server requires authorization"} {
		if ev, ok := a.ParseErrEvent([]byte(l)); ok {
			t.Errorf("ParseErrEvent(%q) = %+v, want none", l, ev)
		}
	}
}
