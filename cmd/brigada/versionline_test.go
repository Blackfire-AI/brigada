package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// statusVersionTransport serves an in-process engine's handler without a
// listener and, on a status read, rewrites the answer's engine_version so
// a test can pose the engine as another build (or one that reports no
// version) without building a second binary. Every other call passes
// through unchanged.
type statusVersionTransport struct {
	handler http.Handler
	rewrite func(map[string]any) // nil leaves the answer as the engine sent it
}

func (tr statusVersionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	tr.handler.ServeHTTP(w, req)
	resp := w.Result()
	if tr.rewrite == nil || req.Method != http.MethodGet || req.URL.Path != "/v1/status" {
		return resp, nil
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return resp, nil
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}
	tr.rewrite(m)
	nb, _ := json.Marshal(m)
	resp.Body = io.NopCloser(bytes.NewReader(nb))
	resp.ContentLength = int64(len(nb))
	return resp, nil
}

// versionClient connects a command to the in-process handler with the
// version rewrite, as the real connect would to the socket.
func versionClient(handler http.Handler, rewrite func(map[string]any)) func(*runtime, string, io.Writer) (*api.Client, int) {
	return func(rt *runtime, role string, stderr io.Writer) (*api.Client, int) {
		_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
		if err != nil {
			return nil, fail(stderr, err)
		}
		return api.NewClientWithHTTPClient(&http.Client{Transport: statusVersionTransport{handler: handler, rewrite: rewrite}}, token), 0
	}
}

// TestStatusVersionFirstLineAndBuildLine covers `brigada status`'s engine
// line: the first line carries the version, an another-build
// engine adds exactly one line after it naming both versions and the way
// out, an engine that reports no version says so, and the same build adds
// no line. Over an in-process API, no engine process started.
func TestStatusVersionFirstLineAndBuildLine(t *testing.T) {
	cases := []struct {
		name        string
		rewrite     func(map[string]any)
		wantVersion string // the parenthetical on the first line
		wantLine    string // a substring of the one extra line; "" = no extra line
	}{
		{
			name:        "another build",
			rewrite:     func(m map[string]any) { m["engine_version"] = "1.4.1" },
			wantVersion: "(1.4.1)",
			wantLine:    "another build",
		},
		{
			name:        "no version reported",
			rewrite:     func(m map[string]any) { delete(m, "engine_version") },
			wantVersion: "(version not reported)",
			wantLine:    "doesn't report its version",
		},
		{
			name:        "same build",
			rewrite:     nil, // the engine reports this binary's own version
			wantVersion: "(" + version.String() + ")",
			wantLine:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := testsupport.ShortStateDir(t)
			paths := lifecycle.PathsOf(state)
			st := openFreshStore(t, paths.Store)
			t.Cleanup(func() { st.Close() })
			if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
				t.Fatal(err)
			}
			srv, err := api.New(context.Background(), st, engine.New(st, engine.Config{}), nil, paths.Tokens)
			if err != nil {
				t.Fatal(err)
			}
			oldConnect := connectClient
			vc := versionClient(srv.Handler(), tc.rewrite)
			connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
				return vc(rt, role, stderr)
			}
			t.Cleanup(func() { connectClient = oldConnect })

			var out, errs bytes.Buffer
			code := run(context.Background(), []string{"status", "--state-dir", state, "--no-start"}, &out, &errs)
			if code != 0 {
				t.Fatalf("status exit = %d, stderr = %q", code, errs.String())
			}
			lines := strings.Split(out.String(), "\n")
			if len(lines) < 2 {
				t.Fatalf("status printed %q, want the engine and jobs lines", out.String())
			}
			if !strings.HasPrefix(lines[0], "engine pid ") || !strings.Contains(lines[0], " up ") || !strings.HasSuffix(lines[0], tc.wantVersion) {
				t.Errorf("first line = %q, want `engine pid <pid> up <uptime> %s`", lines[0], tc.wantVersion)
			}
			if tc.wantLine == "" {
				if !strings.HasPrefix(lines[1], "jobs:") {
					t.Errorf("the same build adds a line: %q", lines[1])
				}
				return
			}
			if !strings.Contains(lines[1], tc.wantLine) {
				t.Fatalf("second line = %q, want it to say %q", lines[1], tc.wantLine)
			}
			if !strings.Contains(lines[1], version.String()) || !strings.Contains(lines[1], "brigada stop --engine --drain") || !strings.Contains(lines[1], "brigada start") {
				t.Errorf("the extra line = %q, want this command's version and the way out", lines[1])
			}
			if strings.Contains(lines[1], "older") || strings.Contains(lines[1], "newer") {
				t.Errorf("the extra line = %q, must say another build, not older/newer", lines[1])
			}
			if !strings.HasPrefix(lines[2], "jobs:") {
				t.Errorf("want exactly one extra line, then the jobs line; got %q", lines[2])
			}
		})
	}
}

