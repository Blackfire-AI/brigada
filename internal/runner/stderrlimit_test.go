package runner

import (
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// TestRunnerStderrPhraseCoolsTheAccount covers a fake CLI that prints only
// a plain limit or balance verdict on stderr and exits non-zero without a
// result block: the job fails with that kind and cools the account for the
// reset time, thirty minutes, or eight days.
func TestRunnerStderrPhraseCoolsTheAccount(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().AddDate(0, 0, 5)
	resetDay := resetAt.Format("Jan 2")
	wantReset := time.Date(resetAt.Year(), resetAt.Month(), resetAt.Day(), 0, 0, 0, 0, resetAt.Location())

	for _, tc := range []struct {
		name, stderr, kind string
		// The account cools until want, or, where want is zero,
		// for after from the job's submission.
		want  time.Time
		after time.Duration
	}{
		{
			name:   "limit without a reset cools thirty minutes",
			stderr: "You've hit your monthly spend limit · raise it at https://claude.ai/settings/usage",
			kind:   "limit",
			after:  30 * time.Minute,
		},
		{
			name:   "limit with a reset cools until the reset",
			stderr: "You've hit your session limit · resets " + resetDay,
			kind:   "limit",
			want:   wantReset,
		},
		{
			name:   "spent balance cools eight days",
			stderr: "Credit balance is too low",
			kind:   "balance",
			after:  8 * 24 * time.Hour,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newTestEnv(t, engine.Config{})
			e.seedProject(newRemote(t))
			task := e.seedTask("", "true")
			before := time.Now()
			job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
			markerDir(t)
			want := tc.want
			if want.IsZero() {
				want = before.Add(tc.after)
			}

			script := writeWorkerScript(t, "cat > /dev/null\ncat >&2 <<'EOF'\n"+tc.stderr+"\nEOF\nexit 1\n")
			p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) {
				cfg.Agents[0].Adapter = "claude"
				cfg.Agents[0].Harness = "claude"
				cfg.Agents[0].Model = "sonnet"
				cfg.Adapters[0] = &claude.Adapter{Binary: script}
			})
			defer p.stop(t)

			failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
			if msg := e.errorResult(failed); !strings.Contains(msg, "worker CLI failed ("+tc.kind+"):") || !strings.Contains(msg, tc.stderr) {
				t.Fatalf("failure = %q, want kind %s and the stderr text", msg, tc.kind)
			}
			cooling := e.strOf("SELECT COALESCE(cooling_until, '') FROM agents WHERE id = (SELECT agent_id FROM jobs WHERE id = ?)", job)
			until, err := time.Parse(engine.TimeLayout, cooling)
			if err != nil {
				t.Fatalf("cooling = %q: %v", cooling, err)
			}
			if diff := until.Sub(want); diff < -time.Minute || diff > 2*time.Minute {
				t.Errorf("cooling_until = %s, want %s", until, want)
			}
			e.assertNoWorktrees()
		})
	}
}

// TestRunnerCleanExitWithRetryNoteSucceeds covers a CLI that prints a
// throttle or retry note on stderr and then ends clean with a result
// block: stderr never fails a run whose exit was clean, and nothing cools.
func TestRunnerCleanExitWithRetryNoteSucceeds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, harness, model, stderr, stdout string
		newAdapter                           func(script string) adapter.Adapter
	}{
		{
			name:    "claude",
			harness: "claude", model: "sonnet",
			stderr: "API Error: Server is temporarily limiting requests (not your usage limit)\nRate limited, retrying in 2s",
			stdout: `{"type":"result","subtype":"success","session_id":"s1","result":"{\"status\":\"done\",\"summary\":\"ok\"}"}`,
			newAdapter: func(script string) adapter.Adapter {
				return &claude.Adapter{Binary: script}
			},
		},
		{
			name:    "codex",
			harness: "codex", model: "default",
			stderr: "rate limited, retrying in 2s\nexceeded retry limit, last status: 429 Too Many Requests",
			stdout: "{\"type\":\"thread.started\",\"thread_id\":\"t1\"}\n" +
				`{"type":"item.completed","item":{"type":"agent_message","text":"{\"status\":\"done\",\"summary\":\"ok\"}"}}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
			newAdapter: func(script string) adapter.Adapter {
				return &codex.Adapter{Binary: script}
			},
		},
		{
			name:    "kimi",
			harness: "kimi", model: "kimi-code/k3",
			stderr: "error: failed to run prompt: provider.rate_limit: 429 Too Many Requests, retrying in 2s",
			stdout: `{"role":"assistant","content":"{\"status\":\"done\",\"summary\":\"ok\"}"}`,
			newAdapter: func(script string) adapter.Adapter {
				return &kimi.Adapter{Binary: script}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t)
			e := newTestEnv(t, engine.Config{})
			e.seedProject(remote)
			task := e.seedTask("", `test "$(cat work.txt)" = hello`)
			job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
			markerDir(t)

			script := writeWorkerScript(t, `
cat > /dev/null
cat >&2 <<'EOF'
`+tc.stderr+`
EOF
echo hello > work.txt
git add -A
git commit -qm 'fake work: add work.txt'
cat <<'EOF'
`+tc.stdout+`
EOF
`)
			p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) {
				cfg.Agents[0].Adapter = tc.harness
				cfg.Agents[0].Harness = tc.harness
				cfg.Agents[0].Model = tc.model
				cfg.Adapters[0] = tc.newAdapter(script)
			})
			defer p.stop(t)

			done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
			if res := e.workerResult(done); res.Status != "done" {
				t.Errorf("worker result = %+v, want done despite the stderr retry note", res)
			}
			if cooling := e.strOf("SELECT COALESCE(cooling_until, '') FROM agents WHERE id = (SELECT agent_id FROM jobs WHERE id = ?)", job); cooling != "" {
				t.Errorf("cooling_until = %q, want none after a clean exit", cooling)
			}
			e.assertNoWorktrees()
		})
	}
}
