package runner

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/api"
)

// A harness's resolved variables reach that harness's worker alone, and
// win over an ambient value of the same name.
func TestHarnessEnvScopedToHarness(t *testing.T) {
	t.Setenv("HARNESS_TEST_VAR", "ambient-value")
	for _, tc := range []struct {
		agent, want string
	}{
		{"dsh", "from-config"},
		{"fake", "ambient-value"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "worker.sh")
			body := "#!/bin/sh\ncat > /dev/null\nprintf %s \"$HARNESS_TEST_VAR\" > \"" + filepath.Join(dir, "seen") + "\"\n"
			if err := writeExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{HarnessEnv: map[string][]string{"dsh": {"HARNESS_TEST_VAR=from-config"}}}
			cfg.Clock.fill()
			var logs bytes.Buffer
			cfg.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			defer func() {
				if strings.Contains(logs.String(), "from-config") {
					t.Errorf("the runner's log carries the value:\n%s", logs.String())
				}
			}()
			r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "work", Agent: tc.agent, Prompt: "p"}}
			_ = r.runWorker(context.Background(), &fake.Adapter{Script: script}, "m", dir, nil)
			got, err := os.ReadFile(filepath.Join(dir, "seen"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(got)) != tc.want {
				t.Errorf("worker for %s saw %q, want %q", tc.agent, got, tc.want)
			}
		})
	}
}

// The configured variables reach the adapter before it chooses a default
// model, so a configured content document drops the effort instead of the
// command naming a model on its own: the drop's note names the configured
// content, which a decision that never saw it would report as no
// configured model, and MergeHarnessEnv still delivers the document with
// brigada's rules winning. A model of the user's own config is out of a
// headless job's reach altogether: the job runs in a brigada-owned
// configuration directory and reads no config file of the user's
// (internal/adapter/opencode, TestHeadlessCommandLoadsNoPersonalConfig).
func TestHarnessEnvPrecedesOpencodeDefaultDecision(t *testing.T) {
	clearOpencodeEnv(t)
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	script := filepath.Join(dir, "opencode")
	args := filepath.Join(dir, "args")
	content := filepath.Join(dir, "content")
	body := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'opencode v2.4.2'; exit; fi\nprintf '%s\\n' \"$@\" > \"" + args + "\"\nprintf %s \"$OPENCODE_CONFIG_CONTENT\" > \"" + content + "\"\ncat > /dev/null\n"
	if err := writeExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{HarnessEnv: map[string][]string{"opencode": {
		`OPENCODE_CONFIG_CONTENT={"model":"standin/configured"}`,
	}}}
	cfg.Clock.fill()
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "work", Agent: "opencode", Prompt: "p", Effort: "high", Permission: "deny"}}
	if err := r.runWorker(context.Background(), &opencode.Adapter{Binary: script}, "", dir, nil); err != nil {
		t.Fatalf("runWorker: %v", err)
	}
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "-m\n") || strings.Contains(string(got), "#high") {
		t.Errorf("args = %q, neither model nor effort must be passed", got)
	}
	r.mu.Lock()
	note := r.commandNote
	r.mu.Unlock()
	wantNote := "effort high isn't used: the default model is uncertain (env.opencode.OPENCODE_CONFIG_CONTENT), leaving model and effort to opencode"
	if note != wantNote {
		t.Errorf("commandNote = %q, want %q: the configured content reached the default-model decision", note, wantNote)
	}
	seen, err := os.ReadFile(content)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"model":"standin/configured"`, `"bash":"deny"`} {
		if !strings.Contains(string(seen), want) {
			t.Errorf("the CLI's OPENCODE_CONFIG_CONTENT = %s, want %s kept under brigada's rules", seen, want)
		}
	}
}

// A configured env.opencode.OPENCODE_CONFIG_CONTENT, riding after the
// adapter's own env, is merged into brigada's value rather than replacing
// it: the user's keys reach the CLI and brigada's permission rules win.
func TestHarnessEnvMergesOpencodeConfigContent(t *testing.T) {
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	dir := t.TempDir()
	script := filepath.Join(dir, "opencode")
	body := "#!/bin/sh\nprintf %s \"$OPENCODE_CONFIG_CONTENT\" > \"" + filepath.Join(dir, "seen") + "\"\n"
	if err := writeExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{HarnessEnv: map[string][]string{"opencode": {
		`OPENCODE_CONFIG_CONTENT={"provider":{"p":{}},"permission":{"bash":"allow","edit":"allow","read":"allow"}}`,
	}}}
	cfg.Clock.fill()
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "work", Agent: "opencode", Prompt: "p", Permission: "deny"}}
	_ = r.runWorker(context.Background(), &opencode.Adapter{Binary: script}, "m", dir, nil)
	got, err := os.ReadFile(filepath.Join(dir, "seen"))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"agent":{"brigada":{"mode":"primary","permission":{"automation.*":"deny","automation_*":"deny","bash":"deny","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","shell":"deny","skill":"deny","subagent":"deny","task":"deny","webfetch":"deny","websearch":"deny"}}},"default_agent":"brigada","permission":{"read":"allow","automation.*":"deny","automation_*":"deny","bash":"deny","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","shell":"deny","skill":"deny","subagent":"deny","task":"deny","webfetch":"deny","websearch":"deny"},"provider":{"p":{}}}`
	if string(got) != want {
		t.Errorf("the CLI saw OPENCODE_CONFIG_CONTENT=%s, want %s", got, want)
	}
}