// TestStatusRunnerVersionBuildLine covers `brigada status` naming a
// connected runner whose version differs from the command's or is missing:
// the extra line stays ONE line directly after the engine line, names the
// command's version and the runner, and is absent when both engine and
// connected runners report this command's version. Driven over an
// in-process handler with no engine or runner process.
func TestStatusRunnerVersionBuildLine(t *testing.T) {
	const otherRunner = "9.9.9-runner"
	cases := []struct {
		name     string
		rewrite  func(map[string]any)
		extra    bool
		contains []string
	}{
		{
			name: "only runner differs",
			rewrite: func(m map[string]any) {
				m["runner_versions"] = []map[string]any{{"name": "byhand", "version": otherRunner}, {"name": "same", "version": version.String()}}
			},
			extra:    true,
			contains: []string{"byhand", otherRunner, version.String(), "another build", "start your own runner", "`brigada resume`"},
		},
		{
			name: "runner reports no version",
			rewrite: func(m map[string]any) {
				m["runner_versions"] = []map[string]any{{"name": "old-runner", "version": ""}}
			},
			extra:    true,
			contains: []string{"old-runner", "doesn't report its version", version.String()},
		},
		{
			name: "engine and runner differ on one line",
			rewrite: func(m map[string]any) {
				m["engine_version"] = "9.9.8-engine"
				m["runner_versions"] = []map[string]any{{"name": "byhand", "version": otherRunner}}
			},
			extra:    true,
			contains: []string{"9.9.8-engine", "byhand", otherRunner, version.String(), "another build"},
		},
		{
			name: "engine and runner same build",
			rewrite: func(m map[string]any) {
				m["runner_versions"] = []map[string]any{{"name": "same", "version": version.String()}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := testsupport.ShortStateDir(t)
			paths := lifecycle.PathsOf(state)
			st := openFreshStore(t, paths.Store)
			t.Cleanup(func() { st.Close() })
			if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
				t.Fatal(err)
			}
			srv, err := api.New(context.Background(), st, engine.New(st, engine.Config{}), nil, paths.Tokens)
			if err != nil {
				t.Fatal(err)
			}
			oldConnect := connectClient
			connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
				_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
				if err != nil {
					return nil, fail(stderr, err)
				}
				return api.NewClientWithHTTPClient(&http.Client{Transport: statusVersionTransport{handler: srv.Handler(), rewrite: tc.rewrite}}, token), 0
			}
			t.Cleanup(func() { connectClient = oldConnect })

			var out, errs bytes.Buffer
			code := run(context.Background(), []string{"status", "--state-dir", state, "--no-start"}, &out, &errs)
			if code != 0 {
				t.Fatalf("status exit = %d, stderr = %q", code, errs.String())
			}
			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if len(lines) < 2 || !strings.HasPrefix(lines[0], "engine pid ") {
				t.Fatalf("status output = %q, want engine line then jobs or extra line", out.String())
			}
			if !tc.extra {
				if !strings.HasPrefix(lines[1], "jobs:") {
					t.Fatalf("same builds added a line: %q", lines[1])
				}
				return
			}
			if len(lines) < 3 || !strings.HasPrefix(lines[2], "jobs:") {
				t.Fatalf("want exactly one extra line between engine and jobs lines, got %q", out.String())
			}
			for _, want := range tc.contains {
				if !strings.Contains(lines[1], want) {
					t.Errorf("extra line %q lacks %q", lines[1], want)
				}
			}
			if strings.Contains(lines[1], "older") || strings.Contains(lines[1], "newer") {
				t.Errorf("extra line says older/newer: %q", lines[1])
			}

			// --line never carries the another-build line, even with a runner mismatch.
			out.Reset()
			errs.Reset()
			if code := run(context.Background(), []string{"status", "--state-dir", state, "--line"}, &out, &errs); code != 0 {
				t.Fatalf("status --line exit = %d", code)
			}
			if strings.Contains(out.String(), "another build") || strings.Contains(out.String(), "byhand") || len(strings.Split(strings.TrimSpace(out.String()), "\n")) != 1 {
				t.Errorf("status --line = %q, want one line with no build mismatch", out.String())
			}
		})
	}
}

