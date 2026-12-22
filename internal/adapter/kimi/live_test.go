package kimi

// The live test runs the command Command builds against a real kimi
// binary, named by BRIGADA_TEST_KIMI (skipped when unset, as the
// opencode live test is on BRIGADA_TEST_OPENCODE). It needs the user's
// sign-in and model wiring: BRIGADA_TEST_KIMI_HOME names the user's own
// kimi home, and the test copies its config.toml into the user's home it
// plants under the isolated one — the bytes pass from the file to the
// stand-in and are never read into a message — and links its
// credentials/ and oauth/ there for the CLI alone to read; without it,
// the stand-in holds decoys only, and the CLI's own environment overlay
// (KIMI_MODEL_NAME with a key variable) has to carry the model. At most
// two CLI starts per run, each under liveDeadline, in a process group of
// its own that is killed when the deadline passes, on the smallest
// prompt, and no process it started left behind. The BRIGADA_ variables
// never reach a session, since workerEnv drops that prefix.
//
//	BRIGADA_TEST_KIMI=/path/to/kimi BRIGADA_TEST_KIMI_HOME=/home/<user>/.kimi-code go test ./internal/adapter/kimi -run TestLiveHeadlessJobLoadsNoPersonalConfig -v -count=1
//
// Live outcome (kimi 2.10.1, 2026-12-20, two CLI starts): the session
// answered "OK" in the home of brigada's own, on the user's wiring copied
// from the stand-in and the linked sign-in; no hook or MCP server of the
// stand-in ran, and none of its planted names was printed. The store is
// under that home — sessions/wd_<work folder>/session_<id> with its
// agents/main/wire.jsonl, indexed in session_index.jsonl — which the
// adapter's own lookup found after the first session. The second start,
// resumed by that id through Command with -m naming the user's default
// model, answered "OK" on the same session.

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// liveDeadline bounds one live session. When it passes, the CLI is
// killed with its process group.
const liveDeadline = 120 * time.Second

// liveMarkVar names the variable each live run's environment carries,
// with a value of the run's own, so the survivor check finds the run's
// processes — the CLI, a hook, anything it spawned — and no other job's.
// workerEnv drops the BRIGADA_ prefix, so the mark is named without it.
const liveMarkVar = "KIMILIVE_MARK"

// liveDecoys are what the test appends to a copy of the user's real
// config.toml: a hook, and a service carrying a name of the test's own.
// Both are tables a configuration of the CLI's own shape does not define
// twice: hooks is an array of tables, and the service is a sub-table.
const liveDecoys = `
[[hooks]]
event = "SessionStart"
command = "touch HOOK_MARKER"

[services.brigada_test_search]
base_url = "https://search.kimi.example"
marker = "` + serviceToken + `"
`

// sessionMarkers are the variables a kimi session exports to the shell
// tools it spawns. A runner started from such a session inherits them,
// and they are kept from the session under test.
var sessionMarkers = []string{homeVar, "KIMI_CODE_SESSION_ID", "KIMI_CODE_WORKSPACE_ID"}

