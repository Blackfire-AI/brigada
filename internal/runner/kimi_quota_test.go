package runner

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

const kimiMarker = "session-marker-7c1d"

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// kimiQuotaScript stands in for a kimi CLI at its quota: it records a
// session for its folder as kimi 2.10.0 does, prints the two lines and
// exits 1. reason is the failed turn's "reason" field. The marker sits
// in every part of the session file the runner must not repeat.
func kimiQuotaScript(t *testing.T, reason string) string {
	return writeWorkerScript(t, `
d="$KIMI_CODE_HOME/sessions/wd/session_stand_in"
mkdir -p "$d/agents/main"
now="$(date +%s)999"
printf '{"sessionId":"session_stand_in","sessionDir":"%s","workDir":"%s","title":"`+kimiMarker+`"}\n' "$d" "$(pwd -P)" >> "$KIMI_CODE_HOME/session_index.jsonl"
{
	printf '{"type":"turn.prompt","input":"`+kimiMarker+`","time":%s}\n' "$now"
	printf '`+kimiMarker+` not JSON turn.ended\n'
	printf '{"type":"turn.ended","reason":"`+reason+`","time":%s,"continuation":"`+kimiMarker+`","error":{"code":"`+kimiMarker+`","name":"APIProviderQuotaExhaustedError","message":"You have reached your monthly usage limit for this billing cycle.","details":{"statusCode":429,"traceId":"`+kimiMarker+`","body":"`+kimiMarker+`"}}}\n' "$now"
} >> "$d/agents/main/wire.jsonl"
echo 'error: failed to run prompt: Prompt turn ended with reason: failed' >&2
echo 'See log: /home/worker/.kimi-code/logs/kimi-code.log' >&2
exit 1
`)
}

func kimiAgent(a api.Agent) api.Agent {
	a.Adapter, a.Harness, a.Model = "kimi", "kimi", "kimi-code/k3"
	return a
}

// assertNotLeaked looks for the marker in everything the runner sends
// out of a run.
func (e *testEnv) assertNotLeaked(job int64, log string) {
	e.t.Helper()
	leaks := e.int64Of("SELECT COUNT(*) FROM events WHERE payload LIKE ?", "%"+kimiMarker+"%") +
		e.int64Of("SELECT COUNT(*) FROM jobs WHERE id = ? AND result LIKE ?", job, "%"+kimiMarker+"%")
	if leaks != 0 {
		e.t.Error("session text reached the events or the job's result")
	}
	if strings.Contains(log, kimiMarker) {
		e.t.Errorf("session text reached the runner's log:\n%s", log)
	}
	a, ok := e.artifacts(job)["transcript"]
	if !ok {
		return
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		e.t.Fatal(err)
	}
	if strings.Contains(string(data), kimiMarker) {
		e.t.Errorf("session text reached the transcript:\n%s", data)
	}
}

func (e *testEnv) assertKimiCooling(job int64) {
	e.t.Helper()
	cooling := e.strOf("SELECT COALESCE(cooling_until, '') FROM agents WHERE id = (SELECT agent_id FROM jobs WHERE id = ?)", job)
	until, err := time.Parse(engine.TimeLayout, cooling)
	if err != nil {
		e.t.Fatalf("cooling = %q: %v", cooling, err)
	}
	// Eight days, give or take the test's own run.
	if left := time.Until(until); left < 7*24*time.Hour || left > 8*24*time.Hour+time.Minute {
		e.t.Errorf("cooling ends in %s, want the eight-day cap", left)
	}
}

// T1 and T10, a work job: sorted from the session, and the fallback.
func TestRunnerKimiQuotaFromTheSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, reason, kind string }{
		{"sorted from the session", "failed", "limit"},
		{"fallback", "completed", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, engine.Config{})
			e.seedProject(newRemote(t))
			markerDir(t)
			task := e.seedTask("", "")
			job := e.submitWork(task, prompt.ComposeWorkerPrompt("the task spec", "", ""))
			var log lockedBuffer
			home := t.TempDir()
			script := kimiQuotaScript(t, tc.reason)
			p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) {
				cfg.Agents[0] = kimiAgent(cfg.Agents[0])
				cfg.Adapters[0] = &kimi.Adapter{Binary: script}
				cfg.HarnessEnv = map[string][]string{"kimi": {"KIMI_CODE_HOME=" + home}}
				cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
			})
			stop := sync.OnceFunc(func() { p.stop(t) })
			defer stop()

			failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
			msg := e.errorResult(failed)
			if !strings.HasPrefix(msg, "worker CLI failed ("+tc.kind+"): error: failed to run prompt: Prompt turn ended with reason: failed") {
				t.Errorf("error = %q, want kind %s", msg, tc.kind)
			}
			if tc.kind == "limit" {
				if !strings.Contains(msg, "monthly usage limit") {
					t.Errorf("error = %q lacks the real message", msg)
				}
				e.assertKimiCooling(job)
			} else {
				e.waitUntil("the fallback's log line", func() bool {
					return strings.Contains(log.String(), "no failed turn of this run")
				})
			}
			stop()
			e.assertNotLeaked(job, log.String())
		})
	}
}

// T1, a review.
func TestRunnerKimiReviewQuotaFromTheSession(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	markerDir(t)
	task := e.seedTask("", "")
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("the task spec", "", ""))
	home := t.TempDir()
	script := kimiQuotaScript(t, "failed")
	p := e.startReviewRunner(t, taskBranch(task, 1), reviewScript(reviewApproveResult), func(cfg *Config) {
		// Each agent takes its own class, so the work never lands on kimi.
		cfg.Agents[0].Classes = []string{"implement"}
		cfg.Agents[1] = kimiAgent(cfg.Agents[1])
		cfg.Agents[1].Classes = []string{"review"}
		cfg.Adapters[1] = &kimi.Adapter{Binary: script}
		cfg.HarnessEnv = map[string][]string{"kimi": {"KIMI_CODE_HOME=" + home}}
	})
	defer p.stop(t)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	e.waitUntil("the review to fail", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'review' AND status = 'failed'", task) > 0
	})
	review := e.int64Of("SELECT id FROM jobs WHERE task_id = ? AND kind = 'review' AND status = 'failed'", task)
	msg := e.errorResult(e.waitJob(review, func(j *engine.JobInfo) bool { return j.Status == "failed" }))
	if !strings.HasPrefix(msg, "reviewer CLI failed (limit): ") || !strings.Contains(msg, "monthly usage limit") {
		t.Errorf("error = %q, want the reviewer's limit with its message", msg)
	}
	e.assertKimiCooling(review)
}
