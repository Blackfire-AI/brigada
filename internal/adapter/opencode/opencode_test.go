package opencode

import (
	"context"
	"errors"
	"fmt"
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

// Command tests inspect the invocation without running the real CLI;
// parser tests replay its recorded JSONL from testdata/.
func stubCLI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := testsupport.WriteExecutable(filepath.Join(dir, "opencode"), []byte("#!/bin/sh\nexit 111\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestNameAndForemanCapability(t *testing.T) {
	a := &Adapter{}
	if a.Name() != "opencode" {
		t.Errorf("Name() = %q", a.Name())
	}
	if !adapter.ResumeCapable(a.Name()) {
		t.Fatal("opencode must be a harness the foreman can run on: it resumes headless and carries the bridge")
	}
	var _ adapter.Interactive = a
	var _ adapter.SessionWriteback = a
}

func TestCommand(t *testing.T) {
	stubCLI(t)
	const prompt = "--auto\nverbatim worker prompt with `quotes` and spaces"
	cases := []struct {
		name   string
		ad     Adapter
		model  string
		resume string
		want   []string
	}{
		{"fresh", Adapter{}, "", "", []string{"opencode", "run", "--standalone", "--format", "json", "--agent", "brigada"}},
		{"model", Adapter{}, "provider/model", "", []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "--agent", "brigada"}},
		{"resume with model", Adapter{}, "provider/model", "ses_123", []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "-s", "ses_123", "--agent", "brigada"}},
		{"resume CLI default", Adapter{}, DefaultModel, "ses_123", []string{"opencode", "run", "--standalone", "--format", "json", "-s", "ses_123", "--agent", "brigada"}},
		{"fresh CLI default", Adapter{}, DefaultModel, "", []string{"opencode", "run", "--standalone", "--format", "json", "--agent", "brigada"}},
		{"binary", Adapter{Binary: "/cli/opencode"}, "", "", []string{"/cli/opencode", "run", "--standalone", "--format", "json", "--agent", "brigada"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd, err := tc.ad.Command(adapter.Job{Prompt: prompt, Model: tc.model}, dir, tc.resume)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cmd.Args, tc.want) {
				t.Errorf("args = %q, want %q", cmd.Args, tc.want)
			}
			if cmd.Dir != dir {
				t.Errorf("Dir = %q, want %q", cmd.Dir, dir)
			}
			if cmd.Stdin == nil {
				t.Fatal("the headless prompt is not on stdin")
			}
			if got, err := io.ReadAll(cmd.Stdin); err != nil || string(got) != prompt {
				t.Errorf("stdin = %q, %v; want the prompt verbatim", got, err)
			}
			for _, flag := range []string{"--auto", "--yolo", "--dangerously-skip-permissions", "-c", "--continue"} {
				if slices.Contains(cmd.Args, flag) {
					t.Errorf("unexpected flag %q", flag)
				}
			}
		})
	}
}

// writeTurnConfig mimics the runner's per-session MCP config (§12.2): a
// private directory holding the harness-neutral config the runner writes,
// returned as the path a job's MCPConfig carries.
func writeTurnConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	config := `{"mcpServers":{"brigada":{"command":"/usr/local/bin/brigada","args":["mcp","--socket","/run/brigada/api.sock"],"env":{"BRIGADA_TOKEN":"lease-secret-9"}}}}`
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCommandForeman(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "runner-private-value")
	config := writeTurnConfig(t)
	dir := filepath.Dir(config)
	for _, resume := range []string{"", "ses_123"} {
		cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: config}, t.TempDir(), resume)
		if err != nil {
			t.Fatalf("resume %q: %v", resume, err)
		}
		if (resume != "") != slices.Contains(cmd.Args, "-s") || !slices.Contains(cmd.Args, "--standalone") {
			t.Errorf("resume %q: args = %q", resume, cmd.Args)
		}
		// The bridge rides the config content, its token by a file the
		// CLI reads. The foreman turn runs in the brigada-owned
		// configuration directory, as every headless kind does: never the
		// user's, which the ambient value names, and never through a file.
		bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(dir, "opencode-env-0") + `}"}}}`
		want := `OPENCODE_CONFIG_CONTENT=` + contentJSON(brigadaAgentJSON(foremanScope), foremanScope, bridge)
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("resume %q: env lacks %q", resume, want)
		}
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, "OPENCODE_PERMISSION=") {
				t.Errorf("resume %q: %s reached the CLI", resume, kv)
			}
			if strings.Contains(kv, "runner-private-value") || strings.Contains(kv, "lease-secret-9") {
				t.Errorf("resume %q: a secret reached the CLI's environment: %s", resume, kv)
			}
		}
		for _, name := range []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE"} {
			if !slices.Contains(cmd.Env, name+"=1") {
				t.Errorf("resume %q: %s is not set", resume, name)
			}
		}
		assertIsolationHeld(t, cmd.Env, home)
		assertBrigadaConfigDir(t, home)
		// The token's file, beside the runner's config, is 0600 and holds
		// the value alone.
		path := filepath.Join(dir, "opencode-env-0")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("resume %q: %v", resume, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "lease-secret-9" || info.Mode().Perm() != 0o600 {
			t.Errorf("resume %q: value file = %q mode %v", resume, data, info.Mode().Perm())
		}
	}
	// A config the runner's own write would answer with is refused
	// plainly, never run half-configured.
	if _, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", MCPConfig: filepath.Join(t.TempDir(), "gone.json")}, t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "gone.json") {
		t.Errorf("a missing MCP config: error = %v, want it named", err)
	}
}