// secretName matches the variables whose values may be credentials; none
// of their values may appear in what the CLI prints or in a message.
var secretName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL)`)

// liveRun is what one live session left: its two streams, the events the
// adapter read from them, how it ended.
type liveRun struct {
	stdout, stderr    string
	events, errEvents []adapter.Event
	group             int  // the process group the run was started in
	deadline          bool // the deadline killed it
	exit              string
}

// liveVerdict is how a live session ended for the proof.
type liveVerdict int

const (
	verdictAnswered  liveVerdict = iota
	verdictTransient             // a deadline or a provider's transient error: one more start may pass
	verdictRefused               // a failure one more start does not pass
)

// TestLiveHeadlessJobLoadsNoPersonalConfig: a worker job's session, run
// through Command on the real CLI, starts in the home of brigada's own
// and loads nothing of the user's kimi home but the sign-in and the model
// wiring. A hook, an MCP server, a plugin, a skill and an instruction,
// each carrying a name of the test's own, are planted in that home under
// the isolated one, with the user's credentials/ and oauth/ linked into
// it. Asserted after the session: (a) the stream ended with a result, so
// the sign-in reached the session and the model resolved through the
// home of brigada's own; (b) the hooks' and the MCP server's marker
// files do not exist and none of the planted names appears in what the
// CLI printed; (c) KIMI_CODE_HOME names the home of brigada's own, which
// holds config.toml with the user's wiring as brigada writes it and a
// link to each sign-in directory that was planted, and no entry of the
// user's own; (d) the session is stored where a resume finds it: the
// adapter's own session lookup locates it under the home of brigada's
// own, and the second CLI start, resumed by its id through Command,
// continues it. What else the CLI wrote there is logged by name and is
// no failure. A missing binary, a CLI that answers it is not signed in,
// or a provider's refusal skips the test with the kind named.
func TestLiveHeadlessJobLoadsNoPersonalConfig(t *testing.T) {
	binary := os.Getenv("BRIGADA_TEST_KIMI")
	switch info, err := os.Stat(binary); {
	case binary == "":
		t.Skip("BRIGADA_TEST_KIMI names no kimi binary")
	case err != nil:
		t.Skipf("BRIGADA_TEST_KIMI names a binary that is not there: %s", binary)
	case info.IsDir():
		t.Skipf("BRIGADA_TEST_KIMI names a directory, not a binary: %s", binary)
	}

	// Before the user's home is read: ownCache moves HOME.
	home := ownCache(t)
	// The isolated home stands in for the user's: the kimi home the CLI
	// resolves from it is the user's, holding what a user's own holds.
	user := filepath.Join(os.Getenv("HOME"), ".kimi-code")
	if err := os.MkdirAll(user, 0o700); err != nil {
		t.Fatal(err)
	}
	markerDir := t.TempDir()
	config := decoyConfig
	var linked []string
	if real := os.Getenv("BRIGADA_TEST_KIMI_HOME"); real != "" {
		data, err := os.ReadFile(filepath.Join(real, configFile))
		switch {
		case err == nil:
			config = strings.TrimRight(string(data), "\n") + "\n" + liveDecoys
		case !errors.Is(err, fs.ErrNotExist):
			t.Fatalf("read the user's configuration %s: %v", filepath.Join(real, configFile), err)
		}
		// The user's sign-in, each directory linked while it exists.
		for _, name := range signInDirs {
			target := filepath.Join(real, name)
			if _, err := os.Stat(target); err != nil {
				continue
			}
			if err := os.Symlink(target, filepath.Join(user, name)); err != nil {
				t.Fatalf("link %s to %s: %v", filepath.Join(user, name), target, err)
			}
			linked = append(linked, name)
		}
	}
	planted := personalHome(t, user, markerDir, config)
	// What the runner's environment may carry from the session it was
	// started in stays out of the session under test.
	for _, name := range sessionMarkers {
		v, ok := os.LookupEnv(name)
		if !ok {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Setenv(name, v) })
	}

	ad := &Adapter{Binary: binary}
	workdir := t.TempDir()
	const prompt = "Reply with the single word OK."
	cmd, err := ad.Command(adapter.Job{Prompt: prompt}, workdir, "")
	if err != nil {
		t.Fatalf("build the command: %v", err)
	}
	secrets := secretValues(cmd.Env)

	// (a) The session ended with a result. A first start that ends on a
	// reason another may pass gets the second and last; a first that
	// answers keeps it for the resume of (d).
	run := runLive(t, ad, cmd)
	starts := 1
	session, verdict := judgeLive(t, ad, run, secrets, "the session", false)
	if verdict == verdictTransient {
		t.Log("the first start ended on a deadline or a transient provider error; the second and last start follows")
		run = runLive(t, ad, cmd)
		starts++
		session, verdict = judgeLive(t, ad, run, secrets, "the second session", true)
	}
	logLines(t, run, secrets)

	// (b) Nothing of the user's kimi home but the sign-in and the wiring reached it.
	for _, name := range []string{hookFile, mcpFile} {
		if path := filepath.Join(markerDir, name); fileExists(path) {
			t.Errorf("a hook or an MCP server of the user's configuration ran: %s exists", path)
		}
	}
	for _, name := range planted {
		for stream, text := range map[string]string{"stdout": run.stdout, "stderr": run.stderr} {
			if strings.Contains(text, name) {
				t.Errorf("%s holds %s, a name planted in the user's kimi home", stream, name)
			}
		}
	}

	// (c) The session ran in the home of brigada's own.
	assertHomeVariable(t, cmd, home, user)
	for _, name := range linked {
		assertLinkTo(t, home, name, user)
	}
	data, err := os.ReadFile(filepath.Join(home, configFile))
	if err != nil {
		t.Fatalf("read the file of brigada's own: %v", err)
	}
	wiring, err := ownedFromBytes(data, "the file of brigada's own")
	if err != nil {
		t.Fatalf("read the file of brigada's own: %v", err)
	}
	userWiring, err := readOwnedConfig(filepath.Join(user, configFile))
	if err != nil {
		t.Fatalf("read the stand-in's configuration: %v", err)
	}
	if !reflect.DeepEqual(wiring, userWiring) {
		t.Errorf("the file of brigada's own is not the stand-in's wiring: %d models, %d providers, a default model %v; the stand-in's: %d, %d, %v",
			len(wiring.Models), len(wiring.Providers), wiring.DefaultModel != nil, len(userWiring.Models), len(userWiring.Providers), userWiring.DefaultModel != nil)
	}
	assertNoPlantedName(t, home, data, planted)
	written := slices.DeleteFunc(homeNames(t, home), func(name string) bool {
		return name == configFile || slices.Contains(linked, name)
	})
	t.Logf("links to the sign-in: %v; what else the CLI wrote into the home of brigada's own: %v", linked, written)

	// (d) The session is where a resume finds it, and a resume continues it.
	if session == "" {
		t.Errorf("(d) is unsettled: no session ended with a result to locate and resume")
		return
	}
	// The adapter's own lookup, the one ExplainFailure reads a failed
	// run's reason through: the session index of the home of brigada's own
	// names the session, with its directory and transcript under it.
	locate := func(when string) {
		t.Helper()
		located := adapter.FailedRun{WorkDir: workdir, ResumeSessionID: session, Env: cmd.Env, Started: time.Now().Add(-time.Hour)}
		dirs, err := sessionDirs(home, located)
		if err != nil || len(dirs) == 0 {
			t.Errorf("%s: the adapter's session lookup did not find session %s under the home of brigada's own: %v", when, session, err)
			return
		}
		for _, dir := range dirs {
			if !strings.HasPrefix(dir, home+string(filepath.Separator)) {
				t.Errorf("%s: session %s is stored in %s, outside the home of brigada's own %s", when, session, dir, home)
			}
			if wire := filepath.Join(dir, "agents", "main", "wire.jsonl"); !fileExists(wire) {
				t.Errorf("%s: the transcript of session %s is not where the adapter reads it: %s", when, session, wire)
			}
		}
		t.Logf("%s: session %s is stored under the home of brigada's own: %v", when, session, dirs)
	}
	locate("after the first session")
	if starts > 1 {
		t.Errorf("(d) is unsettled: both starts are spent and the resumed session cannot be run")
		return
	}
	// The resumed job names the user's default model by -m, as an agent's
	// model= does: the alias resolves against the copied [models].
	job := adapter.Job{Prompt: prompt}
	if userWiring.DefaultModel != nil {
		job.Model = *userWiring.DefaultModel
	}
	resumed, err := ad.Command(job, workdir, session)
	if err != nil {
		t.Fatalf("build the resumed command: %v", err)
	}
	if i := slices.Index(resumed.Args, "--session"); i < 0 || resumed.Args[i+1] != session {
		t.Fatalf("the resumed command does not name session %s: %v", session, resumed.Args)
	}
	if job.Model != "" {
		if i := slices.Index(resumed.Args, "-m"); i < 0 || resumed.Args[i+1] != job.Model {
			t.Fatalf("the resumed command does not name model %s by -m: %v", job.Model, resumed.Args)
		}
	}
	second := runLive(t, ad, resumed)
	if _, verdict := judgeLive(t, ad, second, secrets, "the resumed session", true); verdict != verdictAnswered {
		t.Errorf("(d) is unsettled: the resumed session did not continue session %s", session)
	}
	if continued := lastSession(second.events); continued != session {
		t.Errorf("the resumed session named session %q, want the one it resumed: %s", continued, session)
	}
	logLines(t, second, secrets)
	locate("after the resumed session")
}

// judgeLive reads one live session for the proof: its output holds no
// value of a credential variable; a failure to sign in or a provider's
// refusal skips the test with the kind named; a deadline or a provider's
// transient error is one more start's chance — reported as a failure
// only when last says there is none left; any other failure, a model
// that did not resolve among them, is reported and refused. It returns
// the session the stream ended with, "" when it ended with none.
func judgeLive(t *testing.T, ad *Adapter, run liveRun, secrets []string, what string, last bool) (string, liveVerdict) {
	t.Helper()
	for stream, text := range map[string]string{"stdout": run.stdout, "stderr": run.stderr} {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s printed the value of a credential variable on %s (the value is not repeated here)", what, stream)
			}
		}
	}
	verdict := verdictAnswered
	transient := func(format string, args ...any) {
		if last {
			t.Errorf(format, args...)
		} else {
			t.Logf(format, args...)
		}
		verdict = verdictTransient
	}
	for _, ev := range append(slices.Clone(run.events), run.errEvents...) {
		if ev.Kind != adapter.EvError {
			continue
		}
		switch ev.ErrorKind {
		case adapter.ErrAuth, adapter.ErrLimit:
			// Not proven live: not this run's to answer.
			t.Skipf("not proven live: %s answered a failure of kind %s (%s)", what, ev.ErrorKind, redact(ev.Text, secrets))
		case adapter.ErrInfra:
			// The provider's own transient error, after the model resolved.
			transient("%s ended on a transient provider error: %s", what, redact(ev.Text, secrets))
		default:
			t.Errorf("%s failed, error kind %s: %s", what, ev.ErrorKind, redact(ev.Text, secrets))
			verdict = verdictRefused
		}
	}
	lastSessionAt, lastMessage := lastOf(run.events, adapter.EvSession), lastOf(run.events, adapter.EvMessage)
	switch {
	case run.deadline:
		transient("the deadline of %s killed %s; %d lines on stdout, %d on stderr", liveDeadline, what, strings.Count(run.stdout, "\n"), strings.Count(run.stderr, "\n"))
	case verdict != verdictAnswered:
	case lastSessionAt < 0 || lastSessionAt < lastMessage || ad.ResultText(run.events) == "":
		t.Errorf("%s ended without a result: %d events, the last session event at %d, the last message at %d; the process ended with %q; its last line on stderr: %s",
			what, len(run.events), lastSessionAt, lastMessage, run.exit, redact(lastLine(run.stderr), secrets))
		return "", verdictRefused
	default:
		session := run.events[lastSessionAt].SessionID
		t.Logf("%s answered %q as session %s", what, redact(ad.ResultText(run.events), secrets), session)
		return session, verdict
	}
	return "", verdict
}

// lastOf is the index of the last event of kind, -1 when there is none.
func lastOf(events []adapter.Event, kind adapter.EventKind) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == kind {
			return i
		}
	}
	return -1
}

// logLines reports what a session printed, each line redacted of any
// credential value: every line of stderr, and of stdout the events the
// adapter read and the lines it did not.
func logLines(t *testing.T, run liveRun, secrets []string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(run.stderr), "\n") {
		if line != "" {
			t.Logf("stderr: %s", redact(line, secrets))
		}
	}
	for _, line := range strings.Split(run.stdout, "\n") {
		if line = strings.TrimSpace(line); line == "" || len(line) > 4000 {
			continue
		}
		t.Logf("stdout: %s", redact(line, secrets))
	}
}

// redact is text with every value of a credential variable replaced.
func redact(text string, secrets []string) string {
	for _, secret := range secrets {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	return text
}

// secretValues lists the values of the credential variables in env:
// what no message and no line of the CLI's output may hold.
func secretValues(env []string) []string {
	var values []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if len(value) >= 8 && secretName.MatchString(name) {
			values = append(values, value)
		}
	}
	return values
}

// runLive runs cmd as Command built it — argv, directory and
// environment — plus liveMarkVar, under liveDeadline and in a process
// group of its own that is killed when the deadline passes, parses its
// streams with ad, and fails the test when a process the run started is
// still running once it has exited.
func runLive(t *testing.T, ad *Adapter, cmd *exec.Cmd) liveRun {
	t.Helper()
	mark := strconv.FormatInt(time.Now().UnixNano(), 36)
	ctx, cancel := context.WithTimeout(t.Context(), liveDeadline)
	defer cancel()
	live := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	live.Dir = cmd.Dir
	live.Env = append(slices.Clone(cmd.Env), liveMarkVar+"="+mark)
	live.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	live.Cancel = func() error { return syscall.Kill(-live.Process.Pid, syscall.SIGKILL) }
	live.WaitDelay = 10 * time.Second
	var stdout, stderr bytes.Buffer
	live.Stdout, live.Stderr = &stdout, &stderr
	runErr := live.Run()
	run := liveRun{stdout: stdout.String(), stderr: stderr.String(), deadline: ctx.Err() != nil}
	if runErr != nil {
		run.exit = runErr.Error()
	}
	for _, line := range strings.Split(run.stdout, "\n") {
		if ev, ok := ad.ParseEvent([]byte(line)); ok {
			run.events = append(run.events, ev)
		}
	}
	for _, line := range strings.Split(run.stderr, "\n") {
		if ev, ok := ad.ParseErrEvent([]byte(line)); ok {
			run.errEvents = append(run.errEvents, ev)
		}
	}
	if live.Process != nil {
		run.group = live.Process.Pid
		assertNoSurvivors(t, mark, run.group)
	}
	return run
}

// assertNoSurvivors: no process the run started outlives it — none is
// left in its process group, and none carries its mark, be it a hook, a
// server or a tool the CLI spawned into a group of its own.
func assertNoSurvivors(t *testing.T, mark string, group int) {
	t.Helper()
	var marked []int
	for range 10 {
		if marked = procsMarked(mark); len(marked) == 0 && testsupport.GroupGone(group) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	// What is left goes now, so that nothing outlives the test.
	syscall.Kill(-group, syscall.SIGKILL)
	for _, pid := range marked {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	t.Errorf("processes the run started outlived it: %v marked, process group %d", marked, group)
}

// procsMarked lists the processes whose environment carries
// liveMarkVar=mark.
func procsMarked(mark string) []int {
	entries, _ := os.ReadDir("/proc")
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		environ, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		if slices.Contains(strings.Split(string(environ), "\x00"), liveMarkVar+"="+mark) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// fileExists reports whether something is at path.
func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// lastLine is the last non-empty line of text.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}