// startVersionEnv is `brigada start`'s fixture for the version line: the
// in-process API on the state directory's socket (so a start neither
// spawns an engine nor misses one), with connectStart wired to the
// version rewrite. The stand-in runner binary is the caller's to set.
func startVersionEnv(t *testing.T, rewrite func(map[string]any)) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(context.Background(), st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatalf("listen on the test socket: %v", err)
	}
	server := httptest.NewUnstartedServer(srv.Handler())
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	oldConnect := connectStart
	vc := versionClient(srv.Handler(), rewrite)
	connectStart = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		return vc(rt, role, stderr)
	}
	t.Cleanup(func() { connectStart = oldConnect })
	return state
}

// TestStartAnotherBuildLineNoRunner covers `brigada start` with no runner
// and an another-build engine: it still starts the runner,
// exits 0, and prints the one another-build line. The engine is the
// in-process API; the runner is the stand-in, no engine process started.
func TestStartAnotherBuildLineNoRunner(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := startVersionEnv(t, func(m map[string]any) { m["engine_version"] = "1.4.1" })
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	rec, running, err := runnerstate.Running(dir)
	if err != nil || !running {
		t.Fatalf("the runner did not start: %+v live=%t err=%v", rec, running, err)
	}
	// The stand-in runner loops until a restart request; take it down so
	// the test leaves no process behind.
	t.Cleanup(func() { _ = syscall.Kill(rec.PID, syscall.SIGKILL) })
	if !strings.Contains(out.String(), "runner started (pid ") {
		t.Errorf("stdout = %q, want the runner started line", out.String())
	}
	if !strings.Contains(out.String(), "another build") || !strings.Contains(out.String(), "1.4.1") ||
		!strings.Contains(out.String(), version.String()) || !strings.Contains(out.String(), "brigada stop --engine --drain") {
		t.Errorf("stdout = %q, want the another-build line naming both versions and the way out", out.String())
	}
}

// TestStartAnotherBuildLineRunnerRunning covers the early path: a runner
// already running and an another-build engine — start reports
// the running runner, exits 0, and still prints the one another-build line.
func TestStartAnotherBuildLineRunnerRunning(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := startVersionEnv(t, func(m map[string]any) { m["engine_version"] = "1.4.1" })
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	pid := startRestartRunner(t, state, binary, saved...)

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	if !strings.Contains(out.String(), "runner already running (pid ") {
		t.Errorf("stdout = %q, want the runner already running line", out.String())
	}
	if rec, running, _ := runnerstate.Running(dir); !running || rec.PID != pid {
		t.Errorf("the running runner changed: %+v live=%t, want pid %d", rec, running, pid)
	}
	if !strings.Contains(out.String(), "another build") || !strings.Contains(out.String(), "1.4.1") ||
		!strings.Contains(out.String(), version.String()) || !strings.Contains(out.String(), "brigada stop --engine --drain") {
		t.Errorf("stdout = %q, want the another-build line naming both versions and the way out", out.String())
	}
}