func TestAttachCommand(t *testing.T) {
	stubCLI(t)
	own := clearOpencodeEnv(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "runner-private-value")
	t.Setenv("PWD", "/the/users/own/directory")
	if _, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: "p"}, t.TempDir(), "ses_1", "minted-1"); err == nil || !strings.Contains(err.Error(), "MCP config") {
		t.Errorf("a job without the bridge: error = %v, want the missing MCP config named", err)
	}
	config := writeTurnConfig(t)
	const prompt = "opening prompt with `quotes` and\nnewlines"
	cmd, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: prompt, Model: "provider/model", Effort: "high", MCPConfig: config}, "/checkout", "ses_9", "minted-9")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"opencode", "mini", "--standalone", "-s", "ses_9", "--agent", "brigada", "-m", "provider/model#high", "--prompt", prompt}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != "/checkout" {
		t.Errorf("Dir = %q, want /checkout", cmd.Dir)
	}
	for _, flag := range []string{"--auto", "--yolo", "--dangerously-skip-permissions", "--fork"} {
		if slices.Contains(cmd.Args, flag) {
			t.Errorf("unexpected flag %q", flag)
		}
	}
	if !slices.Contains(cmd.Env, "PWD=/checkout") {
		t.Errorf("the checkout is not named as PWD among %q", cmd.Env)
	}
	if slices.ContainsFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "OLDPWD=") || kv == "PWD=/the/users/own/directory" }) {
		t.Errorf("an inherited PWD survived among %q", cmd.Env)
	}
	// The bridge and the foreman scope ride the config content, as a
	// headless foreman turn carries them; the chat alone keeps the
	// question tool, for someone is there to answer. The chat runs as
	// brigada's agent, by --agent and by default_agent alike.
	chatScope := ownedScope(`"deny"`, `"deny"`, "allow")
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	wantContent := `OPENCODE_CONFIG_CONTENT=` + contentJSON(brigadaAgentJSON(chatScope), chatScope, bridge)
	if !slices.Contains(cmd.Env, wantContent) {
		t.Errorf("env %q lacks %q", cmd.Env, wantContent)
	}
	if i := slices.Index(cmd.Args, "--agent"); i < 0 || cmd.Args[i+1] != brigadaAgent {
		t.Errorf("args %q lack --agent brigada", cmd.Args)
	}
	for _, name := range []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE"} {
		if !slices.Contains(cmd.Env, name+"=1") {
			t.Errorf("%s is not set among %q", name, cmd.Env)
		}
	}
	// The chat names no OPENCODE_CONFIG_DIR of the adapter's: the attach is
	// the user's own session, and the variable arrives as the ambient value
	// of the test's own, whatever the host exports. Nor the old transport,
	// nor the token.
	if got := envValues(cmd.Env, "OPENCODE_CONFIG_DIR"); !slices.Equal(got, []string{own["OPENCODE_CONFIG_DIR"]}) {
		t.Errorf("OPENCODE_CONFIG_DIR entries = %d, want the ambient value of the test's own alone", len(got))
	}
	if slices.ContainsFunc(cmd.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "OPENCODE_PERMISSION=") || strings.Contains(kv, "lease-secret-9")
	}) {
		t.Errorf("the old transport or the token reached the chat among %q", cmd.Env)
	}
	for _, kv := range cmd.Env {
		if strings.Contains(kv, "runner-private-value") {
			t.Errorf("a runner secret reached the chat: %s", kv)
		}
	}
	// A fresh chat carries no session flag at all.
	fresh, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: "p", MCPConfig: config}, "/checkout", "", "minted-9")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fresh.Args, "-s") {
		t.Errorf("a fresh chat names a session: %q", fresh.Args)
	}
}

