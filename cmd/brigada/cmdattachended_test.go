package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// runEndedSession runs runAttachSession against a stand-in CLI whose body
// depends on whether it resumes, with no engine, and returns the exit code
// and what the release was told.
func runEndedSession(t *testing.T, sessionID string, body func(resume string) string) (int, []engine.ChatEnd) {
	t.Helper()
	var ends []engine.ChatEnd
	offerAttachSizeAdapter(t, t.TempDir()+"/cli", "", func(script, _, _, resume string) (*exec.Cmd, error) {
		if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+body(resume)+"\n")); err != nil {
			return nil, err
		}
		return exec.Command(script), nil
	})
	dir := t.TempDir()
	out, errOut := &syncBuffer{}, &syncBuffer{}
	code := runAttachSession(context.Background(), attachSession{
		harness: "fake", sessionID: sessionID, holdID: 7, token: "t",
		banner:  func(string) string { return "attached" },
		prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
		beat:    func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
		release: func(_ context.Context, _ int64, _ string, end engine.ChatEnd) (engine.Released, error) {
			ends = append(ends, end)
			return engine.Released{Answer: engine.AnsOK}, nil
		},
		releaseUnstarted: func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
	}, &runtime{stateDir: t.TempDir()}, out, errOut)
	return code, ends
}

// TestAttachReportsHowTheCLIEnded: an error is reported as failed; exit 0,
// death by a signal and the exits 130 and 143 are not.
func TestAttachReportsHowTheCLIEnded(t *testing.T) {
	for _, tc := range []struct {
		body   string
		code   int
		failed bool
	}{
		{"exit 7", 7, true},
		{"exit 1", 1, true},
		{"exit 0", 0, false},
		{"kill -TERM $$", 0, false},
		{"kill -KILL $$", 0, false},
		{"exit 130", 130, false},
		{"exit 143", 143, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			code, ends := runEndedSession(t, "", func(string) string { return tc.body })
			if code != tc.code || len(ends) != 1 || ends[0].Failed != tc.failed {
				t.Errorf("exit %d, releases %+v; want exit %d, one release failed %t", code, ends, tc.code, tc.failed)
			}
		})
	}
}

// TestAttachTimesTheCLIThatRanLast: after a rejected resume the time
// reported is the fresh CLI's alone.
func TestAttachTimesTheCLIThatRanLast(t *testing.T) {
	const slept = time.Second
	start := time.Now()
	code, ends := runEndedSession(t, "stale", func(resume string) string {
		if resume != "" {
			return "sleep " + strconv.Itoa(int(slept/time.Second)) + "\necho 'No conversation found with session ID: stale' >&2\nexit 1"
		}
		return "exit 7"
	})
	total := time.Since(start)
	if code != 7 || len(ends) != 1 || !ends[0].Failed {
		t.Fatalf("exit %d, releases %+v; want exit 7 and one failed release", code, ends)
	}
	if ran := ends[0].Ran; ran <= 0 || ran > total-slept {
		t.Errorf("ran %s of %s in all, want the fresh CLI's time alone", ran, total)
	}
}

// TestReleaseAttachSaysWhatWasKept: the line comes from the engine's answer
// alone, and an answer without the new fields prints nothing.
func TestReleaseAttachSaysWhatWasKept(t *testing.T) {
	const (
		head = "brigada: the claude chat ended with an error"
		turn = ", and the foreman may now handle "
	)
	for _, tc := range []struct {
		name     string
		returned int64
		kept     bool
		want     string
	}{
		{"kept, two rows", 2, true, head + " before the foreman did anything in it: the 2 waiting messages and events are kept" + turn + "them in a turn of its own; its session stays as it was\n"},
		{"kept, one row", 1, true, head + " before the foreman did anything in it: the waiting message or event is kept" + turn + "it in a turn of its own; its session stays as it was\n"},
		{"kept, no rows", 0, true, head + " before the foreman did anything in it; its session stays as it was\n"},
		{"two rows", 2, false, head + ": the 2 waiting messages and events are kept" + turn + "them in a turn of its own\n"},
		{"one row", 1, false, head + ": the waiting message or event is kept" + turn + "it in a turn of its own\n"},
		{"nothing, or an older engine", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			releaseAttach(context.Background(), attachSession{harness: "claude", holdID: 7,
				release: func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error) {
					return engine.Released{Answer: engine.AnsOK, Returned: tc.returned, SessionKept: tc.kept}, nil
				}}, "chat", engine.ChatEnd{Failed: true}, nil, &stderr)
			if stderr.String() != tc.want {
				t.Errorf("stderr = %q, want %q", stderr.String(), tc.want)
			}
		})
	}
}

// unnamedAdapter is a CLI that keeps its own session ids and cannot name
// the chat's.
type unnamedAdapter struct{ *attachSizeAdapter }

func (unnamedAdapter) WritebackSessionID(context.Context, string, string, time.Time, []string) (string, error) {
	return "", errors.New("no list")
}

// TestAttachUnnamedSessionWarningAndKeptSession: the warning that the
// release writes the minted id is not printed beside a kept session.
func TestAttachUnnamedSessionWarningAndKeptSession(t *testing.T) {
	for _, kept := range []bool{false, true} {
		dir := t.TempDir()
		script := dir + "/cli"
		if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\nexit 7\n")); err != nil {
			t.Fatal(err)
		}
		orig := adapterForAttach
		adapterForAttach = func(string) (adapter.Adapter, bool) {
			return unnamedAdapter{&attachSizeAdapter{attach: func(adapter.Job, string, string, string) (*exec.Cmd, error) {
				return exec.Command(script), nil
			}}}, true
		}
		t.Cleanup(func() { adapterForAttach = orig })
		errOut := &syncBuffer{}
		runAttachSession(context.Background(), attachSession{
			harness: "fake", holdID: 7, token: "t",
			banner:  func(string) string { return "attached" },
			prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
			beat:    func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
			release: func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error) {
				return engine.Released{Answer: engine.AnsOK, SessionKept: kept}, nil
			},
		}, &runtime{stateDir: t.TempDir()}, io.Discard, errOut)
		if got := strings.Contains(errOut.String(), "the release writes the minted id"); got == kept {
			t.Errorf("kept %t: stderr = %q", kept, errOut.String())
		}
	}
}