// TestStartNamesAnotherBuildRunnerAlreadyRunning covers `brigada start`'s
// runner-already-running path beside an engine of this command's own build
// when the running runner is another build (the old runner beside a new
// engine): start names the runner on the one extra line, exits 0 and
// leaves the runner alone. The engine is in-process and the runner a
// stand-in helper — no engine process started.
func TestStartNamesAnotherBuildRunnerAlreadyRunning(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := startVersionEnv(t, func(m map[string]any) {
		m["engine_version"] = version.String()
		m["runner_versions"] = []map[string]any{{"name": "old-hand-runner", "version": "9.9.9-old"}}
	})
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	pid := startRestartRunner(t, state, binary, saved...)

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "runner already running (pid ") {
		t.Fatalf("start stdout = %q, want runner line plus one extra line", out.String())
	}
	for _, want := range []string{"old-hand-runner", "9.9.9-old", version.String(), "another build", "start your own runner"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("extra line %q lacks %q", lines[1], want)
		}
	}
	if rec, running, _ := runnerstate.Running(dir); !running || rec.PID != pid {
		t.Errorf("the running runner changed: %+v live=%t, want pid %d", rec, running, pid)
	}
}

// TestStartNoVersionReportedLine covers start against an engine that
// reports no version: the one extra line says the engine
// "doesn't report its version" and names this command's version and the
// way out, and the runner is left running.
func TestStartNoVersionReportedLine(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := startVersionEnv(t, func(m map[string]any) { delete(m, "engine_version") })
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	startRestartRunner(t, state, binary, saved...)

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	if !strings.Contains(out.String(), "runner already running (pid ") {
		t.Errorf("stdout = %q, want the runner already running line", out.String())
	}
	if !strings.Contains(out.String(), "doesn't report its version") || !strings.Contains(out.String(), version.String()) ||
		!strings.Contains(out.String(), "brigada stop --engine --drain") || !strings.Contains(out.String(), "brigada start") {
		t.Errorf("stdout = %q, want the no-version line naming this command's version and the way out", out.String())
	}
}

// TestStartSameBuildNoLine covers start against an engine of the same
// build: no version line at all, the runner reported as
// running, exit 0.
func TestStartSameBuildNoLine(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	state := startVersionEnv(t, nil) // the engine reports this binary's own version
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	startRestartRunner(t, state, binary, saved...)

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	if !strings.Contains(out.String(), "runner already running (pid ") {
		t.Errorf("stdout = %q, want the runner already running line", out.String())
	}
	if strings.Contains(out.String(), "another build") || strings.Contains(out.String(), "report its version") || strings.Contains(out.String(), "brigada stop --engine") {
		t.Errorf("the same build adds a version line: %q", out.String())
	}
}

// TestStartNoEngineNoBuildLine: when no engine answers, the early path
// has nothing to compare and prints no version line, and start never
// starts an engine just to compare.
func TestStartNoEngineNoBuildLine(t *testing.T) {
	binary := restartRunnerBinary(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	// The same fixture but with the socket listener closed, so no engine
	// answers; a running runner takes the early path.
	state := startVersionEnv(t, func(m map[string]any) { m["engine_version"] = "1.4.1" })
	dir := filepath.Join(state, "runner")
	saved := []string{"harness=codex,model=gpt-5"}
	if err := runnerstate.SaveAgents(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := runnerstate.SaveParallel(dir, 1); err != nil {
		t.Fatal(err)
	}
	pid := startRestartRunner(t, state, binary, saved...)
	// Take the socket away so no engine answers: the early path must not
	// compare, and start must not start an engine just to compare.
	if err := os.Remove(lifecycle.PathsOf(state).Socket); err != nil {
		t.Fatal(err)
	}

	var out, errs bytes.Buffer
	code := run(context.Background(), []string{"start", "--state-dir", state}, &out, &errs)
	if code != 0 || errs.String() != "" {
		t.Fatalf("start exit = %d, stderr = %q", code, errs.String())
	}
	if !strings.Contains(out.String(), "runner already running (pid ") {
		t.Errorf("stdout = %q, want the runner already running line", out.String())
	}
	if strings.Contains(out.String(), "another build") || strings.Contains(out.String(), "report its version") {
		t.Errorf("stdout = %q, want no version line when no engine answers", out.String())
	}
	if rec, running, _ := runnerstate.Running(dir); !running || rec.PID != pid {
		t.Errorf("the running runner changed: %+v live=%t, want pid %d", rec, running, pid)
	}
}