// stubSessionListCLI writes a stub opencode whose `--standalone session
// list --format json` prints the given JSON; any other invocation fails —
// a 2.x list without --standalone would ask a running background service.
func stubSessionListCLI(t *testing.T, list string) string {
	t.Helper()
	dir := t.TempDir()
	fixture := filepath.Join(dir, "sessions.json")
	if err := os.WriteFile(fixture, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "opencode")
	// /bin/cat, not cat: an earlier stubCLI in the same test may have
	// narrowed PATH to a directory that holds nothing but the CLI.
	script := "#!/bin/sh\ncase \"$*\" in *\"--standalone session list --format json\"*) /bin/cat '" + fixture + "' ;; *) exit 111 ;; esac\n"
	if err := testsupport.WriteExecutable(path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWritebackSessionID(t *testing.T) {
	// A chat that resumed a session keeps its id: the CLI is not asked.
	stubCLI(t)
	id, err := (&Adapter{}).WritebackSessionID(context.Background(), t.TempDir(), "ses_kept", time.Time{}, nil)
	if err != nil || id != "ses_kept" {
		t.Errorf("writeback = %q, %v; want ses_kept, no error", id, err)
	}

	// A fresh chat's id is discovered from the CLI's own list: the
	// newest session of the checkout wins, other directories and older
	// ones of the same checkout do not, and a checkout stored resolved
	// (/private/... on macOS) still matches.
	checkout := t.TempDir()
	resolved, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	started := time.UnixMilli(20)
	list := fmt.Sprintf(`[
		{"id":"ses_other","directory":"/somewhere/else","created":30,"updated":99},
		{"id":"ses_old","directory":%q,"created":5,"updated":10},
		{"id":"ses_new","directory":%q,"created":30,"updated":42}
	]`, resolved, checkout)
	a := &Adapter{Binary: stubSessionListCLI(t, list)}
	id, err = a.WritebackSessionID(context.Background(), checkout, "", started, nil)
	if err != nil || id != "ses_new" {
		t.Errorf("writeback = %q, %v; want ses_new, no error", id, err)
	}

	// No session the chat sent anything in, down to a list of zero bytes
	// (a 1.x with no session): nothing was sent, never a guess. A list that
	// can't be parsed is another error.
	for _, tc := range []struct {
		name, list string
		nothing    bool
	}{
		{"empty list", `[]`, true},
		{"zero bytes", "", true},
		{"an empty new session", fmt.Sprintf(`[{"id":"s","directory":%q,"created":30,"updated":30}]`, checkout), true},
		{"updated at the start", fmt.Sprintf(`[{"id":"s","directory":%q,"created":5,"updated":20}]`, checkout), true},
		{"not JSON", `nonsense`, false},
	} {
		a = &Adapter{Binary: stubSessionListCLI(t, tc.list)}
		id, err := a.WritebackSessionID(context.Background(), checkout, "", started, nil)
		if err == nil || errors.Is(err, adapter.ErrNothingWasSent) != tc.nothing {
			t.Errorf("%s: writeback = %q, %v; want an error, nothing sent %t", tc.name, id, err, tc.nothing)
		}
	}
}

// TestCommandEnv: the headless command's environment is the runner's
// ambient set minus everything brigada-prefixed and minus
// OPENCODE_PERMISSION, which v2 never reads; both project-config switches
// and the four names of the isolation are the adapter's alone, each
// ambient entry dropped and its own appended once, whatever the ambient
// value, and no OPENCODE_CONFIG reaches the CLI. A variable of the CLI's
// own is kept.
func TestCommandEnv(t *testing.T) {
	stubCLI(t)
	home := brigadaConfigDir(t)
	clearOpencodeEnv(t)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "runner-private-value")
	t.Setenv("BRIGADA_ENGINE_SOCKET", "/private/brigada.sock")
	t.Setenv("OPENCODE_AMBIENT", "keep-me")
	t.Setenv("OPENCODE_PERMISSION", `{"edit":"allow"}`)
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "0")
	t.Setenv("OPENCODE_CONFIG_PROJECT_DISABLE", "false")
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "BRIGADA_") || strings.Contains(kv, "runner-private-value") {
			t.Errorf("runner secret reached the worker: %s", kv)
		}
	}
	// Both project-config switches, each set once and to 1 over an
	// ambient value; no OPENCODE_PERMISSION, which v2 never reads.
	for _, name := range []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE"} {
		var got []string
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, name+"=") {
				got = append(got, kv)
			}
		}
		if !slices.Equal(got, []string{name + "=1"}) {
			t.Errorf("%s entries = %q, want it set to 1 alone", name, got)
		}
	}
	if slices.ContainsFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "OPENCODE_PERMISSION=") }) {
		t.Errorf("OPENCODE_PERMISSION reached the CLI among %q", cmd.Env)
	}
	if !slices.Contains(cmd.Env, "OPENCODE_AMBIENT=keep-me") {
		t.Error("CLI ambient environment was lost")
	}
	// The isolation, the adapter's alone: the directory is brigada's, never
	// the ambient one; each switch once, to 1; and no OPENCODE_CONFIG.
	assertIsolationHeld(t, cmd.Env, home)
	assertBrigadaConfigDir(t, home)
}

