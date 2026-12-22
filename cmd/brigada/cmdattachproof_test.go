package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachReportsTheChatsProof: the release carries the proof of the CLI
// that ran last, whatever its exit, through the real adapters on a stand-in
// CLI; after a rejected resume it is the fresh chat's. A new
// opencode chat is none here, for the list shows only an older session.
func TestAttachReportsTheChatsProof(t *testing.T) {
	for _, tc := range []struct {
		name, harness, version, resume string
		refused                        bool
		want                           adapter.ChatProof
	}{
		{"claude new", "claude", "", "", false, adapter.ProofBridge},
		{"claude resumed", "claude", "", "ses_1", false, adapter.ProofBridge},
		{"claude refused", "claude", "", "ses_1", true, adapter.ProofBridge},
		{"opencode 1.x new", "opencode", "1.19.6", "", false, adapter.ProofNone},
		{"opencode 1.x resumed", "opencode", "1.19.6", "ses_1", false, adapter.ProofTool},
		{"opencode 1.x refused", "opencode", "1.19.6", "ses_1", true, adapter.ProofNone},
		{"opencode 2.x new", "opencode", "2.4.2", "", false, adapter.ProofNone},
		{"opencode 2.x resumed", "opencode", "2.4.2", "ses_1", false, adapter.ProofQuick},
		{"opencode 2.x refused", "opencode", "2.4.2", "ses_1", true, adapter.ProofNone},
	} {
		for _, exit := range []string{"0", "1"} {
			t.Run(tc.name+" exit "+exit, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("OPENCODE_CONFIG", "")
				t.Setenv("OPENCODE_CONFIG_CONTENT", "")
				refusal := ""
				if tc.refused {
					refusal = `case " $* " in
*" --resume "*) echo 'No conversation found with session ID: ses_1' >&2; exit 1 ;;
*" -s "*) echo 'InvalidRequestError: Expected a string starting with "ses"' >&2; exit 1 ;;
esac
`
				}
				script := t.TempDir() + "/cli"
				if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+
					`case " $* " in
*" --version "*) echo `+tc.version+`; exit 0 ;;
*" session list "*) printf '[{"id":"ses_2","directory":"%s","updated":1}]' "$PWD"; exit 0 ;;
esac
`+refusal+"exit "+exit+"\n")); err != nil {
					t.Fatal(err)
				}
				orig := adapterForAttach
				adapterForAttach = func(harness string) (adapter.Adapter, bool) {
					if harness == "claude" {
						return &claude.Adapter{Binary: script}, true
					}
					return &opencode.Adapter{Binary: script}, true
				}
				t.Cleanup(func() { adapterForAttach = orig })
				var ends []engine.ChatEnd
				dir := t.TempDir()
				errOut := &syncBuffer{}
				runAttachSession(context.Background(), attachSession{
					harness: tc.harness, sessionID: tc.resume, holdID: 7, token: "t",
					banner:  func(string) string { return "attached" },
					prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
					beat:    func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
					release: func(_ context.Context, _ int64, _ string, end engine.ChatEnd) (engine.Released, error) {
						ends = append(ends, end)
						return engine.Released{Answer: engine.AnsOK}, nil
					},
					releaseUnstarted: func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
				}, &runtime{stateDir: t.TempDir()}, &syncBuffer{}, errOut)
				if len(ends) != 1 || ends[0].Proof != tc.want || ends[0].Failed != (exit == "1") {
					t.Errorf("releases %+v, want one with proof %q; stderr %q", ends, tc.want, errOut.String())
				}
			})
		}
	}
}

// TestAttachSaysWhatAChatWithoutAnErrorKept: the line never says an error,
// claims that nothing was done only where that is known, and is left out
// when the chat kept only the very session it resumed.
func TestAttachSaysWhatAChatWithoutAnErrorKept(t *testing.T) {
	const (
		quick = time.Second
		long  = 10 * time.Second
		one   = ": the waiting message or event is kept, and the foreman may now handle it in a turn of its own"
		two   = ": the 2 waiting messages and events are kept, and the foreman may now handle them in a turn of its own"
		stays = "; its session stays as it was"
	)
	const (
		head    = "brigada: the claude chat ended"
		nothing = head + " before the foreman did anything in it"
		unknown = head + ", and it isn't known whether the foreman read the messages"
	)
	for _, tc := range []struct {
		name     string
		ran      time.Duration
		returned int64
		kept     bool
		released string
		want     string
	}{
		{"a kept, one row", quick, 1, true, "new", nothing + one + stays + "\n"},
		{"a kept, two rows", long, 2, true, "new", nothing + two + stays + "\n"},
		{"a quick, one row", long - time.Millisecond, 1, false, "new", nothing + one + "\n"},
		{"a quick, two rows", quick, 2, false, "new", nothing + two + "\n"},
		{"a kept, no rows", quick, 0, true, "new", nothing + stays + "\n"},
		{"a kept, the resumed session, rows", quick, 2, true, "resumed", nothing + two + stays + "\n"},
		{"b one row", long, 1, false, "new", unknown + one + "\n"},
		{"b two rows", long, 2, false, "resumed", unknown + two + "\n"},
		{"c", quick, 0, true, "resumed", ""},
		{"d", quick, 0, false, "new", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			releaseAttach(context.Background(), attachSession{harness: "claude", sessionID: "resumed", holdID: 7,
				release: func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error) {
					return engine.Released{Answer: engine.AnsOK, Returned: tc.returned, SessionKept: tc.kept}, nil
				}}, tc.released, engine.ChatEnd{Ran: tc.ran}, nil, &stderr)
			if stderr.String() != tc.want {
				t.Errorf("stderr = %q, want %q", stderr.String(), tc.want)
			}
		})
	}
}
