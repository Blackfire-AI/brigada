package claude

import (
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestUnknownToolsFlagOnStderr: the captured line of Claude Code 2.1.350
// for an unknown flag (/tmp/issue138-claude/out/badflag.txt), with only the
// flag's name replaced by --tools, is the too-old kind on stderr alone.
func TestUnknownToolsFlagOnStderr(t *testing.T) {
	a := &Adapter{}
	const line = `error: unknown option '--tools'`
	if ev, ok := a.ParseErrEvent([]byte(line)); !ok || ev.ErrorKind != adapter.ErrCLITooOld || ev.Text != line {
		t.Errorf("stderr %q = %+v, %v; want cli_too_old and the line", line, ev, ok)
	}
	for _, other := range []string{
		`error: unknown option '--no-such-flag'`,
		`error: unknown option '--tools-x'`,
		`error: unknown option "--tools"`,
	} {
		if ev, ok := a.ParseErrEvent([]byte(other)); ok {
			t.Errorf("stderr %q = %+v, want no event", other, ev)
		}
	}
	if ev, ok := a.ParseEvent([]byte(line)); ok {
		t.Errorf("stdout %q = %+v, want no event", line, ev)
	}
	verdict := `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"error: unknown option '--tools'"}`
	for _, parse := range []func([]byte) (adapter.Event, bool){a.ParseEvent, a.ParseErrEvent} {
		if ev, ok := parse([]byte(verdict)); !ok || ev.ErrorKind == adapter.ErrCLITooOld {
			t.Errorf("error result = %+v, %v; want no cli_too_old", ev, ok)
		}
	}
}
