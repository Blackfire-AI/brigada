package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
)

// claudeStream is the fake adapter's process read by claude's parser.
type claudeStream struct{ *fake.Adapter }

func (claudeStream) ParseEvent(line []byte) (adapter.Event, bool) {
	return (&claude.Adapter{}).ParseEvent(line)
}

// TestOutageTextIsInfraOnlyBeforeOutput: a foreman turn that fails on a
// vendor's outage text before saying anything ends with the kind infra,
// which the engine waits out; after output it is an ordinary failure.
func TestOutageTextIsInfraOnlyBeforeOutput(t *testing.T) {
	t.Parallel()
	const verdict = `echo '{"type":"result","subtype":"success","is_error":true,"result":"API Error: 500 Internal server error"}'` + "\n"
	const said = `echo '{"type":"assistant","message":{"content":[{"type":"text","text":"looking"}]}}'` + "\n"
	for _, tc := range []struct{ name, script, kind string }{
		{"before output", verdict, "infra"},
		{"after output", said + verdict, "other"},
		{"at capacity", strings.Replace(verdict, "500 Internal server error", "Repeated 529 Overloaded errors", 1), "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := writeWorkerScript(t, tc.script)
			r, completions := sessionTurnRun(t, script)
			r.cfg.Adapters = []adapter.Adapter{claudeStream{&fake.Adapter{Script: script}}}
			c := reviewerCaller(t.TempDir(), t.TempDir())
			c.label = "foreman"
			r.runSessionTurn(context.Background(), c)
			got := completions()
			if len(got) != 1 || got[0].ErrorKind != tc.kind {
				t.Fatalf("completions = %+v, want one of kind %s", got, tc.kind)
			}
			// Only a limit carries the time the foreman is held until.
			if held := got[0].LimitUntil != ""; held != (tc.kind == "limit") {
				t.Errorf("completion = %+v", got[0])
			}
		})
	}
}
