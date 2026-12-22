package runner

// The opencode adapter itself, through the runner: an unreadable
// OPENCODE_CONFIG_CONTENT in the environment refuses the job before the
// CLI starts — the only call the fake binary ever sees is the --version
// probe — and the engine breaks the agent with the reason. A broken
// ambient OPENCODE_CONFIG file is the opposite: a headless job runs clean
// without it, while an attach keeps it.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

func TestOpencodeUnreadableConfigContentBreaksTheAgent(t *testing.T) {
	e := newTestEnv(t, engine.Config{})
	remote := newRemote(t)
	e.seedProject(remote)

	// The fake CLI answers the version probe as a 2.x and logs every
	// invocation, so the test can tell the probe from a run.
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "opencode")
	body := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\ncase \"$*\" in\n--version) echo opencode v2.4.2 ;;\n*) exit 1 ;;\nesac\n"
	if err := writeExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	// A trailing comma: opencode 2.4.2 itself reads this, brigada's merge
	// does not.
	t.Setenv("OPENCODE_CONFIG_CONTENT", "{\"provider\":{\"key\":\"topsecret9\"},}")

	p := e.startRunner("", 100*time.Millisecond, func(cfg *Config) {
		cfg.Agents = []api.Agent{{Adapter: "opencode", Harness: "opencode", Model: "opencode-go/glm-5.3", Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
		cfg.Adapters = []adapter.Adapter{&opencode.Adapter{Binary: script}}
	})
	defer p.stop(t)
	e.waitUntil("the agent to register", func() bool { return e.int64Of("SELECT COUNT(*) FROM agents") == 1 })
	agent := e.int64Of("SELECT id FROM agents WHERE model = 'opencode-go/glm-5.3'")

	task := e.seedTask(remote, "true")
	res, err := e.eng.Submit(e.ctx, engine.SubmitParams{Key: fmt.Sprintf("task:%d", task), ProjectID: e.project, TaskID: task,
		Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "do it", RequireAgent: agent})
	if err != nil {
		t.Fatal(err)
	}
	e.waitUntil("the job to end", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'failed'") == 1
	})
	if got := e.strOf("SELECT error_kind FROM jobs WHERE id = ?", res.JobID); got != "setting" {
		t.Errorf("error kind = %q, want setting", got)
	}
	want := "broken: unusable setting OPENCODE_CONFIG_CONTENT: " +
		"correct it and restart brigada; not valid JSON (comments and trailing commas are not accepted), from the environment" +
		"; fix it, then `brigada agents reset opencode/opencode-go/glm-5.3`"
	if got := e.strOf("SELECT health || ': ' || health_reason FROM agents WHERE id = ?", agent); got != want {
		t.Errorf("agent = %q\nwant    %q", got, want)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Fields(string(data)) {
		if line != "--version" {
			t.Errorf("the CLI ran %q; only the version probe was wanted", line)
		}
	}
	if strings.Count(string(data), "--version") == 0 {
		t.Error("the version probe never ran")
	}
	if strings.Contains(want, "topsecret9") {
		t.Error("the reason prints the value")
	}
}

// TestOpencodeAmbientDroppedDefaultConfigReachesNoHeadlessJob: a broken
// file the CLI would drop — invalid JSON, a non-string model, a null
// model — named by ambient OPENCODE_CONFIG in os.Environ() reaches no
// headless job and refuses none as a setting: Command drops it, the
// runner's job runs its script clean to status done, and no trace of the
// file's path or its secret reaches the job's environment, result, runner
// logs or the agent's health. The same ambient environment's attach is
// the user's own session: its command carries OPENCODE_CONFIG as exported.
func TestOpencodeAmbientDroppedDefaultConfigReachesNoHeadlessJob(t *testing.T) {
	textEvent, err := json.Marshal(map[string]any{
		"type":      "text",
		"sessionID": "ses_clean",
		"part":      map[string]any{"type": "text", "text": `{"status":"done","summary":"ran without the ambient config file","commit_message":"test: clean run"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, content string }{
		{"invalid JSON", `{"model":"opencode-go/glm-5.3","provider":{"key":"topsecret9"}`},
		{"non-string model", `{"model":42,"provider":{"key":"topsecret9"}}`},
		{"null model", `{"model":null,"provider":{"key":"topsecret9"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, engine.Config{})
			remote := newRemote(t)
			e.seedProject(remote)

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			jobEnv := filepath.Join(dir, "job-env")
			script := filepath.Join(dir, "opencode")
			body := "case \"$*\" in\n--version) echo 'opencode v2.4.2'; exit 0 ;;\nesac\n" +
				"echo \"$*\" >> '" + calls + "'\n" +
				"env > '" + jobEnv + "'\n" +
				"cat > /dev/null\n" +
				"echo clean > out.txt\ngit add out.txt\ngit commit -qm 'clean run'\n" +
				"echo '{\"type\":\"step_start\",\"sessionID\":\"ses_clean\",\"part\":{\"type\":\"step-start\"}}'\n" +
				"cat <<'EOF_EVENT'\n" + string(textEvent) + "\nEOF_EVENT\n" +
				"echo '{\"type\":\"step_finish\",\"sessionID\":\"ses_clean\",\"part\":{\"type\":\"step-finish\",\"reason\":\"stop\",\"tokens\":{\"input\":1,\"output\":1}}}'\n"
			if err := writeExecutable(script, []byte("#!/bin/sh\n"+body)); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "broken.json")
			if err := os.WriteFile(config, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			ambientConfigDir := t.TempDir()
			t.Setenv("OPENCODE_CONFIG", config)
			t.Setenv("OPENCODE_CONFIG_DIR", ambientConfigDir)
			t.Setenv("OPENCODE_CONFIG_CONTENT", "")
			if err := os.Unsetenv("OPENCODE_CONFIG_CONTENT"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			if !slices.Contains(os.Environ(), "OPENCODE_CONFIG="+config) {
				t.Fatal("os.Environ() does not carry the planted OPENCODE_CONFIG")
			}
			logPath := filepath.Join(dir, "runner.log")
			logFile, err := os.Create(logPath)
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()

			p := e.startRunner("", 100*time.Millisecond, func(cfg *Config) {
				cfg.Agents = []api.Agent{{Adapter: "opencode", Harness: "opencode", Model: opencode.DefaultModel, Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
				cfg.Adapters = []adapter.Adapter{&opencode.Adapter{Binary: script}}
				cfg.Log = slog.New(slog.NewTextHandler(logFile, nil))
			})
			defer p.stop(t)
			e.waitUntil("the agent to register", func() bool { return e.int64Of("SELECT COUNT(*) FROM agents") == 1 })
			agent := e.int64Of("SELECT id FROM agents WHERE model = 'default'")

			task := e.seedTask(remote, "true")
			res, err := e.eng.Submit(e.ctx, engine.SubmitParams{Key: fmt.Sprintf("task:%d", task), ProjectID: e.project, TaskID: task,
				Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "do it", RequireAgent: agent})
			if err != nil {
				t.Fatal(err)
			}
			done := e.waitJob(res.JobID, func(j *engine.JobInfo) bool {
				return j.Status == "done" || j.Status == "failed" || j.Status == "stalled" || j.Status == "cancelled"
			})
			if done.Status != "done" {
				t.Errorf("job status = %s, want done without the ambient OPENCODE_CONFIG (error_kind = %s)", done.Status, e.strOf("SELECT error_kind FROM jobs WHERE id = ?", res.JobID))
			}
			if got := e.strOf("SELECT error_kind FROM jobs WHERE id = ?", res.JobID); got == "setting" {
				t.Errorf("error_kind = %q, want no setting refusal of an ambient OPENCODE_CONFIG", got)
			}

			callsData, err := os.ReadFile(calls)
			if err != nil {
				t.Fatalf("the worker CLI never ran: %v", err)
			}
			if strings.TrimSpace(string(callsData)) == "" {
				t.Error("the worker CLI's run arguments were not recorded")
			}
			envData, err := os.ReadFile(jobEnv)
			if err != nil {
				t.Fatal(err)
			}
			envText := string(envData)
			if strings.Contains("\n"+envText, "\nOPENCODE_CONFIG=") {
				t.Error("ambient OPENCODE_CONFIG reached the headless CLI's environment")
			}
			if strings.Contains(envText, config) || strings.Contains(envText, "topsecret9") {
				t.Error("the ambient config file path or its secret reached the headless CLI's environment")
			}
			cache, err := os.UserCacheDir()
			if err != nil {
				t.Fatal(err)
			}
			wantConfigDir := "OPENCODE_CONFIG_DIR=" + filepath.Join(cache, "brigada", "harness-home", "opencode")
			if !strings.Contains("\n"+envText, "\n"+wantConfigDir+"\n") {
				t.Errorf("the CLI's environment lacks the brigada-owned OPENCODE_CONFIG_DIR (ambient was %s)", ambientConfigDir)
			}
			for _, sw := range []string{"OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS", "OPENCODE_DISABLE_CLAUDE_CODE_PROMPT"} {
				if !strings.Contains("\n"+envText, "\n"+sw+"=1\n") {
					t.Errorf("the CLI's environment lacks %s=1", sw)
				}
			}

			resultText := e.strOf("SELECT COALESCE(result, '') FROM jobs WHERE id = ?", res.JobID)
			if strings.Contains(resultText, "topsecret9") || strings.Contains(resultText, config) {
				t.Errorf("the job result carries the ambient file's path or secret: %s", resultText)
			}
			logData, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(logData), "topsecret9") || strings.Contains(string(logData), config) {
				t.Error("the runner logs carry the ambient file's path or secret")
			}
			if got := e.strOf("SELECT health FROM agents WHERE id = ?", agent); got != "ready" {
				t.Errorf("agent health = %q, want ready: the broken ambient file breaks no headless agent", got)
			}
			if got := e.strOf("SELECT COALESCE(health_reason, '') FROM agents WHERE id = ?", agent); strings.Contains(got, "topsecret9") || strings.Contains(got, config) || strings.Contains(got, "OPENCODE_CONFIG") {
				t.Errorf("agent health reason carries the ambient file: %q", got)
			}

			// The same ambient OPENCODE_CONFIG reaches the user's own attach.
			mcpConfig := filepath.Join(dir, "mcp.json")
			if err := os.WriteFile(mcpConfig, []byte(`{"mcpServers":{"brigada":{"command":"/usr/local/bin/brigada","args":["mcp","--socket","/tmp/sock"]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			attach, err := (&opencode.Adapter{Binary: script}).AttachCommand(adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: mcpConfig}, t.TempDir(), "", "")
			if err != nil {
				t.Fatalf("AttachCommand with the ambient OPENCODE_CONFIG: %v", err)
			}
			count := 0
			for _, kv := range attach.Env {
				if strings.HasPrefix(kv, "OPENCODE_CONFIG=") {
					count++
					if kv != "OPENCODE_CONFIG="+config {
						t.Errorf("attach OPENCODE_CONFIG entry = %q, want the ambient one", kv)
					}
				}
				if strings.HasPrefix(kv, "OPENCODE_CONFIG_CONTENT=") && strings.Contains(kv, "topsecret9") {
					t.Error("the attach's config content carries the ambient file's secret")
				}
			}
			if count != 1 {
				t.Errorf("attach OPENCODE_CONFIG entries = %d, want exactly the ambient one", count)
			}
		})
	}
}
