package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// The session turn tests drive the shared turn (runSessionTurn) with a
// caller other than the foreman's. No job kind but the foreman's leases
// a session turn yet, so there is no engine behind them: the run is
// built by hand and its completions are caught on the wire.

// sessionTurnCompletion is what a caught completion said.
type sessionTurnCompletion struct {
	Result     string `json:"result"`
	Error      string `json:"error"`
	ErrorKind  string `json:"error_kind"`
	LimitUntil string `json:"limit_until"`
	LimitModel string `json:"limit_model"`
	SessionID  string `json:"session_id"`
	// PromptSize and PromptLimit are a prompt_too_big failure's numbers.
	PromptSize  int64 `json:"prompt_size"`
	PromptLimit int64 `json:"prompt_limit"`
}

// sessionTurnRun builds a run whose client answers every call ok and
// keeps the completions it was sent.
func sessionTurnRun(t *testing.T, script string) (*jobRun, func() []sessionTurnCompletion) {
	t.Helper()
	var mu sync.Mutex
	var got []sessionTurnCompletion
	client := api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(req.URL.Path, "/v1/runner/complete") {
			var comp sessionTurnCompletion
			if err := json.Unmarshal(data, &comp); err != nil {
				return nil, err
			}
			mu.Lock()
			got = append(got, comp)
			mu.Unlock()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"answer":"ok"}`)), Header: make(http.Header)}, nil
	})}, "test-token")
	cfg := &Config{
		StateDir:       t.TempDir(),
		Socket:         filepath.Join(t.TempDir(), "engine.sock"),
		Agents:         []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1"}},
		Adapters:       []adapter.Adapter{&fake.Adapter{Script: script}},
		HeartbeatEvery: time.Hour,
		Clock:          realClock(),
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r := &jobRun{cfg: cfg, client: client, grant: &api.JobGrant{
		JobID: 1, LeaseID: "lease", Kind: string(engine.KindForeman), Agent: "fake", AgentModel: "fake-1",
		Mode: string(engine.ModeSession), Prompt: "wake",
	}}
	r.startedAt = r.now()
	return r, func() []sessionTurnCompletion {
		mu.Lock()
		defer mu.Unlock()
		return append([]sessionTurnCompletion(nil), got...)
	}
}

func TestFinishWithCLIErrorSendsLimitModel(t *testing.T) {
	r, completions := sessionTurnRun(t, "")
	r.finishWithCLIError(context.Background(), "worker CLI failed (limit)", &adapter.Event{
		ErrorKind: adapter.ErrLimit, LimitUntil: "2026-10-20T12:30:00Z", LimitModel: "opus",
	})
	got := completions()
	if len(got) != 1 || got[0].LimitModel != "opus" || got[0].LimitUntil != "2026-10-20T12:30:00Z" {
		t.Errorf("completions = %+v, want the limit's model and reset", got)
	}
}

// reviewerCaller is a caller that is not the foreman: its own label,
// scratch directory, checkout, note and token.
func reviewerCaller(scratch, checkout string) turnCaller {
	return turnCaller{
		label:      "reviewer",
		scratchDir: func() (string, error) { return scratch, nil },
		prepareCheckout: func(_ context.Context, dir string) (foreman.Checkout, error) {
			return foreman.Checkout{Path: checkout, Branch: "main", Commit: "c0ffee"}, nil
		},
		checkoutNote: func(prompt string, c foreman.Checkout) string {
			return prompt + "\nreviewer checkout: " + c.Path
		},
		token: "reviewer-token",
	}
}

// TestSessionTurnRunsForAnotherCaller runs a whole turn with the fake
// adapter for a caller other than the foreman: the worker runs in the
// caller's checkout with the caller's note in its prompt and the
// caller's token in its MCP config, the hook after the checkout sees
// the checkout, and a clean exit completes the job as done (§5.4) with
// the config gone (§12.2).
func TestSessionTurnRunsForAnotherCaller(t *testing.T) {
	t.Parallel()
	scratch, checkout := t.TempDir(), t.TempDir()
	script := writeWorkerScript(t, `cat > prompt
pwd > where
cp "$BRIGADA_FAKE_MCP_CONFIG" mcp.json
printf '%s' "$BRIGADA_FAKE_MCP_CONFIG" > mcp.path
`+fakeResultScript("reviewed"))
	r, completions := sessionTurnRun(t, script)

	c := reviewerCaller(scratch, checkout)
	var prepared, hooked string
	inner := c.prepareCheckout
	c.prepareCheckout = func(ctx context.Context, dir string) (foreman.Checkout, error) {
		prepared = dir
		return inner(ctx, dir)
	}
	c.afterCheckout = func(_ context.Context, co foreman.Checkout) { hooked = co.Path }
	r.runSessionTurn(context.Background(), c)

	got := completions()
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	if got[0].Error != "" {
		t.Fatalf("the turn failed: %s", got[0].Error)
	}
	var res WorkerResult
	if err := json.Unmarshal([]byte(got[0].Result), &res); err != nil {
		t.Fatalf("decode the result %q: %v", got[0].Result, err)
	}
	if res.Status != statusDone || res.Summary != "reviewed" {
		t.Errorf("result = %+v, want done with the turn's final message", res)
	}
	if prepared != scratch {
		t.Errorf("the checkout was prepared under %q, want the caller's scratch directory %q", prepared, scratch)
	}
	if hooked != checkout {
		t.Errorf("the hook after the checkout saw %q, want %q", hooked, checkout)
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(checkout, name))
		if err != nil {
			t.Fatalf("read what the worker left: %v", err)
		}
		return string(data)
	}
	if prompt := read("prompt"); !strings.Contains(prompt, "wake\nreviewer checkout: "+checkout) {
		t.Errorf("prompt = %q, want the caller's checkout note", prompt)
	}
	if where, _ := filepath.EvalSymlinks(strings.TrimSpace(read("where"))); where != mustEvalSymlinks(t, checkout) {
		t.Errorf("the worker ran in %q, want the caller's checkout %q", where, checkout)
	}
	if cfg := read("mcp.json"); !strings.Contains(cfg, "reviewer-token") {
		t.Errorf("the MCP config does not carry the caller's token: %s", cfg)
	}
	path := read("mcp.path")
	if !strings.HasPrefix(path, filepath.Join(r.cfg.StateDir, "mcp")+string(filepath.Separator)) {
		t.Errorf("the MCP config was at %q, want it under the runner's state", path)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the MCP config outlived the turn: %v", err)
	}
	if r.mcpConfig != "" {
		t.Errorf("mcpConfig = %q after the turn, want it cleared", r.mcpConfig)
	}
}

// mustEvalSymlinks resolves a path the test made (a temporary directory
// may sit behind a symlink).
func mustEvalSymlinks(t *testing.T, path string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", path, err)
	}
	return out
}

// TestSessionTurnNamesItsCaller covers the caller's label in the turn's
// error texts: every failure names the caller that ran the turn, and a
// checkout's infrastructure failure keeps its kind (issue #46).
func TestSessionTurnNamesItsCaller(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for _, tc := range []struct {
		name     string
		script   string
		adjust   func(c *turnCaller)
		want     string
		wantKind string
	}{
		{
			name:   "scratch directory",
			adjust: func(c *turnCaller) { c.scratchDir = func() (string, error) { return "", boom } },
			want:   "make the reviewer's scratch directory: boom",
		},
		{
			name: "checkout",
			adjust: func(c *turnCaller) {
				c.prepareCheckout = func(context.Context, string) (foreman.Checkout, error) { return foreman.Checkout{}, boom }
			},
			want: "prepare the reviewer checkout: boom",
		},
		{
			name: "checkout infrastructure",
			adjust: func(c *turnCaller) {
				c.prepareCheckout = func(context.Context, string) (foreman.Checkout, error) {
					return foreman.Checkout{}, &infraError{boom}
				}
			},
			want:     "prepare the reviewer checkout: boom",
			wantKind: engine.ErrorKindInfra,
		},
		{
			name:   "exit",
			script: "exit 3\n",
			want:   "reviewer CLI exited with exit status 3",
		},
		{
			name:     "spawn",
			script:   "missing",
			want:     "start the reviewer CLI: ",
			wantKind: engine.ErrorKindInfra,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := filepath.Join(t.TempDir(), "no-such-worker")
			if tc.script != "missing" {
				script = writeWorkerScript(t, tc.script)
			}
			r, completions := sessionTurnRun(t, script)
			c := reviewerCaller(t.TempDir(), t.TempDir())
			if tc.adjust != nil {
				tc.adjust(&c)
			}
			r.runSessionTurn(context.Background(), c)
			got := completions()
			if len(got) != 1 {
				t.Fatalf("completions = %+v, want one", got)
			}
			if !strings.HasPrefix(got[0].Error, tc.want) {
				t.Errorf("error = %q, want it to start %q", got[0].Error, tc.want)
			}
			if got[0].ErrorKind != tc.wantKind {
				t.Errorf("error kind = %q, want %q", got[0].ErrorKind, tc.wantKind)
			}
			if r.mcpConfig != "" {
				t.Errorf("mcpConfig = %q after the turn, want it cleared", r.mcpConfig)
			}
			if left, _ := filepath.Glob(filepath.Join(r.cfg.StateDir, "mcp", "*")); len(left) != 0 {
				t.Errorf("the failed turn left MCP configs: %v", left)
			}
		})
	}
}

// TestSessionTurnMCPConfigFailureNamesItsCaller covers a turn whose MCP
// config cannot be written (§12.2): the turn fails, naming its caller.
func TestSessionTurnMCPConfigFailureNamesItsCaller(t *testing.T) {
	t.Parallel()
	r, completions := sessionTurnRun(t, writeWorkerScript(t, fakeResultScript("never")))
	// A file where the state directory should be: nothing can be made
	// under it, for root as for anyone.
	state := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(state, nil, 0o644); err != nil {
		t.Fatalf("occupy the state directory: %v", err)
	}
	r.cfg.StateDir = state
	r.runSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()))
	got := completions()
	if len(got) != 1 || !strings.HasPrefix(got[0].Error, "write the reviewer's MCP config: ") {
		t.Fatalf("completions = %+v, want one naming the reviewer's MCP config", got)
	}
}

// TestForemanCallerIsTheForeman pins what the foreman supplies to the
// shared turn: its label, its scratch directory under the runner's
// state (§4), its checkout note and its lease-scoped token (§12.2).
func TestForemanCallerIsTheForeman(t *testing.T) {
	t.Parallel()
	r, _ := sessionTurnRun(t, "")
	r.grant.ProjectID = 7
	r.grant.ForemanToken = "foreman-token"
	c := r.foremanCaller()
	if c.label != "foreman" || c.token != "foreman-token" {
		t.Errorf("label, token = %q, %q, want the foreman's", c.label, c.token)
	}
	dir, err := c.scratchDir()
	if err != nil {
		t.Fatalf("scratch directory: %v", err)
	}
	if want := filepath.Join(r.cfg.StateDir, "foreman", "7"); dir != want {
		t.Errorf("scratch directory = %q, want %q", dir, want)
	}
	co := foreman.Checkout{Path: "/somewhere", Branch: "main", Commit: "c0ffee"}
	if got, want := c.checkoutNote("wake", co), foreman.WithCheckout("wake", co); got != want {
		t.Errorf("checkout note = %q, want foreman.WithCheckout's %q", got, want)
	}
	if c.afterCheckout == nil {
		t.Error("the foreman's caller has no hook after the checkout; want the landed-tasks report")
	}
}

// TestForemanTurnJobKind: a foreman turn's adapter job carries the
// foreman's kind.
func TestForemanTurnJobKind(t *testing.T) {
	t.Parallel()
	scratch, checkout := t.TempDir(), t.TempDir()
	script := writeWorkerScript(t, `printf '%s' "$BRIGADA_FAKE_JOB_KIND" > kind
`+fakeResultScript("done"))
	r, completions := sessionTurnRun(t, script)
	c := r.foremanCaller()
	c.scratchDir = func() (string, error) { return scratch, nil }
	c.prepareCheckout = func(_ context.Context, dir string) (foreman.Checkout, error) {
		return foreman.Checkout{Path: checkout, Branch: "main", Commit: "c0ffee"}, nil
	}
	c.afterCheckout = nil
	r.runSessionTurn(t.Context(), c)
	if got := completions(); len(got) != 1 || got[0].Error != "" {
		t.Fatalf("completions = %+v, want one clean completion", got)
	}
	data, err := os.ReadFile(filepath.Join(checkout, "kind"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "foreman" {
		t.Errorf("the foreman turn's job kind = %q, want foreman", got)
	}
}
