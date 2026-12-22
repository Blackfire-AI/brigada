package runner

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The held-prompt tests run the engine and the runner together, on the
// engine's fake clock, with a fake CLI that takes its prompt as an
// argument and is registered as opencode: a foreman turn that is too big
// to start stops at once and stays stopped.

const argPromptWorker = `
echo '{"type":"system_init","session_id":"held-sess-1"}'
echo '{"type":"result","text":"read it all"}'
`

// newArgPromptEnv is a testEnv on clk with a project and a running
// runner whose one agent is opencode/oc-1, played by the fake adapter
// with the prompt as an argument.
func newArgPromptEnv(t *testing.T, clk *manualClock, before func(e *testEnv)) (*testEnv, string) {
	t.Helper()
	onlyWithArgLimit(t)
	e := newTestEnv(t, engine.Config{Now: clk.Now})
	remote := newRemote(t)
	e.seedProject(remote)
	e.setForeman("opencode", "oc-1")
	if before != nil {
		before(e)
	}
	script := writeWorkerScript(t, argPromptWorker)
	p := e.startRunner(script, 100*time.Millisecond, func(c *Config) {
		c.Agents = []api.Agent{{Adapter: "fake", Harness: "opencode", Model: "oc-1", Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
		c.Adapters = []adapter.Adapter{&fake.Adapter{Script: script, PromptArg: true}}
	})
	t.Cleanup(func() { p.stop(t) })
	e.waitUntil("the runner's agent to register", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM agents WHERE harness = 'opencode'") == 1
	})
	return e, remote
}

// needs reads the needs-you entries of one kind.
func (e *testEnv) needs(kind string) []engine.NeedsYouItem {
	e.t.Helper()
	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []engine.NeedsYouItem
	for _, it := range st.NeedsYou {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func (e *testEnv) sweepLater(clk *manualClock) {
	e.t.Helper()
	clk.Advance(time.Hour)
	if _, err := e.eng.Sweep(e.ctx); err != nil {
		e.t.Fatalf("sweep: %v", err)
	}
}

func ended(j *engine.JobInfo) bool {
	return j.Status == "done" || j.Status == "failed" || j.Status == "stalled"
}

// TestForemanTurnTooBigStopsAtOnce: a foreman turn over the limit raises
// one entry with the text and is not retried, not by its own end, not by
// a sweep and not by another message of the user's.
func TestForemanTurnTooBigStopsAtOnce(t *testing.T) {
	t.Parallel()
	clk := newManualClock()
	// The first message's turn is queued and carries it alone; the nine
	// that arrive behind it make the next prompt's bounded inbox 48 KB,
	// which with the 100 KB of instructions is over 140 KB.
	const behind = 9
	ask := func(e *testEnv, i int, size int) {
		e.t.Helper()
		if _, err := e.eng.AskForeman(e.ctx, "", fmt.Sprintf("message %d %s", i, strings.Repeat("x", size)), "test"); err != nil {
			e.t.Fatalf("ask: %v", err)
		}
	}
	e, _ := newArgPromptEnv(t, clk, func(e *testEnv) {
		if err := e.update(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO role_instructions (project_id, role, text, source, updated_at)
				VALUES (?, 'foreman', ?, 'local', ?)`, e.project, strings.Repeat("i", 100000), e2eSeedTS)
			return err
		}); err != nil {
			e.t.Fatalf("set the foreman's instructions: %v", err)
		}
		for i := 0; i <= behind; i++ {
			ask(e, i, 16000)
		}
	})
	e.waitUntil("the second turn to be refused", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'foreman' AND error_kind = 'prompt_too_big'") > 0
	})
	check := func(when string, pending int64) {
		t.Helper()
		if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'foreman'"); n != 2 {
			t.Errorf("%s: foreman turns = %d, want the done one and the refused one", when, n)
		}
		if n := e.int64Of("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending' AND attempts = 0"); n != pending {
			t.Errorf("%s: pending rows with no attempt counted = %d, want %d", when, n, pending)
		}
		got := e.needs("foreman")
		if len(got) != 1 {
			t.Fatalf("%s: needs-you = %+v, want one entry", when, got)
		}
		for _, want := range []string{"the prompt is too big for opencode (model oc-1)", "this system allows 131,072"} {
			if !strings.Contains(got[0].Reason, want) {
				t.Errorf("%s: the entry's reason lacks %q: %s", when, want, got[0].Reason)
			}
		}
	}
	check("after the refusal", behind)
	e.sweepLater(clk)
	check("after a sweep", behind)
	ask(e, behind+1, 10)
	check("after a message", behind+1)
	e.sweepLater(clk)
	check("after another sweep", behind+1)
}
