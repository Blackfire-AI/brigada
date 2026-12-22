package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestLandRetryPauseDefaultPinned: with Config.landRetryPause unset the
// pause before a rejected push's next attempt is the production one —
// 2s, 4s, then 8s, capped — for every attempt number, and a set field
// replaces it. Nothing here waits.
func TestLandRetryPauseDefaultPinned(t *testing.T) {
	t.Parallel()
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second, 8 * time.Second}
	if landPushAttempts != len(want) {
		t.Fatalf("landPushAttempts = %d: the pinned table covers %d attempts", landPushAttempts, len(want))
	}
	unset := &Config{}
	for attempt := 1; attempt <= landPushAttempts; attempt++ {
		if got := landRetryPause(attempt); got != want[attempt-1] {
			t.Errorf("landRetryPause(%d) = %s, want %s", attempt, got, want[attempt-1])
		}
		if got := unset.retryPause()(attempt); got != want[attempt-1] {
			t.Errorf("an unset field's pause(%d) = %s, want the default %s", attempt, got, want[attempt-1])
		}
	}
	set := &Config{landRetryPause: func(int) time.Duration { return time.Millisecond }}
	if got := set.retryPause()(1); got != time.Millisecond {
		t.Errorf("a set field's pause = %s, want the field's", got)
	}
}

// pauseRecorder is a landRetryPause that records the attempts it is
// asked about and answers a millisecond.
type pauseRecorder struct {
	mu       sync.Mutex
	attempts []int
}

func (p *pauseRecorder) pause(attempt int) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts = append(p.attempts, attempt)
	return time.Millisecond
}

func (p *pauseRecorder) asked() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.attempts...)
}

// TestLandRetryPauseAskedByLandBatchAndSync: the land, land-batch and
// sync paths each take their retry pause from the shared helper, which
// answers Config.landRetryPause — so with the field unset (the pin test
// above) each uses the default. Each path has its first push rejected
// once and must ask for the pause after attempt 1.
func TestLandRetryPauseAskedByLandBatchAndSync(t *testing.T) {
	t.Run("land", func(t *testing.T) {
		markerDir(t)
		rec := &pauseRecorder{}
		remote := landHookRemote(t, 1)
		e := newTestEnv(t, engine.Config{})
		task, work := e.landTest(t, remote, `{"gate_push":"auto"}`,
			"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult),
			func(c *Config) { c.landRetryPause = rec.pause })
		e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
		e.waitTaskState(task, "done")
		e.waitLanding(task, "pushed")
		if got := fmt.Sprint(rec.asked()); got != "[1]" {
			t.Errorf("the land path asked for pauses after attempts %s, want [1]", got)
		}
	})

	t.Run("batch", func(t *testing.T) {
		markerDir(t)
		rec := &pauseRecorder{}
		remote := landHookRemote(t, 1)
		a := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
		r, dir := batchRun(t, remote, engine.GateAuto, "", a)
		r.cfg.landRetryPause = rec.pause
		settled, errMsg, _ := batchLoop(r, dir)
		if errMsg != "" {
			t.Fatalf("the batch stopped: %s", errMsg)
		}
		wantOutcomes(t, settled, []engine.LandMember{a}, "1:landed")
		if got := fmt.Sprint(rec.asked()); got != "[1]" {
			t.Errorf("the batch path asked for pauses after attempts %s, want [1]", got)
		}
	})

	t.Run("sync", func(t *testing.T) {
		markerDir(t)
		rec := &pauseRecorder{}
		remote := landHookRefRemote(t, 1, "refs/heads/staging")
		clone := t.TempDir()
		git(t, clone, "clone", remote, ".")
		git(t, clone, "checkout", "-b", "staging")
		git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "--allow-empty", "-m", "staging seed")
		// The seed push to staging counts as the hook's first, so it is
		// rejected and the hook's counter is spent: push with the hook
		// out of the way instead.
		bare := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
		hook, err := os.ReadFile(bare)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(bare); err != nil {
			t.Fatal(err)
		}
		git(t, clone, "push", "origin", "staging")
		git(t, clone, "checkout", "main")
		if err := os.WriteFile(filepath.Join(clone, "hotfix.txt"), []byte("hand merge\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, clone, "add", "-A")
		git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "hotfix")
		git(t, clone, "push", "origin", "main")
		if err := writeExecutable(bare, hook); err != nil {
			t.Fatal(err)
		}

		e := newTestEnv(t, engine.Config{})
		e.seedProject(remote)
		e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
		sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
			Key: fmt.Sprintf("sync:%d", e.project), ProjectID: e.project,
			Kind: engine.KindSync, Mode: engine.ModeFresh, Labels: []string{"git"},
		})
		if err != nil {
			t.Fatalf("submit the sync: %v", err)
		}
		e.startLandRunner(t, reviewScript(reviewApproveResult), func(c *Config) { c.landRetryPause = rec.pause })
		e.waitJob(sr.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
		if got := fmt.Sprint(rec.asked()); got != "[1]" {
			t.Errorf("the sync path asked for pauses after attempts %s, want [1]", got)
		}
	})
}
