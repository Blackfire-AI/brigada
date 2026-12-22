package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachStartsFreshWhenOpencodeRefusesTheSession: the chat starts
// again without -s, and the release gets the new chat's id. No engine:
// the hold's calls are stand-ins.
func TestAttachStartsFreshWhenOpencodeRefusesTheSession(t *testing.T) {
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const stored = "5f0c2a4e-9d3b-4c61-8a57-2b1e6f7d9c10"
	const coloured = "\x1b[91m\x1b[1mError: \x1b[0m"
	for _, tc := range []struct{ name, version, refusal string }{
		{"1.19.6 unknown id", "1.19.6", coloured + "Session not found: ses_d7e4dafbaffeVFJDtcTMhAzzzz\n"},
		{"1.19.6 UUID", "1.19.6", coloured + "Invalid session ID: unknown error\n"},
		{"2.4.2 UUID", "opencode v2.4.2", "var a=1;function b(){return a}\n" +
			`InvalidRequestError: Expected a string starting with "ses"` + "\n" + `  at ["sessionID"]` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			refusal, starts := filepath.Join(dir, "refusal"), filepath.Join(dir, "starts")
			if err := os.WriteFile(refusal, []byte(tc.refusal), 0o600); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(dir, "cli")
			body := "#!/bin/sh\ncase \"$*\" in\n--version) echo '" + tc.version + "'; exit 0 ;;\n" +
				"*'session list --format json'*) printf '[{\"id\":\"ses_new\",\"directory\":\"%s\",\"created\":9999999999998,\"updated\":9999999999999}]' \"$(pwd -P)\"; exit 0 ;;\nesac\n" +
				"echo \" $* \" | tr '\\n' ' ' >> '" + starts + "'\necho >> '" + starts + "'\n" +
				"case \" $* \" in\n*' -s '*) cat '" + refusal + "' >&2; exit 1 ;;\nesac\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			orig := adapterForAttach
			adapterForAttach = func(string) (adapter.Adapter, bool) { return &opencode.Adapter{Binary: script}, true }
			t.Cleanup(func() { adapterForAttach = orig })
			var none engine.Answer
			ok := func(context.Context, int64) (engine.Answer, error) { return none, nil }
			var released string
			var stdout, stderr bytes.Buffer
			code := runAttachSession(context.Background(), attachSession{
				harness: "opencode", model: "p/m", prompt: "p", token: "t", sessionID: stored,
				subject: "the foreman",
				banner:  func(string) string { return "attached" },
				prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
				beat:    ok, releaseUnstarted: ok,
				release: func(_ context.Context, _ int64, id string, _ engine.ChatEnd) (engine.Released, error) {
					released = id
					return engine.Released{}, nil
				},
			}, &runtime{stateDir: t.TempDir()}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			data, err := os.ReadFile(starts)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if len(got) != 2 || !strings.Contains(got[0], " -s "+stored+" ") || strings.Contains(got[1], " -s ") {
				t.Errorf("starts = %q, want one resuming %s, then one without -s", got, stored)
			}
			if released != "ses_new" {
				t.Errorf("released session = %q, want the new chat's ses_new", released)
			}
		})
	}
}

func TestAttachDroppedDefaultConfigLeavesWaitingMessagesUnread(t *testing.T) {
	for _, tc := range []struct{ name, content, detail string }{
		{"invalid JSON", `{"model":"standin/scripted","provider":{"key":"topsecret9"}`, "not valid JSON"},
		{"non-string model", `{"model":42,"provider":{"key":"topsecret9"}}`, "model is not a string"},
		{"null model", `{"model":null,"provider":{"key":"topsecret9"}}`, "model is not a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			script := filepath.Join(dir, "opencode")
			body := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\ncase \"$*\" in\n--version) echo opencode v2.4.2 ;;\n*) touch '" + filepath.Join(dir, "started") + "' ;;\nesac\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "broken.json")
			if err := os.WriteFile(config, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
				t.Setenv(name, "")
			}
			t.Setenv("OPENCODE_CONFIG", config)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			orig := adapterForAttach
			adapterForAttach = func(string) (adapter.Adapter, bool) { return &opencode.Adapter{Binary: script}, true }
			t.Cleanup(func() { adapterForAttach = orig })

			var none engine.Answer
			unstarted, released := 0, 0
			var stdout, stderr bytes.Buffer
			code := runAttachSession(context.Background(), attachSession{
				harness: "opencode", model: opencode.DefaultModel, prompt: "waiting message", token: "t", holdID: 7,
				subject: "the foreman",
				banner:  func(string) string { return "attached" },
				prepare: func(context.Context, string) (string, string, error) { return dir, "waiting message", nil },
				beat:    func(context.Context, int64) (engine.Answer, error) { return none, nil },
				releaseUnstarted: func(context.Context, int64) (engine.Answer, error) {
					unstarted++
					return none, nil
				},
				release: func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error) {
					released++
					return engine.Released{}, nil
				},
			}, &runtime{stateDir: t.TempDir()}, &stdout, &stderr)
			if code != 1 || unstarted != 1 || released != 0 {
				t.Errorf("exit %d, unstarted %d, released %d; want the unstarted release alone", code, unstarted, released)
			}
			want := "correct the file; " + config + ": " + tc.detail
			if !strings.Contains(stderr.String(), want) || strings.Contains(stderr.String(), "agents reset") || strings.Contains(stderr.String(), "topsecret9") {
				t.Errorf("stderr = %q, want %q without a reset or the file's contents", stderr.String(), want)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(data)); got != "--version" {
				t.Errorf("CLI calls = %q, want only --version", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "started")); !os.IsNotExist(err) {
				t.Errorf("the chat started: %v", err)
			}
		})
	}
}