// TestWorkerPermissions proves the default rule with no permission=, a
// named permission= reaching bash/shell/edit/webfetch and every other
// tool that takes their rule (workerScope), the ambient
// OPENCODE_CONFIG_CONTENT merge (its other keys and other rules kept, a
// weaker same-key rule overridden, a permission string read as the {"*": ...}
// shorthand before brigada's keys, an invalid value refused), an unknown
// permission= refused, and the read-dirs per-pattern allow unaffected by
// any of it.
func TestWorkerPermissions(t *testing.T) {
	stubCLI(t)
	clearConfigEnv(t)
	const schema = "/runner-state/worktrees/task-9-author-s0.extra/schema"
	const live = "/runner-state/worktrees/task-9-author-s0.extra/live"
	// The per-pattern form puts "*" first and the per-dir allows after it,
	// in the read dirs' own order, so they win as the last match.
	extDirs := `{"*":"deny","` + schema + `":"allow","` + schema + `/**":"allow","` + live + `":"allow","` + live + `/**":"allow"}`
	allowScope := workerScope("allow", `"deny"`)
	askScope := workerScope("ask", `"deny"`)
	denyScope := workerScope("deny", `"deny"`)
	allowDirsScope := workerScope("allow", extDirs)
	// workerContent wraps the merged permission as the content document:
	// brigada's agent (and the built-in subagents when the subagent tool is
	// allowed) carrying the worker's own scope, default_agent, the merged
	// permission and any other ambient key.
	workerContent := func(scope, mergedPerm, other string, subagents bool) string {
		agents := brigadaAgentJSON(scope)
		if subagents {
			agents = workerAgentsJSON(scope)
		}
		s := `{"agent":` + agents + `,"default_agent":"brigada","permission":` + mergedPerm
		if other != "" {
			s += `,` + other
		}
		return `OPENCODE_CONFIG_CONTENT=` + s + `}`
	}
	plainAllow := workerContent(allowScope, allowScope, "", true)
	cases := []struct {
		name       string
		permission string
		ambient    string // OPENCODE_CONFIG_CONTENT, set when non-empty
		readDirs   []string
		want       string
		wantErr    bool
	}{
		{"default allow", "", "", nil, plainAllow, false},
		{"named ask reaches bash shell edit webfetch", "ask", "", nil, workerContent(askScope, askScope, "", true), false},
		{"named deny reaches bash shell edit webfetch", "deny", "", nil, workerContent(denyScope, denyScope, "", false), false},
		{"unknown permission refused", "bypassPermissions", "", nil, "", true},
		{"other ambient keys and rules kept, brigada's keys replaced", "allow",
			`{"provider":{"x":{"options":{"baseURL":"http://127.0.0.1:1"}}},"permission":{"bash":"ask","shell":"ask","edit":"ask","webfetch":"ask","read":"allow"}}`, nil,
			workerContent(allowScope, `{"read":"allow",`+strings.TrimPrefix(allowScope, "{"), `"provider":{"x":{"options":{"baseURL":"http://127.0.0.1:1"}}}`, true), false},
		{"weaker ambient external_directory overridden", "", `{"permission":{"external_directory":"allow"}}`, nil, plainAllow, false},
		{"ambient permission string is the star shorthand", "", `{"permission":"allow"}`, nil,
			workerContent(allowScope, `{"*":"allow",`+strings.TrimPrefix(allowScope, "{"), "", true), false},
		{"invalid ambient refused", "", "not json", nil, "", true},
		{"read dirs allowed, everything else denied", "", "", []string{schema, live}, workerContent(allowDirsScope, allowDirsScope, "", true), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			// No ambient value of the adapter's own decides anything here:
			// the content below is the test's alone, whatever the host
			// exports.
			clearConfigEnv(t)
			clearOpencodeEnv(t)
			if tc.ambient != "" {
				t.Setenv("OPENCODE_CONFIG_CONTENT", tc.ambient)
			}
			cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", ReadDirs: tc.readDirs, Permission: tc.permission}, t.TempDir(), "")
			if tc.wantErr {
				if err == nil {
					t.Fatal("Command accepted a permission that names none of opencode's own rules")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, kv := range cmd.Env {
				if strings.HasPrefix(kv, "OPENCODE_CONFIG_CONTENT=") {
					got = append(got, kv)
				}
			}
			if !slices.Equal(got, []string{tc.want}) {
				t.Errorf("env = %q, want %q alone", got, tc.want)
			}
		})
	}
}

// TestResolvePermissionRule: empty defaults to "allow" (a headless run
// cannot answer an ask), opencode's own three rules pass through
// unchanged, and anything else is refused with the value named.
func TestResolvePermissionRule(t *testing.T) {
	for _, tc := range []struct{ permission, want string }{
		{"", "allow"},
		{"ask", "ask"},
		{"allow", "allow"},
		{"deny", "deny"},
	} {
		got, err := resolvePermissionRule(tc.permission)
		if err != nil || got != tc.want {
			t.Errorf("resolvePermissionRule(%q) = %q, %v; want %q, nil", tc.permission, got, err, tc.want)
		}
	}
	if _, err := resolvePermissionRule("bypassPermissions"); err == nil || !strings.Contains(err.Error(), "bypassPermissions") {
		t.Errorf("resolvePermissionRule(bypassPermissions) = %v, want the value named", err)
	}
}

// TestCommandReviewPassThrough: a review takes job.Permission exactly as
// a worker does — opencode's own review read-only policy is retired
// (task 773), and brigada adds no read-only default of its own.
func TestCommandReviewPassThrough(t *testing.T) {
	stubCLI(t)
	for _, permission := range []string{"", "ask", "allow", "deny"} {
		t.Run(permission, func(t *testing.T) {
			workCmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Permission: permission}, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			reviewCmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Review: true, Permission: permission}, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(workCmd.Env, reviewCmd.Env) {
				t.Errorf("review env = %q, want the worker's own %q", reviewCmd.Env, workCmd.Env)
			}
		})
	}
}

func parseFixture(t *testing.T, name string, parse func([]byte) (adapter.Event, bool)) []adapter.Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var events []adapter.Event
	for _, line := range strings.Split(string(data), "\n") {
		if ev, ok := parse([]byte(line)); ok {
			events = append(events, ev)
		}
	}
	return events
}

