package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/api"
)

// TestAgentForSelectsTheNamedAgent covers the wiring (§5.1, §8): the
// grant names the agent the lease picked, and the runner hands that
// agent's adapter and model to the job — never the job's own harness
// constraint, and never a fallback to the first agent. Two agents may
// share an adapter name (two scripted fakes); they pair with that
// name's adapters in advertisement order.
func TestAgentForSelectsTheNamedAgent(t *testing.T) {
	cfg := Config{
		Agents: []api.Agent{
			{Adapter: "fake", Harness: "fake", Model: "fake-1"},
			{Adapter: "claude", Harness: "claude", Model: "sonnet"},
		},
		Adapters: []adapter.Adapter{&fake.Adapter{}, &claude.Adapter{}},
	}
	ad, model, err := cfg.agentFor(&api.JobGrant{Agent: "claude"})
	if err != nil {
		t.Fatalf("agentFor(claude): %v", err)
	}
	if ad == nil || ad.Name() != "claude" || model != "sonnet" {
		t.Errorf("agentFor(claude) = %v/%s, want claude/sonnet", ad, model)
	}
	// The named agent decides even when the job's own harness
	// constraint says another: the constraint placed the job, the
	// agent names the worker.
	ad, model, err = cfg.agentFor(&api.JobGrant{Harness: "claude", Agent: "fake"})
	if err != nil {
		t.Fatalf("agentFor(fake): %v", err)
	}
	if ad == nil || ad.Name() != "fake" || model != "fake-1" {
		t.Errorf("agentFor(fake) = %v/%s, want fake/fake-1", ad, model)
	}
	// Two agents of one adapter name pair with that name's adapters in
	// order, so each scripted fake drives its own script.
	two := Config{
		Agents: []api.Agent{
			{Adapter: "fake", Harness: "fakea", Model: "fake-1", Family: "fama"},
			{Adapter: "fake", Harness: "fakeb", Model: "fake-2", Family: "famb"},
		},
		Adapters: []adapter.Adapter{&fake.Adapter{Script: "one"}, &fake.Adapter{Script: "two"}},
	}
	for _, h := range []string{"fakea", "fakeb"} {
		if _, _, err := two.agentFor(&api.JobGrant{Agent: h}); err != nil {
			t.Errorf("agentFor(%s): %v", h, err)
		}
	}
}

func TestAgentForOpenCode(t *testing.T) {
	opencodeAdapter := &opencode.Adapter{}
	cfg := Config{
		Agents: []api.Agent{
			{Adapter: "fake", Harness: "fake", Model: "fake-1"},
			{Adapter: "opencode", Harness: "opencode", Model: "provider/model", Family: "opencode"},
		},
		Adapters: []adapter.Adapter{&fake.Adapter{}, opencodeAdapter},
	}
	ad, model, err := cfg.agentFor(&api.JobGrant{Agent: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	if ad != opencodeAdapter || model != "provider/model" {
		t.Errorf("agentFor(opencode) = %v/%s, want the advertised adapter/provider/model", ad, model)
	}
	if got := cfg.harnessesOffered(); len(got) != 2 || got[0] != "fake" || got[1] != "opencode" {
		t.Errorf("offered harnesses = %v, want fake and opencode", got)
	}
}

// OpenCode may fail before step_start. Its error envelope still carries
// the session id; recording it must retain both the failure and resume id.
func TestOpenCodeErrorSessionWriteBack(t *testing.T) {
	for _, stderr := range []bool{false, true} {
		r := &jobRun{cfg: &Config{Clock: realClock()}}
		r.recordEvent(&opencode.Adapter{}, []byte(`{"type":"error","sessionID":"ses_early","error":{"name":"APIError","data":{"message":"quota exhausted","statusCode":429}}}`), stderr)
		if r.sessionID != "ses_early" {
			t.Errorf("stderr %v: session id = %q, want ses_early", stderr, r.sessionID)
		}
		failure := r.cliError
		if stderr {
			failure = r.stderrError
		}
		if failure == nil || failure.ErrorKind != adapter.ErrLimit {
			t.Errorf("stderr %v: failure = %+v, want limit", stderr, failure)
		}
		if !r.lastProgress.IsZero() || r.toolInFlight != 0 {
			t.Errorf("an error counted as progress: %+v", r)
		}
	}
}

// TestAgentForRefusesTheUnnamed covers the failure (§5.1, §8): a grant
// naming an agent the runner does not offer — or naming none — is an
// error naming what the runner does offer, the message a job the
// runner cannot run rightly fails with.
func TestAgentForRefusesTheUnnamed(t *testing.T) {
	cfg := Config{
		Agents: []api.Agent{
			{Adapter: "fake", Harness: "fake", Model: "fake-1"},
		},
		Adapters: []adapter.Adapter{&fake.Adapter{}},
	}
	_, _, err := cfg.agentFor(&api.JobGrant{Agent: "claude"})
	if err == nil || !strings.Contains(err.Error(), `agent "claude", which this runner does not offer (offered: fake)`) {
		t.Errorf("agentFor(claude) error = %v, want it to name the miss and the offer", err)
	}
	_, _, err = cfg.agentFor(&api.JobGrant{})
	if err == nil || !strings.Contains(err.Error(), "the lease named no agent") {
		t.Errorf("agentFor(none) error = %v, want it to name the empty pick", err)
	}
}

// TestRunnerStateDirLock covers the one-process rule (§5.1): a second
// Run on the same state directory fails fast with the holder named,
// and the lock dies with the process, so a stopped runner's state
// directory takes a new one.
func TestRunnerStateDirLock(t *testing.T) {
	dir := t.TempDir()
	first := Config{
		Socket: "nonexistent.sock", Token: "t", StateDir: dir,
		Agents:    []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1"}},
		Adapters:  []adapter.Adapter{&fake.Adapter{}},
		LeaseWait: 50 * time.Millisecond,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// The lock file exists before the lock on it is held, so only Ready says
	// the first runner holds the state directory.
	ready := make(chan struct{})
	first.Ready = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, first) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the first runner stopped before it took its lock: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the first runner never took its lock")
	}
	// A second runner that wrongly starts retries its missing socket until
	// its context ends.
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSecond()
	if err := Run(secondCtx, Config{
		Socket: "nonexistent.sock", Token: "t", StateDir: dir,
		Agents:   []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1"}},
		Adapters: []adapter.Adapter{&fake.Adapter{}},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}); err == nil || !strings.Contains(err.Error(), "another runner") || !strings.Contains(err.Error(), "refusing to start") {
		t.Fatalf("the second Run on one state dir = %v, want it to refuse naming another runner", err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the first Run stopped with %v, want the cancellation", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the first Run did not stop on cancellation")
	}
	// The lock went with it: the state directory takes a new runner.
	unlock, err := lockStateDir(dir)
	if err != nil {
		t.Fatalf("lock the freed state dir: %v", err)
	}
	unlock()
}
