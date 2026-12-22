package engine

import (
	"database/sql"
	"slices"
	"testing"
	"time"
)

// TestRestartPlumbingExclusionSet: a restart queued with an exclusion set
// lands it on the fresh work job's exclude_agents, while a restart queued
// by today's ladder path carries an empty set.
func TestRestartPlumbingExclusionSet(t *testing.T) {
	t.Run("queued with the set", func(t *testing.T) {
		e := newEnv(t)
		aRunner := e.agented("a", "anthropic", "implement")
		bRunner := e.agented("b", "google", "implement")
		a, b := e.agentOf(aRunner), e.agentOf(bRunner)
		e.parkAtNeedsHelp(aRunner, "which API?")

		var seeded, wrapped RestartResult
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			var err error
			seeded, err = e.eng.queueSeededRestartTx(tx, e.project, e.task, "without them", RestartByForeman, 0, []int64{a, b}, false, time.Time{}, "", e.clock.Now())
			if err != nil {
				return err
			}
			wrapped, err = e.eng.queueTaskRestartTx(tx, e.project, e.task, "without them", RestartByForeman, 0, []int64{a, b}, false, time.Time{}, e.clock.Now())
			return err
		}); err != nil {
			t.Fatalf("queue the restarts: %v", err)
		}
		for _, tc := range []struct {
			fn string
			id int64
		}{{"queueSeededRestartTx", seeded.JobID}, {"queueTaskRestartTx", wrapped.JobID}} {
			var j *jobRow
			if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
				var err error
				j, err = loadJobTx(tx, tc.id)
				return err
			}); err != nil {
				t.Fatalf("load %s job %d: %v", tc.fn, tc.id, err)
			}
			if j == nil {
				t.Fatalf("%s job %d not found", tc.fn, tc.id)
			}
			if !slices.Equal(j.ExcludeAgents, []int64{a, b}) {
				t.Errorf("%s job %d ExcludeAgents = %v, want [%d %d]", tc.fn, j.ID, j.ExcludeAgents, a, b)
			}
		}
	})

	t.Run("ladder step carries an empty set", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.Caps.Tier = map[string]string{"author/anthropic-1": "heavy"} })
		author := e.agented("author", "anthropic", "implement")
		e.exec(`UPDATE tasks SET effort = 'medium', effective_effort = 'medium', caps = '{"restart":5}' WHERE id = ?`, e.task)
		e.submit(e.work())
		g := e.authorLease(author)
		if g == nil {
			t.Fatal("no work job to lease")
		}
		if ans := e.complete(g, Completion{Result: `{"status":"failed","summary":"could not fix the parser"}`}); ans != AnsOK {
			t.Fatalf("complete the failed work = %s", ans)
		}
		if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || p.RestartClass != restartEscalation {
			t.Fatalf("task_restarted = %+v (%t), want an escalation restart", p, ok)
		}
		jobID := e.int("SELECT id FROM jobs WHERE task_id = ? AND restart = 1 ORDER BY id DESC LIMIT 1", e.task)
		var j *jobRow
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			j, err = loadJobTx(tx, jobID)
			return err
		}); err != nil {
			t.Fatalf("load the ladder's job %d: %v", jobID, err)
		}
		if j == nil || len(j.ExcludeAgents) != 0 {
			t.Fatalf("ladder step job %+v, want a job with an empty ExcludeAgents", j)
		}
		if raw := e.str("SELECT exclude_agents FROM jobs WHERE id = ?", jobID); raw != "[]" {
			t.Errorf("ladder step exclude_agents column = %q, want []", raw)
		}
	})
}

// TestHeavyRetrySpentForemanRestartResets: a restart the foreman or the
// user asks for starts the task with the extra heavy attempt unspent again.
func TestHeavyRetrySpentForemanRestartResets(t *testing.T) {
	t.Run("RestartTask", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		e.parkAtNeedsHelp(author, "which API?")
		e.exec("UPDATE tasks SET heavy_retry_spent = 1 WHERE id = ?", e.task)
		if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "go again"); err != nil {
			t.Fatalf("RestartTask: %v", err)
		}
		if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 0 {
			t.Errorf("heavy_retry_spent after the foreman's RestartTask = %d, want 0", got)
		}
	})

	t.Run("stop-pending consumption keeps the stored caller", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		g := e.runningWork(author)
		e.exec("UPDATE tasks SET heavy_retry_spent = 1 WHERE id = ?", e.task)
		res, err := e.eng.RestartTaskWith(e.ctx, e.project, e.task, "stop and redo", RestartOptions{StopRunning: true, Caller: RestartByUser})
		if err != nil {
			t.Fatalf("RestartTaskWith stop_running: %v", err)
		}
		if res.Answer != AnsPending {
			t.Fatalf("stop-running restart = %+v, want pending", res)
		}
		if ans := e.complete(g, stoppedOn(g.Branch)); ans != AnsOK {
			t.Fatalf("complete the stopped run: %s", ans)
		}
		if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 0 {
			t.Errorf("heavy_retry_spent after the user's stop-pending restart = %d, want 0", got)
		}
	})
}

// TestHeavyRetrySpentAutomaticRestartKeeps: an automatic restart leaves
// heavy_retry_spent as it was.
func TestHeavyRetrySpentAutomaticRestartKeeps(t *testing.T) {
	t.Run("ladder step", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.Caps.Tier = map[string]string{"author/anthropic-1": "heavy"} })
		author := e.agented("author", "anthropic", "implement")
		e.exec(`UPDATE tasks SET effort = 'medium', effective_effort = 'medium', heavy_retry_spent = 1, caps = '{"restart":5}' WHERE id = ?`, e.task)
		e.submit(e.work())
		g := e.authorLease(author)
		if g == nil {
			t.Fatal("no work job to lease")
		}
		if ans := e.complete(g, Completion{Result: `{"status":"failed","summary":"could not fix the parser"}`}); ans != AnsOK {
			t.Fatalf("complete the failed work = %s", ans)
		}
		if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || p.RestartClass != restartEscalation {
			t.Fatalf("task_restarted = %+v (%t), want an escalation restart", p, ok)
		}
		if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 1 {
			t.Errorf("heavy_retry_spent after an automatic ladder step = %d, want 1", got)
		}
	})

	t.Run("setup retry", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		e.exec("UPDATE tasks SET heavy_retry_spent = 1 WHERE id = ?", e.task)
		e.submit(e.work())
		g := e.authorLease(author)
		if g == nil {
			t.Fatal("no work job to lease")
		}
		if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
			t.Fatalf("complete the failed setup = %s", ans)
		}
		if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || p.RestartClass != restartSetupRetry {
			t.Fatalf("task_restarted = %+v (%t), want a setup retry", p, ok)
		}
		if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 1 {
			t.Errorf("heavy_retry_spent after a setup retry = %d, want 1", got)
		}
	})
}
