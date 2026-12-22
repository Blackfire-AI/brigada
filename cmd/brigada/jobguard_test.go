package main

import (
	"bytes"
	"context"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/mcp"
	"github.com/Blackfire-AI/brigada/internal/runner"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The job guard's unit tests (design §5.8). They call the guard's
// functions and never a whole command, so none could start an engine or
// send a signal even if the guard were wrong. The suite itself runs
// inside marked jobs: each test sets the mark, or clears it with "".

// flagSetNames runs help over a command table and returns the name of
// every flag set the commands make.
func flagSetNames(t *testing.T, table map[string]command) []string {
	t.Helper()
	var names []string
	factory := newFlagSet
	newFlagSet = func(name, synopsis, description string) *flag.FlagSet {
		names = append(names, name)
		return factory(name, synopsis, description)
	}
	defer func() { newFlagSet = factory }()
	for _, cmd := range table {
		if code := cmd.run(context.Background(), []string{"--help"}, io.Discard, io.Discard); code != 0 {
			t.Errorf("%s --help: exit %d", cmd.name, code)
		}
		if len(cmd.subcommands) > 0 {
			names = append(names, flagSetNames(t, cmd.subcommands)...)
		}
	}
	return names
}

// unclassified returns the names that have no class.
func unclassified(names []string) []string {
	var out []string
	for _, n := range names {
		if _, ok := commandClasses[n]; !ok {
			out = append(out, n)
		}
	}
	return out
}

// realCommandNames is every command: those of the tables, the
// subcommands a command dispatches itself, mcp's forms, and the two
// dispatched outside the table.
func realCommandNames(t *testing.T) []string {
	t.Helper()
	sub := func(parent, name string) command {
		return command{name: parent + " " + name, run: func(ctx context.Context, args []string, stdout, stderr io.Writer) int {
			return commands[parent].run(ctx, append([]string{name}, args...), stdout, stderr)
		}}
	}
	names := flagSetNames(t, commands)
	names = append(names, flagSetNames(t, map[string]command{
		"land approve":  sub("land", "approve"),
		"land reject":   sub("land", "reject"),
		"agents add":    sub("agents", "add"),
		"agents remove": sub("agents", "remove"),
		"agents update": sub("agents", "update"),
		"agents reset":  sub("agents", "reset"),
		"readscope": {name: "readscope", run: func(ctx context.Context, args []string, stdout, stderr io.Writer) int {
			return runReadScope(ctx, args, strings.NewReader(""), stdout, stderr)
		}},
	})...)
	return append(names, "hold", "mcp --client", "mcp --coordinator")
}

// TestEveryCommandHasAClass: a command added without a class fails here,
// as the fixture shows, and no class outlives its command.
func TestEveryCommandHasAClass(t *testing.T) {
	names := realCommandNames(t)
	if missing := unclassified(names); len(missing) > 0 {
		t.Errorf("commands without a class in commandClasses: %q", missing)
	}
	for name, class := range commandClasses {
		if !slices.Contains(names, name) {
			t.Errorf("commandClasses has %q, which is no command", name)
		}
		if !slices.Contains([]commandClass{classRead, classWrite, classBridge}, class) {
			t.Errorf("%q has the unknown class %q", name, class)
		}
	}
	// The commands the compatibility document lists, so a subcommand its
	// command dispatches itself cannot be left out of the list above.
	doc, err := parseDocCommands(readCompatDoc(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range doc.subs {
		if !strings.HasPrefix(p, "hold ") && !slices.Contains(names, p) {
			t.Errorf("the documented subcommand %q was not checked", p)
		}
	}

	fixture := map[string]command{"fixture": {name: "fixture", run: func(_ context.Context, args []string, stdout, stderr io.Writer) int {
		code, _ := addCommon(newFlagSet("fixture", "brigada fixture", "A command nobody gave a class.")).parse(stdout, stderr, args)
		return code
	}}}
	if got := unclassified(flagSetNames(t, fixture)); !slices.Equal(got, []string{"fixture"}) {
		t.Errorf("unclassified(fixture) = %q, want the fixture command named", got)
	}
}

// TestClassOfFlagSet: the forms of mcp, and a command without a class,
// which counts as a write.
func TestClassOfFlagSet(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want commandClass
	}{
		{"mcp", nil, classBridge},
		{"mcp", []string{"--client"}, classRead},
		{"mcp", []string{"--coordinator"}, classRead},
		{"mcp", []string{"--client=false"}, classBridge},
		{"status", nil, classRead},
		{"stop", nil, classWrite},
		{"fixture", nil, classWrite},
	} {
		fs := makeFlagSet(c.name, "", "")
		fs.Bool("client", false, "")
		fs.Bool("coordinator", false, "")
		if err := fs.Parse(c.args); err != nil {
			t.Fatal(err)
		}
		if got := classOf(fs); got != c.want {
			t.Errorf("classOf(%s %q) = %s, want %s", c.name, c.args, got, c.want)
		}
	}
}

// resolveAs resolves the runtime of a command by its flag set's name.
func resolveAs(t *testing.T, name string, args ...string) (*runtime, int, string) {
	t.Helper()
	fs := makeFlagSet(name, "", "")
	common := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	rt, code := resolveRuntime(common, &stderr)
	return rt, code, stderr.String()
}

// TestJobStateDirComparison: which state directories are the marked one,
// as a command resolves them from its flag, its config file and the
// default.
func TestJobStateDirComparison(t *testing.T) {
	base := testsupport.ShortStateDir(t)
	dir := func(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
	for _, d := range []string{dir("real", "state"), dir("other"), dir("xdg", "brigada"), dir("real", "cwd")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		dir("link"):   dir("real", "state"),
		dir("parent"): dir("real"),
		dir("cwd"):    dir("real", "cwd"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	configWith := func(name, stateDir string) string {
		p := dir(name)
		if err := os.WriteFile(p, []byte("state_dir = "+stateDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	marked := configWith("marked.conf", dir("real", "state"))
	linked := configWith("linked.conf", dir("link"))
	other := configWith("other.conf", dir("other"))
	empty := dir("empty.conf")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", dir("xdg"))

	for _, c := range []struct {
		name string
		mark string
		cwd  string
		args []string
		want bool
	}{
		{"--state-dir", dir("real", "state"), "", []string{"--config", empty, "--state-dir", dir("real", "state")}, true},
		{"--state-dir with a trailing slash", dir("real", "state"), "", []string{"--config", empty, "--state-dir", dir("real", "state") + "/"}, true},
		{"--state-dir, relative", dir("real", "state"), dir("real"), []string{"--config", empty, "--state-dir", "state"}, true},
		{"--state-dir, relative from a symlinked directory", dir("real", "state"), dir("cwd"), []string{"--config", empty, "--state-dir", "../state"}, true},
		{"state_dir in the config file", dir("real", "state"), "", []string{"--config", marked}, true},
		{"the default directory", dir("xdg", "brigada"), "", []string{"--config", empty}, true},
		{"a symlink to it", dir("real", "state"), "", []string{"--config", empty, "--state-dir", dir("link")}, true},
		{"state_dir is a symlink to it", dir("real", "state"), "", []string{"--config", linked}, true},
		{"the mark is the symlink", dir("link"), "", []string{"--config", empty, "--state-dir", dir("real", "state")}, true},
		{"does not exist yet", dir("real", "new", "state"), "", []string{"--config", empty, "--state-dir", dir("real", "new", "state")}, true},
		{"does not exist yet, symlinked parent", dir("real", "new", "state"), "", []string{"--config", empty, "--state-dir", dir("parent", "new", "state")}, true},
		{"another that does not exist yet", dir("real", "new", "state"), "", []string{"--config", empty, "--state-dir", dir("parent", "new2", "state")}, false},
		{"another directory", dir("real", "state"), "", []string{"--config", empty, "--state-dir", dir("other")}, false},
		{"another directory in the config file", dir("real", "state"), "", []string{"--config", other}, false},
		{"--state-dir wins over the config file", dir("real", "state"), "", []string{"--config", marked, "--state-dir", dir("other")}, false},
		{"a directory below it", dir("real", "state"), "", []string{"--config", empty, "--state-dir", dir("real", "state", "private")}, false},
		{"no mark", "", "", []string{"--config", empty, "--state-dir", dir("real", "state")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runner.JobStateDirVar, c.mark)
			if c.cwd != "" {
				t.Chdir(c.cwd)
			}
			rt, code, stderr := resolveAs(t, "status", c.args...)
			if code != 0 {
				t.Fatalf("resolve: exit %d, %s", code, stderr)
			}
			got, ok := jobStateDir(rt.stateDir)
			if ok != c.want {
				t.Errorf("jobStateDir(%q) with the mark %q = %v, want %v", rt.stateDir, c.mark, ok, c.want)
			}
			if want := map[bool]string{true: c.mark}[c.want]; got != want {
				t.Errorf("the marked directory reads %q, want %q", got, want)
			}
		})
	}
}

// TestGuardRefusesWritesOnTheMarkedDirectory: by every command's own
// name, a write is refused on the marked directory with the one text and
// exit 1, reads and bridges pass, and all three pass on another
// directory and without a mark.
func TestGuardRefusesWritesOnTheMarkedDirectory(t *testing.T) {
	marked, other := testsupport.ShortStateDir(t), testsupport.ShortStateDir(t)
	config := filepath.Join(other, "config")
	if err := os.WriteFile(config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := "brigada: a command run by a job cannot change the engine that job runs under (state directory " + marked + "); for a private engine, name another directory with --state-dir DIR and its own config file with --config FILE\n"
	for name, class := range commandClasses {
		for _, c := range []struct {
			mark, dir string
			refused   bool
		}{
			{marked, marked, class == classWrite},
			{marked, other, false},
			{"", marked, false},
		} {
			t.Setenv(runner.JobStateDirVar, c.mark)
			rt, code, stderr := resolveAs(t, name, "--config", config, "--state-dir", c.dir)
			if c.refused {
				if rt != nil || code != 1 || stderr != want {
					t.Errorf("%s (%s) on the marked directory: exit %d, stderr %q; want 1, %q", name, class, code, stderr, want)
				}
			} else if rt == nil || code != 0 || stderr != "" {
				t.Errorf("%s (%s) with mark %q on %s: exit %d, stderr %q; want it to pass", name, class, c.mark, c.dir, code, stderr)
			}
		}
	}
}

// recordingEngine answers on a state directory's socket as an engine
// would and records the calls that arrive, health probes aside.
type recordingEngine struct {
	mu    sync.Mutex
	calls []string
}

func (e *recordingEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/health":
	case "/v1/whoami":
		io.WriteString(w, `{"kind":"foreman"}`)
		return
	default:
		e.mu.Lock()
		e.calls = append(e.calls, r.Method)
		e.mu.Unlock()
	}
	io.WriteString(w, "{}")
}

// take returns the recorded methods and forgets them.
func (e *recordingEngine) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

// startRecordingEngine serves a recordingEngine in this process on a
// fresh state directory that holds a token file.
func startRecordingEngine(t *testing.T) (*recordingEngine, *runtime) {
	t.Helper()
	dir := testsupport.ShortStateDir(t)
	rt := &runtime{stateDir: dir, paths: lifecycle.PathsOf(dir)}
	if err := lifecycle.EnsureTokenFile(rt.paths.Tokens); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", rt.paths.Socket)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingEngine{}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: rec}}
	srv.Start()
	t.Cleanup(srv.Close)
	return rec, rt
}

// connectRecorded is the client connect returns. --no-start is set, so
// the call starts nothing whatever the guard decides.
func connectRecorded(t *testing.T, rt *runtime) *api.Client {
	t.Helper()
	var stderr bytes.Buffer
	client, code := connect(context.Background(), rt, "client", true, &stderr)
	if code != 0 {
		t.Fatalf("connect: exit %d, %s", code, stderr.String())
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// TestConnectedClientRefusesWrites: on the marked directory the client
// connect returns sends its reads and refuses PUT and POST with the
// guard's text before they are sent; with another directory marked, and
// with none, the same calls arrive.
func TestConnectedClientRefusesWrites(t *testing.T) {
	ctx := context.Background()
	rec, rt := startRecordingEngine(t)
	for _, c := range []struct {
		name, mark string
		refuses    bool
	}{
		{"the marked directory", rt.stateDir, true},
		{"another directory marked", t.TempDir(), false},
		{"no mark", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runner.JobStateDirVar, c.mark)
			client := connectRecorded(t, rt)
			if _, err := client.Status(ctx); err != nil {
				t.Errorf("GET: %v", err)
			}
			if got := rec.take(); !slices.Equal(got, []string{http.MethodGet}) {
				t.Errorf("a read: %q arrived, want one GET", got)
			}
			for method, send := range map[string]func() error{
				http.MethodPost: func() error { _, err := client.Pause(ctx, "", engine.PauseOriginUser); return err },
				http.MethodPut:  func() error { _, err := client.SetWakeBudget(ctx, "", 5); return err },
			} {
				err := send()
				got := rec.take()
				if c.refuses {
					if err == nil || err.Error() != jobRefusal(rt.stateDir).Error() || len(got) != 0 {
						t.Errorf("%s: err=%v, %q arrived; want the guard's refusal and nothing sent", method, err, got)
					}
				} else if err != nil || !slices.Equal(got, []string{method}) {
					t.Errorf("%s: err=%v, %q arrived; want it sent", method, err, got)
				}
			}
		})
	}
}

// TestUserMCPWritesAreToolErrors: the tools of mcp --client and
// --coordinator over the marked directory's client serve a read and
// answer a write with the guard's text as a tool error; nothing of the
// write arrives.
func TestUserMCPWritesAreToolErrors(t *testing.T) {
	rec, rt := startRecordingEngine(t)
	t.Setenv(runner.JobStateDirVar, rt.stateDir)
	client := connectRecorded(t, rt)
	const ask = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_foreman","arguments":{"repo_url":"https://example.com/a/b","text":"hello"}}}`
	const read = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"history","arguments":{}}}`
	for name, offer := range map[string][]mcp.Tool{"--client": mcp.ClientTools, "--coordinator": mcp.CoordinatorTools} {
		call := func(line string) string {
			var out bytes.Buffer
			srv := &mcp.Server{Client: client, Tools: offer}
			if err := srv.Serve(context.Background(), strings.NewReader(line+"\n"), &out); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		if out, got := call(ask), rec.take(); !strings.Contains(out, `"isError":true`) ||
			!strings.Contains(out, "a command run by a job cannot change the engine") || len(got) != 0 {
			t.Errorf("mcp %s: the write answered %s and %q arrived; want a tool error and nothing sent", name, out, got)
		}
		if out, got := call(read), rec.take(); strings.Contains(out, `"isError":true`) || !slices.Contains(got, http.MethodGet) {
			t.Errorf("mcp %s: the read answered %s and %q arrived; want it served", name, out, got)
		}
	}
}

// TestSocketBridgeIsNotGuarded: mcp --socket acts for the job under its
// own token, so its write arrives on the marked directory too.
func TestSocketBridgeIsNotGuarded(t *testing.T) {
	rec, rt := startRecordingEngine(t)
	t.Setenv(runner.JobStateDirVar, rt.stateDir)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"answer","arguments":{"task":1,"text":"yes"}}}` + "\n")
	var out, stderr bytes.Buffer
	if code := serveSocketBridge(context.Background(), rt.paths.Socket, "job-token", in, &out, &stderr); code != 0 {
		t.Fatalf("bridge: exit %d, %s", code, stderr.String())
	}
	if got := rec.take(); !slices.Equal(got, []string{http.MethodPost}) {
		t.Errorf("the bridge's write: %q arrived, want one POST; answer %s", got, out.String())
	}
}

// TestEngineStartDecision: on the marked directory no command starts an
// engine, with or without --no-start, and the message says why; on
// another one, and without a mark, only --no-start keeps it from
// starting.
func TestEngineStartDecision(t *testing.T) {
	marked, other := t.TempDir(), t.TempDir()
	const flagWhy = "--no-start is set, so it was not started"
	guardWhy := "a command run by a job does not start the engine that job runs under (state directory " + marked + "), so it was not started; for a private engine, name another directory with --state-dir DIR and its own config file with --config FILE"
	for _, c := range []struct {
		name, mark, dir string
		noStart, start  bool
		why             string
	}{
		{"marked", marked, marked, false, false, guardWhy},
		{"marked, --no-start", marked, marked, true, false, guardWhy},
		{"another directory", marked, other, false, true, ""},
		{"another directory, --no-start", marked, other, true, false, flagWhy},
		{"no mark", "", marked, false, true, ""},
		{"no mark, --no-start", "", marked, true, false, flagWhy},
	} {
		t.Setenv(runner.JobStateDirVar, c.mark)
		if start, why := engineStart(c.dir, c.noStart); start != c.start || why != c.why {
			t.Errorf("%s: engineStart = %v, %q; want %v, %q", c.name, start, why, c.start, c.why)
		}
	}
}

// TestAbsJobConfig: the second mark is absolute before the working
// directory changes, whether it came from --config or the default, and
// whether or not the file exists.
func TestAbsJobConfig(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(real)
	for in, want := range map[string]string{
		"rel/config":      filepath.Join(real, "rel", "config"),
		"./config":        filepath.Join(real, "config"),
		"/abs/config":     "/abs/config",
		"../other/config": filepath.Join(filepath.Dir(real), "other", "config"),
	} {
		got, err := absJobConfig(in)
		if err != nil || got != want {
			t.Errorf("absJobConfig(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// What the runner then marks is the same file after it moves away.
	got, _ := absJobConfig("rel/config")
	t.Chdir(t.TempDir())
	if !filepath.IsAbs(got) || got != filepath.Join(real, "rel", "config") {
		t.Errorf("the mark %q moved with the working directory", got)
	}
}

// TestGuardConfigWrite: the check of init on the marked config file. It
// calls the function only; no engine and no command.
func TestGuardConfigWrite(t *testing.T) {
	dir := t.TempDir()
	marked := filepath.Join(dir, "marked")
	if err := os.WriteFile(marked, []byte("caps.global: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(marked, link); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "sub", "missing")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	defaultPath := lifecycle.DefaultConfigPath()
	linkedDir := filepath.Join(dir, "dirlink")
	if err := os.Symlink(dir, linkedDir); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, mark, path string
		refused          bool
	}{
		{"by --config", marked, marked, true},
		{"by default", defaultPath, defaultPath, true},
		{"through a symlink", marked, link, true},
		{"through a symlinked folder", marked, filepath.Join(linkedDir, "marked"), true},
		{"a file that does not exist yet", missing, missing, true},
		{"missing under a symlinked folder", missing, filepath.Join(linkedDir, "sub", "missing"), true},
		{"another file", marked, other, false},
		{"another default", marked, defaultPath, false},
		{"no mark", "", marked, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runner.JobConfigVar, c.mark)
			err := guardConfigWrite(c.path)
			if !c.refused {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || err.Error() != jobConfigRefusal(c.mark).Error() {
				t.Fatalf("err = %v, want the refusal naming %s", err, c.mark)
			}
			for _, part := range []string{"cannot change the config file of the engine that job runs under", c.mark, "--config FILE", "--state-dir DIR"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the refusal %q lacks %q", err, part)
				}
			}
		})
	}
}