func TestNormalFixture(t *testing.T) {
	a := &Adapter{}
	events := parseFixture(t, "normal.jsonl", a.ParseEvent)
	want := []adapter.Event{
		{Kind: adapter.EvSession, SessionID: "ses_fixture"},
		{Kind: adapter.EvToolEnd, Text: "read"},
		{Kind: adapter.EvUsage, Usage: &adapter.Usage{InputTokens: usageInt(10), OutputTokens: usageInt(5), CachedInputTokens: usageInt(0), ReasoningTokens: usageInt(0), ModelCalls: usageInt(1)}},
		{Kind: adapter.EvSession, SessionID: "ses_fixture"},
		{Kind: adapter.EvMessage, Text: "The final answer text."},
		{Kind: adapter.EvUsage, Usage: &adapter.Usage{InputTokens: usageInt(10), OutputTokens: usageInt(5), CachedInputTokens: usageInt(0), ReasoningTokens: usageInt(0), ModelCalls: usageInt(1)}},
	}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %+v, want %+v", events, want)
	}
	if got := a.ResultText(events); got != "The final answer text." {
		t.Errorf("ResultText = %q", got)
	}
	var session string
	for _, ev := range events {
		if ev.Kind == adapter.EvSession {
			session = ev.SessionID
		}
	}
	if session != "ses_fixture" {
		t.Errorf("write-back session = %q", session)
	}
}

func TestOutputLimitFixture(t *testing.T) {
	a := &Adapter{}
	events := parseFixture(t, "output-limit.jsonl", a.ParseEvent)
	var usage []adapter.Event
	for _, ev := range events {
		if ev.Kind == adapter.EvUsage {
			usage = append(usage, ev)
		}
	}
	if len(usage) != 2 {
		t.Fatalf("usage events = %+v, want 2", usage)
	}
	want := &adapter.OutputLimit{OutputTokens: 49, ReasoningTokens: 31951}
	if !reflect.DeepEqual(usage[0].OutputLimit, want) {
		t.Errorf("cut-off step carries %+v, want %+v", usage[0].OutputLimit, want)
	}
	if usage[0].Usage == nil || usage[0].Usage.ModelCalls == nil || *usage[0].Usage.ModelCalls != 1 {
		t.Errorf("cut-off step's usage = %+v, want the step counted", usage[0].Usage)
	}
	if usage[1].OutputLimit != nil {
		t.Errorf("a later step that stopped carries %+v, want the cut-off cleared", usage[1].OutputLimit)
	}
}

func TestFailureFixtures(t *testing.T) {
	a := &Adapter{}
	for _, tc := range []struct {
		file string
		kind adapter.ErrorKind
		text string
	}{
		{"failure-limit.jsonl", adapter.ErrLimit, "Usage limit reached: quota exhausted"},
		{"failure-auth.jsonl", adapter.ErrAuth, "Invalid API key"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			for _, parse := range []func([]byte) (adapter.Event, bool){a.ParseEvent, a.ParseErrEvent} {
				events := parseFixture(t, tc.file, parse)
				var failures []adapter.Event
				for _, ev := range events {
					if ev.Kind == adapter.EvError {
						failures = append(failures, ev)
					}
				}
				want := []adapter.Event{{Kind: adapter.EvError, ErrorKind: tc.kind, Text: tc.text, SessionID: "ses_fixture"}}
				if !slices.Equal(failures, want) {
					t.Errorf("failures = %+v, want %+v", failures, want)
				}
			}
		})
	}
}

// fixResetClock pins the clock and the zone limitReset reads.
func fixResetClock(t *testing.T) {
	t.Helper()
	oldNow, oldZone := now, localZone
	t.Cleanup(func() { now, localZone = oldNow, oldZone })
	now = func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC) }
	localZone = time.FixedZone("test", 2*3600)
}

// TestV2ErrorFixtures replays the error shape opencode 2.x writes
// ({type, message, status, retryAfterMs}, no name): a quota is a limit
// with the reset its message names, a free-model limit cools for the
// retryAfterMs the CLI gives, and a 402 is a balance refusal.
func TestV2ErrorFixtures(t *testing.T) {
	fixResetClock(t)
	stubCLI(t)
	for _, tc := range []struct {
		file, model string
		want        adapter.Event
	}{
		{"failure-limit-v2.jsonl", "zai-coding-plan/glm-5.4", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, SessionID: "ses_fixture",
			Text:       "Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-20 21:32:04",
			LimitUntil: "2026-10-20T21:32:04+08:00"}},
		{"failure-free-limit-v2.jsonl", "opencode/glm-5.3-free", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, SessionID: "ses_fixture",
			Text:       "Free usage limit reached. Connect a provider or subscribe to OpenCode Go to keep going, or switch models.",
			LimitUntil: "2026-10-20T12:14:47Z"}},
		{"failure-balance-v2.jsonl", "opencode/some-paid-model", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrBalance, SessionID: "ses_fixture",
			Text: "Insufficient balance. This request is pay-as-you-go, billed to OpenCode Models credits."}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			a := &Adapter{}
			if _, err := a.Command(adapter.Job{Prompt: "p", Model: tc.model}, t.TempDir(), ""); err != nil {
				t.Fatal(err)
			}
			for name, parse := range map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent} {
				var failures []adapter.Event
				for _, ev := range parseFixture(t, tc.file, parse) {
					if ev.Kind == adapter.EvError {
						failures = append(failures, ev)
					}
				}
				if want := []adapter.Event{tc.want}; !slices.Equal(failures, want) {
					t.Errorf("%s: failures = %+v, want %+v", name, failures, want)
				}
			}
		})
	}
}

