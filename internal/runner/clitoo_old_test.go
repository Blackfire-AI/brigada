package runner

import (
	"context"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
)

// TestSessionTurnUnknownToolsFlag: a foreman turn whose claude prints the
// captured unknown-flag line of Claude Code 2.1.350 (with only the flag's
// name replaced by --tools) and exits 1 fails with the clean text and kind
// cli_too_old; an exit 0 completes the turn.
func TestSessionTurnUnknownToolsFlag(t *testing.T) {
	t.Parallel()
	const line = `error: unknown option '--tools'`
	for _, exit := range []string{"1", "0"} {
		body := "cat > /dev/null\ncat >&2 <<'EOF'\n" + line + "\nEOF\n"
		if exit == "0" {
			body += `echo '{"type":"result","subtype":"success","session_id":"s1","result":"ok"}'` + "\n"
		}
		body += "exit " + exit + "\n"
		script := writeWorkerScript(t, body)
		t.Run("foreman exit="+exit, func(t *testing.T) {
			r, completions := sessionTurnRun(t, "")
			r.cfg.Agents[0].Adapter, r.cfg.Agents[0].Harness, r.cfg.Agents[0].Model = "claude", "claude", "sonnet"
			r.cfg.Adapters = []adapter.Adapter{&claude.Adapter{Binary: script}}
			r.grant.Agent, r.grant.AgentModel = "claude", "sonnet"
			c := reviewerCaller(t.TempDir(), t.TempDir())
			c.label = "foreman"
			r.runSessionTurn(context.Background(), c)
			kind, text := oneRefusal(t, completions())
			if exit == "1" && (kind != "cli_too_old" || text != line) {
				t.Errorf("completion = %q, %q; want cli_too_old and %q", kind, text, line)
			}
			if exit == "0" && (kind != "" || text != "") {
				t.Errorf("completion = %q, %q; want a clean finish", kind, text)
			}
		})
	}
}
