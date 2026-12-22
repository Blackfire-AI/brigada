package opencode

import (
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// colouredError is how 1.19.6 begins its error lines on stderr.
const colouredError = "\x1b[91m\x1b[1mError: \x1b[0m"

// TestRefusedSessionIsAResumeFailure: the texts the real CLIs write for a
// session id they refuse, byte for byte.
func TestRefusedSessionIsAResumeFailure(t *testing.T) {
	a := &Adapter{}
	for _, line := range []string{
		colouredError + "Session not found",
		colouredError + "Session not found: ses_d7e4dafbaffeVFJDtcTMhAzzzz",
		colouredError + "Invalid session ID: unknown error",
		`InvalidRequestError: Expected a string starting with "ses"`,
	} {
		ev, ok := a.ParseErrEvent([]byte(line))
		if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != adapter.ErrResumeFailed || ev.Text != ansiRe.ReplaceAllString(line, "") {
			t.Errorf("stderr %q = %+v, %v; want a resume failure with the clean line", line, ev, ok)
		}
	}
	line := `{"type":"error","timestamp":1797471929395,"sessionID":"","error":{"type":"unknown","message":"Expected a string starting with \"ses\"\n  at [\"sessionID\"]"}}`
	if ev, ok := a.ParseEvent([]byte(line)); !ok || ev.Kind != adapter.EvError || ev.ErrorKind != adapter.ErrResumeFailed {
		t.Errorf("stdout %q = %+v, %v; want a resume failure", line, ev, ok)
	}
}

// TestLooseSessionTextIsNoResumeFailure: prose and errors that only look
// like a refused session.
func TestLooseSessionTextIsNoResumeFailure(t *testing.T) {
	a := &Adapter{}
	for _, line := range []string{
		"tool said: Error: Session not found",
		"Error: Session not found in the cache",
		colouredError + "Session not found: ses_abc and more",
		colouredError + "Session not found: abc",
		colouredError + "Session not found: ses_",
		`{"type":"error","error":{"type":"unknown","message":"session not found"}}`,
		`{"type":"error","error":{"type":"unknown","message":"Session not found: ses_gone"}}`,
		`{"type":"error","error":{"type":"unknown","message":"Expected a string starting with \"ses\""}}`,
		`{"type":"error","error":{"type":"unknown","message":"bad value\n  at [\"sessionID\"]"}}`,
		`{"type":"error","error":{"type":"unknown","message":"provider: unknown item ses_0123456789"}}`,
	} {
		if ev, ok := a.ParseErrEvent([]byte(line)); ok && ev.ErrorKind == adapter.ErrResumeFailed {
			t.Errorf("%q = %+v; want no resume failure", line, ev)
		}
	}
}