func TestLimitResetFixture(t *testing.T) {
	fixResetClock(t)
	a := &Adapter{}
	const text = "Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-20 21:32:04"
	for name, parse := range map[string]func([]byte) (adapter.Event, bool){"stdout": a.ParseEvent, "stderr": a.ParseErrEvent} {
		events := parseFixture(t, "failure-limit-reset.jsonl", parse)
		want := []adapter.Event{{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: text, SessionID: "ses_fixture", LimitUntil: "2026-10-20T21:32:04+02:00"}}
		if !slices.Equal(events, want) {
			t.Errorf("%s: events = %+v, want %+v", name, events, want)
		}
	}
}

// TestLimitResetZoneFixture replays limit messages through adapters
// whose Command named the job's model: a Z.ai model's zone-less reset is
// read in Beijing wall-clock (UTC+8) whatever the machine's zone (the
// test zone is +02:00), a reset further away than the window the message
// names is clamped to now + window, and a non-Z.ai model keeps today's
// machine-zone read.
func TestLimitResetZoneFixture(t *testing.T) {
	fixResetClock(t)
	stubCLI(t)
	for _, tc := range []struct {
		name, model, file, text, want string
	}{
		{"zai zone-less is UTC+8", "zai-coding-plan/glm-4.6", "failure-limit-reset-zai.jsonl",
			"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-20 21:32:04",
			"2026-10-20T21:32:04+08:00"},
		{"zai reset beyond the window clamped", "zai-coding-plan/glm-4.6", "failure-limit-reset-zai-window.jsonl",
			"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-21 05:32:04 for 5 hour",
			"2026-10-20T14:00:00Z"},
		{"zhipuai zone-less is UTC+8", "zhipuai/glm-5", "failure-limit-reset-zai.jsonl",
			"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-20 21:32:04",
			"2026-10-20T21:32:04+08:00"},
		{"non-Z.ai model unchanged", "anthropic/claude-opus-4.6", "failure-limit-reset.jsonl",
			"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-10-20 21:32:04",
			"2026-10-20T21:32:04+02:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Adapter{}
			if _, err := a.Command(adapter.Job{Prompt: "p", Model: tc.model}, t.TempDir(), ""); err != nil {
				t.Fatal(err)
			}
			events := parseFixture(t, tc.file, a.ParseEvent)
			want := []adapter.Event{{Kind: adapter.EvError, ErrorKind: adapter.ErrLimit, Text: tc.text, SessionID: "ses_fixture", LimitUntil: tc.want}}
			if !slices.Equal(events, want) {
				t.Errorf("events = %+v, want %+v", events, want)
			}
		})
	}
}

func TestLimitReset(t *testing.T) {
	fixResetClock(t)
	const zai = "zai-coding-plan/glm-4.6"
	for _, tc := range []struct{ text, model, want string }{
		{"Your limit will reset at 2026-10-20 21:32:04", "", "2026-10-20T21:32:04+02:00"},
		{"Your limit will reset at 2026-10-20 21:32", "", "2026-10-20T21:32:00+02:00"},
		{"Your limit will reset at 2026-10-20T21:32:04Z.", "", "2026-10-20T21:32:04Z"},
		{"Your limit will reset at 2026-10-20 21:32:04 UTC", "", "2026-10-20T21:32:04Z"},
		{"Your limit will reset at 2026-10-20 21:32:04+08:00", "", "2026-10-20T21:32:04+08:00"},
		{"Your limit will reset at 2026-10-20 21:32:04 -0500", "", "2026-10-20T21:32:04-05:00"},
		{"Your limit will reset at 2026-10-20 07:00:00", "", ""}, // already past
		{"Your limit will reset at 2026-13-20 21:32:04", "", ""},
		{"Your limit will reset at 2026-02-31 21:32:04", "", ""},
		{"Your limit will reset soon", "", ""},
		{"", "", ""},
		// A Z.ai model's zone-less reset is Beijing wall-clock (UTC+8);
		// an explicit zone keeps its own, and other models are unchanged.
		{"Your limit will reset at 2026-10-20 21:32:04", zai, "2026-10-20T21:32:04+08:00"},
		{"Your limit will reset at 2026-10-20 21:32:04+08:00", zai, "2026-10-20T21:32:04+08:00"},
		{"Your limit will reset at 2026-10-20T21:32:04Z", zai, "2026-10-20T21:32:04Z"},
		{"Your limit will reset at 2026-10-20 21:32:04", "zhipuai/glm-5", "2026-10-20T21:32:04+08:00"},
		{"Your limit will reset at 2026-10-20 21:32:04", "anthropic/claude-opus-4.6", "2026-10-20T21:32:04+02:00"},
		// A reset further away than the window the message names is
		// clamped to now + window.
		{"Your limit will reset at 2026-10-21 05:32:04 for 5 hour", zai, "2026-10-20T14:00:00Z"},
		{"Your limit will reset at 2026-10-20 20:30:00 for 5 hour", zai, "2026-10-20T20:30:00+08:00"}, // inside the window: kept
		{"Your limit will reset at 2026-10-20 21:32:04 for 5 hour", "", "2026-10-20T14:00:00Z"},
	} {
		if got := limitReset(tc.text, tc.model); got != tc.want {
			t.Errorf("limitReset(%q, %q) = %q, want %q", tc.text, tc.model, got, tc.want)
		}
	}
}

