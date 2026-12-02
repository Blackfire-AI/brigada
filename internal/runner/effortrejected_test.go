package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// effortRefusingWorker refuses any effort it is given, as opencode refuses
// a variant the model does not offer, and records each run's effort.
const effortRefusingWorker = `
printf '%s\n' "$BRIGADA_FAKE_EFFORT" >> "$BRIGADA_TEST_MARKERS/efforts.txt"
if [ -n "$BRIGADA_FAKE_EFFORT" ]; then
  cat > /dev/null
  echo '{"type":"error","kind":"effort_rejected","message":"Variant unavailable for fake-1: '"$BRIGADA_FAKE_EFFORT"'"}'
  exit 1
fi
` + happyWorker

// TestRunnerRerunsWithoutARefusedEffort covers a CLI refusing the effort
// a job asked for on its model (issue #284): the runner runs the job
// again at once at the model's default effort, and the job completes
// from that run alone, spending no restart.
func TestRunnerRerunsWithoutARefusedEffort(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	markers := markerDir(t)

	p := e.startRunner(writeWorkerScript(t, effortRefusingWorker), 100*time.Millisecond, func(cfg *Config) {
		// The fake harness takes no effort; under the opencode harness's
		// name, whose variants are free-form, the agent asks for one.
		cfg.Agents[0].Harness = "opencode"
		cfg.Agents[0].Effort = "minimal"
	})
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res := e.workerResult(done); res.Status != "done" || res.Summary != "added work.txt" {
		t.Errorf("worker result = %+v, want done from the run without an effort", res)
	}
	data, err := os.ReadFile(filepath.Join(markers, "efforts.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"); len(got) != 2 || got[0] != "minimal" || got[1] != "" {
		t.Errorf("efforts tried = %q, want minimal, then none", got)
	}
}

// TestRunnerRefusedEffortWithoutOneFails covers a refusal with no effort
// left to drop: the job fails once, as a plain CLI failure, and is not
// run again.
func TestRunnerRefusedEffortWithoutOneFails(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
	markers := markerDir(t)

	worker := `
cat > /dev/null
echo run >> "$BRIGADA_TEST_MARKERS/runs.txt"
echo '{"type":"error","kind":"effort_rejected","message":"Variant unavailable for fake-1: default"}'
exit 1
`
	p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
	defer p.stop(t)

	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	if msg := e.errorResult(failed); !strings.Contains(msg, "Variant unavailable") {
		t.Errorf("failure = %q, want the refusal named", msg)
	}
	if data, _ := os.ReadFile(filepath.Join(markers, "runs.txt")); strings.Count(string(data), "run") != 1 {
		t.Errorf("runs = %q, want one", data)
	}
}
