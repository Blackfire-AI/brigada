package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/landing"
)

// commitLineEnv drives one task that requires a commit line through its
// work and review.
type commitLineEnv struct {
	*env
	author, reviewer int64
}

const requiredLine = "Refs org/private#6"

func newCommitLineEnv(t *testing.T) *commitLineEnv {
	e := newEnv(t)
	c := &commitLineEnv{env: e, author: e.agented("author", "anthropic", "implement"), reviewer: e.agented("reviewer", "google", "implement", "review")}
	e.submit(e.work())
	e.exec(`UPDATE tasks SET commit_lines = ? WHERE id = ?`, commitLinesJSON([]string{requiredLine}), e.task)
	return c
}

// run completes the queued work job with a result carrying message (none
// when empty) and approves it.
func (c *commitLineEnv) run(message string) {
	c.t.Helper()
	g := c.leaseAny(c.author)
	if g == nil {
		c.t.Fatal("the work job was not leased")
	}
	res := `{"status":"done","summary":"s","branch":"task/1-1","commit_message":"` + strings.ReplaceAll(message, "\n", `\n`) + `"}`
	if ans := c.complete(g, Completion{Result: res, CheckResult: passCheck}); ans != AnsOK {
		c.t.Fatalf("complete the work: %s", ans)
	}
	c.runReview(c.reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
}

func (c *commitLineEnv) restart() {
	c.t.Helper()
	if _, err := c.eng.RestartTask(c.ctx, c.project, c.task, "try again"); err != nil {
		c.t.Fatalf("restart: %v", err)
	}
}

func (c *commitLineEnv) parked() {
	c.t.Helper()
	if n := c.landJobs(); n != 0 {
		c.t.Errorf("land jobs = %d, want none", n)
	}
	if state := c.str("SELECT state FROM tasks WHERE id = ?", c.task); state != taskNeedsForeman {
		c.t.Errorf("task state = %q, want needs_foreman", state)
	}
}

// TestLandWithRequiredLines: a message with every required line lands.
func TestLandWithRequiredLines(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: x\n\nBody.\n\n" + requiredLine)
	if n := c.landJobs(); n != 1 {
		t.Errorf("land jobs = %d, want 1; events %v", n, c.eventKinds())
	}
}

// TestLandWithLongMessageEndingInRequiredLine: a worker message longer
// than the summary bound, ending with the required line, lands — the line
// past the old cut is kept, not dropped (§7.1).
func TestLandWithLongMessageEndingInRequiredLine(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: x\n\n" + strings.Repeat("x", landing.SummaryBytes+500) + "\n\n" + requiredLine)
	if n := c.landJobs(); n != 1 {
		t.Errorf("land jobs = %d, want 1; events %v", n, c.eventKinds())
	}
}

// TestSetCommitMessageLongMessagePastCut: task_commit_message accepts a
// long message whose required line stands past the old summary cut, and
// still refuses one without the line, naming it (§7.1).
func TestSetCommitMessageLongMessagePastCut(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: x")
	c.parked()
	long := strings.Repeat("x", landing.SummaryBytes+500)
	_, err := c.eng.SetCommitMessage(c.ctx, c.project, c.task, "feat: by hand\n\n"+long)
	var r CommitMessageRefusal
	if !errors.As(err, &r) || !strings.Contains(r.Reason, requiredLine) {
		t.Fatalf("SetCommitMessage without the line = %v, want a refusal naming it", err)
	}
	res, err := c.eng.SetCommitMessage(c.ctx, c.project, c.task, "feat: by hand\n\n"+long+"\n\n"+requiredLine)
	if err != nil || res.Outcome != LandRetryQueued {
		t.Fatalf("SetCommitMessage = %+v, %v, want queued", res, err)
	}
}

// TestLandParksOnAMissingLine: the newest message decides, though an
// older one has the line; the park names it, land_retry and TaskLand
// report it, and a restart whose run carries it lands (§7.1).
func TestLandParksOnAMissingLine(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: x\n\nBody.")
	c.parked()
	p, ok := c.eventPayloadOf(evTaskNoCommitMessage)
	if !ok || !strings.Contains(p.Reason, `"`+requiredLine+`"`) {
		t.Errorf("park = %+v (%t), want the reason naming the line", p, ok)
	}
	c.restart()
	c.run("feat: y\n\n" + requiredLine)
	if n := c.landJobs(); n != 1 {
		t.Errorf("land jobs after the restart = %d, want 1; events %v", n, c.eventKinds())
	}
}

// TestNewestMessageDecidesTheRequiredLines: an older run's message with
// the line never replaces the newer one without it.
func TestNewestMessageDecidesTheRequiredLines(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: old\n\nBody.")
	c.restart()
	c.exec(`UPDATE jobs SET result = ? WHERE task_id = ? AND kind = 'work' AND status = 'done'`,
		`{"result":"{\"status\":\"done\",\"commit_message\":\"feat: old\\n\\n`+requiredLine+`\"}"}`, c.task)
	c.run("feat: new\n\nBody.")
	c.parked()
	got, err := c.eng.TaskLand(c.ctx, c.task)
	if err != nil || got.CommitMessage != "feat: new\n\nBody." || !slices.Equal(got.MissingLines, []string{requiredLine}) {
		t.Errorf("TaskLand = %+v, %v, want the newest message and the missing line", got, err)
	}
}

// TestSetCommitMessageRequiresTheLines: task_commit_message is accepted
// on the missing-line park, refuses a message without the line, naming
// it, and lands one with it (§7.1).
func TestSetCommitMessageRequiresTheLines(t *testing.T) {
	c := newCommitLineEnv(t)
	c.run("feat: x")
	_, err := c.eng.SetCommitMessage(c.ctx, c.project, c.task, "feat: by hand\n\nBody.")
	var r CommitMessageRefusal
	if !errors.As(err, &r) || !strings.Contains(r.Reason, requiredLine) {
		t.Fatalf("SetCommitMessage = %v, want a refusal naming the line", err)
	}
	res, err := c.eng.SetCommitMessage(c.ctx, c.project, c.task, "feat: by hand\n\n"+requiredLine)
	if err != nil || res.Outcome != LandRetryQueued {
		t.Fatalf("SetCommitMessage = %+v, %v, want queued", res, err)
	}
}

// TestRestartClearsTheForemansMessage: after a restart the new run's
// message lands, and one with no new message parks as usual, the older
// run's message judged again.
func TestRestartClearsTheForemansMessage(t *testing.T) {
	for name, message := range map[string]string{"new message": "feat: new\n\n" + requiredLine, "none": ""} {
		t.Run(name, func(t *testing.T) {
			c := newCommitLineEnv(t)
			c.run("")
			c.exec(`UPDATE tasks SET commit_message = ? WHERE id = ?`, "feat: stale\n\n"+requiredLine, c.task)
			c.restart()
			if p, ok := c.eventPayloadOf(evTaskRestarted); !ok || !p.CommitMessageCleared {
				t.Errorf("task_restarted = %+v (%t), want the clearing recorded", p, ok)
			}
			c.run(message)
			if message == "" {
				c.parked()
				return
			}
			got, err := c.eng.TaskLand(c.ctx, c.task)
			if err != nil || got.CommitMessage != message || c.landJobs() != 1 {
				t.Errorf("TaskLand = %+v, %v, want the new run's message queued", got, err)
			}
		})
	}
}

// TestStopRunningRestartClearsTheForemansMessage: stop_running drops the
// message too, when the fresh attempt is queued: at once for a job no
// runner holds, else when the stopped run ends.
func TestStopRunningRestartClearsTheForemansMessage(t *testing.T) {
	for _, held := range []bool{false, true} {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		var g *LeaseGrant
		if held {
			g = e.runningWork(author)
		} else {
			e.submit(e.work())
		}
		e.exec(`UPDATE tasks SET commit_message = 'feat: stale' WHERE id = ?`, e.task)
		e.stopRunning(e.task, "start over")
		if held {
			if ans := e.complete(g, stoppedOn(g.Branch)); ans != AnsOK {
				t.Fatalf("complete the stopped run: %s", ans)
			}
		}
		if got := e.str("SELECT commit_message FROM tasks WHERE id = ?", e.task); got != "" {
			t.Errorf("held %v: recorded message = %q, want cleared", held, got)
		}
		if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || !p.CommitMessageCleared {
			t.Errorf("held %v: task_restarted = %+v (%t), want the clearing recorded", held, p, ok)
		}
	}
}
