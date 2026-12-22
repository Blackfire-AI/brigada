package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// refusingAdapter is the fake adapter refusing before its CLI starts: in
// Command, or in MergeHarnessEnv.
type refusingAdapter struct {
	*fake.Adapter
	command, merge error
}

func (a *refusingAdapter) Command(job adapter.Job, workdir, resume string) (*exec.Cmd, error) {
	if a.command != nil {
		return nil, a.command
	}
	return a.Adapter.Command(job, workdir, resume)
}

func (a *refusingAdapter) MergeHarnessEnv(_ adapter.Job, env, _ []string) ([]string, error) {
	return env, a.merge
}

// longSettingText is longer than any cut on the way to the user.
var longSettingText = "not valid JSON at byte 12: " + strings.Repeat("a long explanation ", 30) + "and its end"

// refusedPlaces are the jobs that start an adapter's command, each run by
// hand to its one completion, and how the text of a failed start begins.
var refusedPlaces = []struct {
	name, start string
	run         func(t *testing.T, ad adapter.Adapter) (kind, text string)
}{
	{"work", "start the worker: ", refusedJob(engine.KindWork)},
	{"fix", "start the worker: ", refusedJob(engine.KindFix)},
	{"review", "start the reviewer: ", refusedJob(engine.KindReview)},
	{"plan review", "start the reviewer: ", refusedJob(engine.KindPlanReview)},
	{"foreman turn", "start the foreman CLI: ", func(t *testing.T, ad adapter.Adapter) (string, string) {
		r, completions := sessionTurnRun(t, "")
		r.cfg.Adapters = []adapter.Adapter{ad}
		c := reviewerCaller(t.TempDir(), t.TempDir())
		c.label = "foreman"
		r.runSessionTurn(context.Background(), c)
		return oneRefusal(t, completions())
	}},
}

func refusedJob(kind engine.Kind) func(*testing.T, adapter.Adapter) (string, string) {
	return func(t *testing.T, ad adapter.Adapter) (string, string) {
		r, completions := sessionTurnRun(t, "")
		r.cfg.Adapters = []adapter.Adapter{ad}
		r.grant.Kind, r.grant.Mode = string(kind), string(engine.ModeFresh)
		r.runJob(context.Background(), &workspace{dir: t.TempDir()}, make(chan struct{}))
		return oneRefusal(t, completions())
	}
}

func oneRefusal(t *testing.T, got []sessionTurnCompletion) (kind, text string) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	return got[0].ErrorKind, got[0].Error
}

// TestRefusedSettingHasItsOwnKind: an adapter's SettingError, from Command
// or MergeHarnessEnv and wrapped or not, ends every job with the kind
// setting and the text whole; an untyped error stays infra.
func TestRefusedSettingHasItsOwnKind(t *testing.T) {
	t.Parallel()
	typed := &adapter.SettingError{Var: "FAKE_CONFIG", Text: longSettingText}
	wantText := "unusable setting FAKE_CONFIG: " + longSettingText
	plain := errors.New("no config directory")
	for _, p := range refusedPlaces {
		for _, tc := range []struct {
			name       string
			ad         refusingAdapter
			kind, text string
		}{
			{"Command", refusingAdapter{command: typed}, "setting", wantText},
			{"Command, wrapped", refusingAdapter{command: fmt.Errorf("fake: %w", typed)}, "setting", wantText},
			{"MergeHarnessEnv", refusingAdapter{merge: typed}, "setting", wantText},
			{"Command, untyped", refusingAdapter{command: plain}, "infra", p.start + plain.Error()},
			{"MergeHarnessEnv, untyped", refusingAdapter{merge: plain}, "infra", p.start + plain.Error()},
		} {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				script, started := startedScript(t)
				tc.ad.Adapter = &fake.Adapter{Script: script}
				kind, text := p.run(t, &tc.ad)
				if kind != tc.kind || text != tc.text {
					t.Errorf("completion = %q, %q\nwant %q, %q", kind, text, tc.kind, tc.text)
				}
				if started() {
					t.Error("the CLI ran")
				}
			})
		}
	}
}

// TestRunnerWorkGoesOnAfterARefusedSetting runs the whole way: the agent
// whose adapter refuses the setting is broken at once, and the task ends
// on the other agent.
func TestRunnerWorkGoesOnAfterARefusedSetting(t *testing.T) {
	e := newTestEnv(t, engine.Config{})
	remote := newRemote(t)
	e.seedProject(remote)
	p := e.startRunner(writeWorkerScript(t, fakeResultScript("{\"status\":\"done\",\"summary\":\"did it\"}")),
		100*time.Millisecond, func(cfg *Config) {
			good := cfg.Adapters[0].(*fake.Adapter)
			first := cfg.Agents[0]
			refusing, other := first, first
			refusing.Model = "vendor/refusing"
			other.Model = "other"
			cfg.Agents = []api.Agent{refusing, other}
			cfg.Adapters = []adapter.Adapter{
				&refusingAdapter{Adapter: good, command: &adapter.SettingError{Var: "FAKE_CONFIG", Text: "not valid JSON"}}, good}
		})
	defer p.stop(t)
	e.waitUntil("the agents to register", func() bool { return e.int64Of("SELECT COUNT(*) FROM agents") == 2 })
	refusing := e.int64Of("SELECT id FROM agents WHERE model = 'vendor/refusing'")
	task := e.seedTask(remote, "true")
	res, err := e.eng.Submit(e.ctx, engine.SubmitParams{Key: fmt.Sprintf("task:%d", task), ProjectID: e.project, TaskID: task,
		Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "do it", RequireAgent: refusing})
	if err != nil {
		t.Fatal(err)
	}
	e.waitUntil("the retry to end", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'done'") == 1
	})
	if got := e.strOf("SELECT error_kind FROM jobs WHERE id = ?", res.JobID); got != "setting" {
		t.Errorf("error kind = %q, want setting", got)
	}
	if got := e.strOf("SELECT a.model FROM jobs j JOIN agents a ON a.id = j.agent_id WHERE j.kind = 'work' AND j.status = 'done'"); got != "other" {
		t.Errorf("the work ended on %q, want other", got)
	}
	want := "broken: unusable setting FAKE_CONFIG: not valid JSON; fix it, then `brigada agents reset fake/vendor/refusing`"
	if got := e.strOf("SELECT health || ': ' || health_reason FROM agents WHERE id = ?", refusing); got != want {
		t.Errorf("agent = %q\nwant    %q", got, want)
	}
}