func TestPermissionRejectFixture(t *testing.T) {
	a := &Adapter{}
	const text = "permission requested: external_directory (/Users/worker/projects/.worktrees/brigada-build-bare/internal/engine/*); auto-rejecting"
	events := parseFixture(t, "permission-reject.txt", a.ParseErrEvent)
	want := []adapter.Event{
		{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: text},
		{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: text},
	}
	if !slices.Equal(events, want) {
		t.Errorf("events = %+v, want %+v", events, want)
	}
	// The notice rides stderr only; the JSON stream must not read it.
	data, err := os.ReadFile(filepath.Join("testdata", "permission-reject.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if _, ok := a.ParseEvent([]byte(line)); ok {
			t.Errorf("ParseEvent read a stderr notice: %q", line)
		}
	}
}

func TestParseErrEvent(t *testing.T) {
	const plain = "! permission requested: external_directory (/tmp/other/*); auto-rejecting"
	cases := []struct {
		name string
		line string
		want adapter.Event
		ok   bool
	}{
		{"coloured", "\x1b[93m\x1b[1m! \x1b[0mpermission requested: external_directory (/tmp/other/*); auto-rejecting", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "permission requested: external_directory (/tmp/other/*); auto-rejecting"}, true},
		{"plain", plain, adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "permission requested: external_directory (/tmp/other/*); auto-rejecting"}, true},
		{"several patterns", "! permission requested: bash (git push, rm -rf *); auto-rejecting", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "permission requested: bash (git push, rm -rf *); auto-rejecting"}, true},
		{"other permission", "! permission requested: webfetch (https://example.invalid/*); auto-rejecting", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "permission requested: webfetch (https://example.invalid/*); auto-rejecting"}, true},
		{"no marker", "permission requested: external_directory (/tmp/*); auto-rejecting", adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "permission requested: external_directory (/tmp/*); auto-rejecting"}, true},
		{"missing suffix", "! permission requested: external_directory (/tmp/*); approved", adapter.Event{}, false},
		{"missing colon", "! permission requested external_directory (/tmp/*); auto-rejecting", adapter.Event{}, false},
		{"missing patterns", "! permission requested: external_directory; auto-rejecting", adapter.Event{}, false},
		{"prose with markers", "a permission requested: none here; auto-rejecting, says the log", adapter.Event{}, false},
		{"noise", "warning: permission denied", adapter.Event{}, false},
	}
	a := &Adapter{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := a.ParseErrEvent([]byte(tc.line))
			if ok != tc.ok || got != tc.want {
				t.Errorf("ParseErrEvent = (%+v, %v), want (%+v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestParseEvent(t *testing.T) {
	cases := []struct {
		name string
		line string
		want adapter.Event
		ok   bool
	}{
		// Running is a documented ToolState, but v1.19.0 does not emit
		// it on the JSON run path. This is a schema test, not a recording.
		{"running tool", `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"status":"running"}}}`, adapter.Event{Kind: adapter.EvToolStart, Text: "read"}, true},
		{"failed tool ends normally", `{"type":"tool_use","part":{"type":"tool","tool":"bash","state":{"status":"error","error":"401 is file content"}}}`, adapter.Event{Kind: adapter.EvToolEnd, Text: "bash"}, true},
		{"pending tool ignored", `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"status":"pending"}}}`, adapter.Event{}, false},
		{"unknown tool state", `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"status":"future"}}}`, adapter.Event{}, false},
		{"tool without name", `{"type":"tool_use","part":{"type":"tool","state":{"status":"completed"}}}`, adapter.Event{}, false},
		{"unknown event with session", `{"type":"future","sessionID":"ses_unknown","part":{"type":"text","text":"ignore"}}`, adapter.Event{}, false},
		{"server event is not CLI event", `{"type":"message.part.updated","properties":{"part":{"type":"text","text":"ignore"}}}`, adapter.Event{}, false},
		{"unknown part", `{"type":"text","part":{"type":"future","text":"ignore"}}`, adapter.Event{}, false},
		{"empty text", `{"type":"text","part":{"type":"text","text":""}}`, adapter.Event{}, false},
		{"missing session", `{"type":"step_start","part":{"type":"step-start"}}`, adapter.Event{}, false},
		{"missing error", `{"type":"error"}`, adapter.Event{}, false},
		{"unknown error shape", `{"type":"error","error":"quota"}`, adapter.Event{}, false},
		{"v2 unavailable variant is a refused effort", `{"type":"error","sessionID":"ses_x","error":{"type":"provider.no-route","message":"Variant unavailable for zai-coding-plan/glm-5.3-flash: minimal"}}`,
			adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrEffortRejected, SessionID: "ses_x", Text: "Variant unavailable for zai-coding-plan/glm-5.3-flash: minimal"}, true},
		{"v2 type without message", `{"type":"error","error":{"type":"unknown"}}`, adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: "unknown"}, true},
		{"noise", "warning: quota 429", adapter.Event{}, false},
		{"blank", "  ", adapter.Event{}, false},
		{"broken JSON", `{"type":`, adapter.Event{}, false},
		{"non-object", `[]`, adapter.Event{}, false},
	}
	a := &Adapter{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := a.ParseEvent([]byte(tc.line))
			if ok != tc.ok || got != tc.want {
				t.Errorf("ParseEvent = (%+v, %v), want (%+v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		text   string
		want   adapter.ErrorKind
	}{
		{"APIError", 429, "request rejected", adapter.ErrLimit},
		{"APIError", 401, "request rejected", adapter.ErrAuth},
		{"APIError", 403, "request rejected", adapter.ErrAuth},
		{"ProviderAuthError", 0, "No credentials configured", adapter.ErrAuth},
		{"APIError", 0, "HTTP 429", adapter.ErrLimit},
		{"APIError", 0, "Usage-limit reached", adapter.ErrLimit},
		{"APIError", 0, "Rate limit exceeded", adapter.ErrLimit},
		{"APIError", 0, "Too many requests", adapter.ErrLimit},
		{"APIError", 0, "invalid_api_key", adapter.ErrAuth},
		{"APIError", 0, "Invalid-key", adapter.ErrAuth},
		{"APIError", 0, "Unauthorized (401)", adapter.ErrAuth},
		{"APIError", 0, "Forbidden (403)", adapter.ErrAuth},
		{"UnknownError", 0, "endpoint vanished", adapter.ErrOther},
		{"APIError", 402, "payment required", adapter.ErrBalance},
		{"APIError", 0, "Insufficient balance. Top up", adapter.ErrBalance},
	} {
		t.Run(tc.text, func(t *testing.T) {
			e := errorJSON{Name: tc.name}
			e.Data.StatusCode, e.Data.Message = tc.status, tc.text
			if got := errorKind(e); got != tc.want {
				t.Errorf("errorKind = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestErrorKindsV2 classifies the 2.x shape: status and type, with
// the message at the top level.
func TestErrorKindsV2(t *testing.T) {
	for _, tc := range []struct {
		typ    string
		status int
		text   string
		want   adapter.ErrorKind
	}{
		{"provider.quota", 429, "Usage limit reached for 5 hour.", adapter.ErrLimit},
		{"provider.quota", 0, "Weekly/Monthly Limit Exhausted.", adapter.ErrLimit},
		{"provider.quota", 0, "something new", adapter.ErrLimit},
		{"provider.free-limit", 0, "Free usage limit reached.", adapter.ErrLimit},
		{"provider.quota", 402, "Insufficient balance.", adapter.ErrBalance},
		{"provider.quota", 0, "Insufficient balance.", adapter.ErrBalance},
		{"provider.auth", 401, "rejected", adapter.ErrAuth},
		{"provider.no-route", 0, "Variant unavailable for x: minimal", adapter.ErrEffortRejected},
		{"provider.no-route", 0, "No route to the provider", adapter.ErrOther},
		{"unknown", 0, "Location not found: /tmp/w", adapter.ErrOther},
	} {
		t.Run(tc.typ+" "+tc.text, func(t *testing.T) {
			e := errorJSON{Type: tc.typ, Status: tc.status, Message: tc.text}
			if got := errorKind(e); got != tc.want {
				t.Errorf("errorKind = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestResultText(t *testing.T) {
	a := &Adapter{}
	for _, tc := range []struct {
		name   string
		events []adapter.Event
		want   string
	}{
		{"no events", nil, ""},
		{"no messages", []adapter.Event{{Kind: adapter.EvToolEnd, Text: "read"}}, ""},
		{"last assistant wins", []adapter.Event{
			{Kind: adapter.EvMessage, Text: "narration"},
			{Kind: adapter.EvToolEnd, Text: "read"},
			{Kind: adapter.EvMessage, Text: "the answer"},
			{Kind: adapter.EvSession, SessionID: "ses_123"},
		}, "the answer"},
		{"later tool preserves last message", []adapter.Event{
			{Kind: adapter.EvMessage, Text: "last message"},
			{Kind: adapter.EvToolEnd, Text: "read"},
		}, "last message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.ResultText(tc.events); got != tc.want {
				t.Errorf("ResultText = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCommandForemanClientFlag: the adapter copies the bridge's MCPConfig
// args — here carrying `--client` — verbatim into the bridge's command.
func TestCommandForemanClientFlag(t *testing.T) {
	stubCLI(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{"brigada":{"command":"/usr/local/bin/brigada","args":["mcp","--socket","/run/brigada/api.sock","--client"],"env":{"BRIGADA_TOKEN":"lease-secret-9"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: config}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := `"command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock","--client"]`
	if !slices.ContainsFunc(cmd.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "OPENCODE_CONFIG_CONTENT=") && strings.Contains(kv, want)
	}) {
		t.Errorf("env %q lacks the bridge command %s", cmd.Env, want)
	}
}
