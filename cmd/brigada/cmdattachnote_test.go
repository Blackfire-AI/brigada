package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// startProbe is the attach's stderr: it records whether the CLI had
// already started when the effort's line was written.
type startProbe struct {
	bytes.Buffer
	marker string
	late   bool
}

func (p *startProbe) Write(b []byte) (int, error) {
	if _, err := os.Stat(p.marker); err == nil && bytes.Contains(b, []byte("effort")) {
		p.late = true
	}
	return p.Buffer.Write(b)
}

// TestAttachSaysAnEffortWillNotHoldBeforeTheChat: the line reaches the
// user before the CLI starts, and another harness prints none. No engine:
// the hold's calls are stand-ins.
func TestAttachSaysAnEffortWillNotHoldBeforeTheChat(t *testing.T) {
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct{ name, harness, subject, want string }{
		{"foreman", "opencode", "the foreman", "effort high may reach only the opening message"},
		{"another harness", "fake", "the foreman", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			probe := &startProbe{marker: filepath.Join(dir, "started")}
			script := filepath.Join(dir, "cli")
			body := "#!/bin/sh\ncase \"$1\" in\n--version) echo 2.4.2 ;;\n--standalone) echo '[]' ;;\n*) : > '" + probe.marker + "' ;;\nesac\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			orig := adapterForAttach
			adapterForAttach = func(harness string) (adapter.Adapter, bool) {
				if harness == "fake" {
					return &fake.Adapter{Script: script}, true
				}
				return &opencode.Adapter{Binary: script}, true
			}
			t.Cleanup(func() { adapterForAttach = orig })
			var none engine.Answer
			ok := func(context.Context, int64) (engine.Answer, error) { return none, nil }
			var stdout bytes.Buffer
			code := runAttachSession(context.Background(), attachSession{
				harness: tc.harness, model: "p/m", effort: "high", prompt: "p", token: "t",
				subject: tc.subject,
				banner:  func(string) string { return "attached" },
				prepare: func(context.Context, string) (string, string, error) { return dir, "p", nil },
				beat:    ok, releaseUnstarted: ok,
				release: func(context.Context, int64, string, engine.ChatEnd) (engine.Released, error) {
					return engine.Released{}, nil
				},
			}, &runtime{stateDir: t.TempDir()}, &stdout, probe)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, probe.String())
			}
			if _, err := os.Stat(probe.marker); err != nil {
				t.Fatalf("the CLI did not start: %v", err)
			}
			got := probe.String()
			if tc.want == "" && strings.Contains(got, "effort") || !strings.Contains(got, tc.want) {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}
			if probe.late {
				t.Error("the line came after the CLI had started")
			}
		})
	}
}
