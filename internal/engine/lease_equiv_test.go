package engine

import (
	"database/sql"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/caps"
)

// The lease characterization: one poll evaluates the queue as the polling
// runner and stops at its first lease. These scenarios pin the whole grant,
// the queue rows and the holds that each phase of leaseTx leaves.

func newLeaseEquivEnv(t *testing.T, adjust func(*Config)) *env {
	t.Helper()
	nextLease := 0
	return newEnvCfg(t, func(c *Config) {
		c.NewLeaseID = func(owner int64) (string, error) {
			nextLease++
			return fmt.Sprintf("lease-%d", nextLease), nil
		}
		c.NewLeaseToken = func() (string, error) { return "lease-equiv-foreman-token", nil }
		if adjust != nil {
			adjust(c)
		}
	})
}

// leaseEquivAssertGrant compares every field, including fields whose zero
// value the expected literal leaves implicit.
func leaseEquivAssertGrant(t *testing.T, got, want *LeaseGrant) {
	t.Helper()
	if got == nil || want == nil {
		t.Fatalf("grant = %+v, want %+v", got, want)
	}
	gv, wv := reflect.ValueOf(got).Elem(), reflect.ValueOf(want).Elem()
	typ := gv.Type()
	for i := 0; i < gv.NumField(); i++ {
		if !reflect.DeepEqual(gv.Field(i).Interface(), wv.Field(i).Interface()) {
			t.Errorf("grant %s = %#v, want %#v", typ.Field(i).Name, gv.Field(i).Interface(), wv.Field(i).Interface())
		}
	}
}

func leaseEquivWorkGrant(e *env, job, task, owner int64, leaseID, harness, agentAdapter, agentModel string, timeCap time.Duration, checkTimeout, checkMaxParallel int, harnessConstraint ...string) *LeaseGrant {
	effort := ""
	jobHarness := ""
	if len(harnessConstraint) != 0 {
		jobHarness = harnessConstraint[0]
	}
	if harness == "claude" || harness == "codex" {
		effort = defaultTaskEffort
	}
	return &LeaseGrant{
		JobID:               job,
		LeaseOwner:          owner,
		ProjectID:           e.project,
		TaskID:              task,
		Kind:                KindWork,
		Mode:                ModeFresh,
		Key:                 keyOf(task),
		Prompt:              "the composed prompt",
		LeaseID:             leaseID,
		LeaseExpiresAt:      e.clock.Now().Add(e.eng.cfg.LeaseTTL),
		TimeCap:             timeCap,
		Effort:              effort,
		Harness:             jobHarness,
		Agent:               harness,
		AgentAdapter:        agentAdapter,
		AgentModel:          agentModel,
		RepoURL:             envRepo,
		BaseRef:             "main",
		CheckCmd:            "go test ./...",
		CheckTimeoutMinutes: checkTimeout,
		CheckMaxParallel:    checkMaxParallel,
		Branch:              fmt.Sprintf("%s%d", taskBranchPrefix, task),
		Attempt:             1,
	}
}

func leaseEquivAssertJob(e *env, job int64, status, layer, key string, held bool) {
	e.t.Helper()
	var gotStatus, gotAt, gotLayer, gotKey string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT status, COALESCE(cap_held_at, ''), COALESCE(cap_held_layer, ''), COALESCE(cap_held_key, '') FROM jobs WHERE id = ?`, job).
			Scan(&gotStatus, &gotAt, &gotLayer, &gotKey)
	}); err != nil {
		e.t.Fatalf("read job %d: %v", job, err)
	}
	if gotStatus != status || gotLayer != layer || gotKey != key || (gotAt != "") != held {
		e.t.Errorf("job %d = status %q, hold %q/%q at %q; want status %q, hold %q/%q, stamped %v",
			job, gotStatus, gotLayer, gotKey, gotAt, status, layer, key, held)
	}
}

func TestLeaseEquivForemanPriorityAndWorkerGrants(t *testing.T) {
	foremanCap, workCap := 31*time.Minute, 47*time.Minute
	e := newLeaseEquivEnv(t, func(c *Config) {
		c.ClassCaps = map[Kind]time.Duration{KindForeman: foremanCap, KindWork: workCap}
	})
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "claude")
	e.set(map[string]string{
		SettingLandTarget:       "brigada/landed",
		SettingCheckTimeout:     "7",
		SettingCheckMaxParallel: "3",
	})
	first := e.submit(e.workOn(e.task))
	second := e.submit(e.workOn(e.addTask("{}")))
	turn := e.submit(e.foremanTurn())
	now := e.clock.Now()

	g := e.lease(e.runner1, []string{"claude"}, nil)
	leaseEquivAssertGrant(t, g, &LeaseGrant{
		JobID:               turn.JobID,
		LeaseOwner:          e.runner1,
		ProjectID:           e.project,
		Kind:                KindForeman,
		Mode:                ModeSession,
		Key:                 fmt.Sprintf("foreman:%d", e.project),
		Prompt:              "wake up: events are waiting",
		LeaseID:             "lease-1",
		LeaseExpiresAt:      now.Add(e.eng.cfg.LeaseTTL),
		TimeCap:             foremanCap,
		ForemanToken:        "lease-equiv-foreman-token",
		Agent:               "claude",
		AgentAdapter:        "claude",
		AgentModel:          "sonnet",
		RepoURL:             envRepo,
		BaseRef:             "brigada/landed",
		DefaultBranch:       "main",
		CheckTimeoutMinutes: 7,
		CheckMaxParallel:    3,
		Attempt:             1,
	})
	leaseEquivAssertJob(e, turn.JobID, statusLeased, "", "", false)
	leaseEquivAssertJob(e, first.JobID, statusQueued, "", "", false)
	leaseEquivAssertJob(e, second.JobID, statusQueued, "", "", false)

	g = e.lease(e.runner1, []string{"claude"}, nil)
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, first.JobID, e.task, e.runner1, "lease-2", "claude", "claude", "sonnet", workCap, 7, 3))
	leaseEquivAssertJob(e, first.JobID, statusLeased, "", "", false)
	leaseEquivAssertJob(e, second.JobID, statusQueued, "", "", false)

	g = e.lease(e.runner1, []string{"claude"}, nil)
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, second.JobID, secondTaskID(e, second), e.runner1, "lease-3", "claude", "claude", "sonnet", workCap, 7, 3))
	leaseEquivAssertJob(e, first.JobID, statusLeased, "", "", false)
	leaseEquivAssertJob(e, second.JobID, statusLeased, "", "", false)
}

func secondTaskID(e *env, job SubmitResult) int64 {
	e.t.Helper()
	return e.int("SELECT task_id FROM jobs WHERE id = ?", job.JobID)
}

func TestLeaseEquivRunnerCapPolls(t *testing.T) {
	e := newLeaseEquivEnv(t, func(c *Config) { c.Caps.Runner = limitOf(2) })
	e.exec("UPDATE runners SET max_parallel = 1 WHERE id = ?", e.runner1)
	first := e.submit(e.work())
	heldp := e.workOn(e.addTask("{}"))
	heldp.Labels = []string{"gpu"}
	held := e.submit(heldp)
	other := e.submit(e.workOn(e.addTask("{}")))
	runnerKey := strconv.FormatInt(e.runner1, 10)

	g := e.lease(e.runner1, nil, []string{"gpu"})
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, first.JobID, e.task, e.runner1, "lease-1", "", "", "", 0, defaultCheckTimeoutMinutes, 0))
	leaseEquivAssertJob(e, first.JobID, statusLeased, "", "", false)
	leaseEquivAssertJob(e, held.JobID, statusQueued, "", "", false)
	leaseEquivAssertJob(e, other.JobID, statusQueued, "", "", false)

	if got := e.lease(e.runner1, nil, []string{"gpu"}); got != nil {
		t.Fatalf("second poll leased %+v through the advertised runner cap", got)
	}
	for _, job := range []int64{held.JobID, other.JobID} {
		e.assertHeld(job, caps.LayerRunner)
		leaseEquivAssertJob(e, job, statusQueued, caps.LayerRunner, runnerKey, true)
	}
	if got := e.lease(e.runner1, nil, []string{"gpu"}); got != nil {
		t.Fatalf("third poll leased %+v through the advertised runner cap", got)
	}
	for _, job := range []int64{held.JobID, other.JobID} {
		if layers := e.capHeldLayers(job); len(layers) != 1 || layers[0] != caps.LayerRunner {
			t.Errorf("job %d cap events = %v, want one runner hold", job, layers)
		}
	}

	cross := e.lease(e.runner2, nil, nil)
	otherTask := secondTaskID(e, other)
	leaseEquivAssertGrant(t, cross, leaseEquivWorkGrant(e, other.JobID, otherTask, e.runner2, "lease-2", "", "", "", 0, defaultCheckTimeoutMinutes, 0))
	leaseEquivAssertJob(e, other.JobID, statusLeased, "", "", false)
	e.assertHeld(held.JobID, caps.LayerRunner)
	leaseEquivAssertJob(e, held.JobID, statusQueued, caps.LayerRunner, runnerKey, true)

	if ans := e.complete(g, done()); ans != AnsOK {
		t.Fatalf("complete the first lease: %s", ans)
	}
	last := e.lease(e.runner1, nil, []string{"gpu"})
	heldTask := secondTaskID(e, held)
	leaseEquivAssertGrant(t, last, leaseEquivWorkGrant(e, held.JobID, heldTask, e.runner1, "lease-3", "", "", "", 0, defaultCheckTimeoutMinutes, 0))
	leaseEquivAssertJob(e, first.JobID, statusDone, "", "", false)
	leaseEquivAssertJob(e, held.JobID, statusLeased, "", "", false)
	leaseEquivAssertJob(e, other.JobID, statusLeased, "", "", false)
}

func TestLeaseEquivExcludeAgents(t *testing.T) {
	e := newLeaseEquivEnv(t, nil)
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
	e.seedAgent(e.runner1, "codex", "codex", "gpt-5", "work")
	excluded := e.int("SELECT id FROM agents WHERE runner_id = ? AND harness = 'claude'", e.runner1)
	picked := e.int("SELECT id FROM agents WHERE runner_id = ? AND harness = 'codex'", e.runner1)
	p := e.work()
	p.ExcludeAgents = []int64{excluded}
	job := e.submit(p)

	g := e.leaseAny(e.runner1)
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, job.JobID, e.task, e.runner1, "lease-1", "codex", "codex", "gpt-5", 0, defaultCheckTimeoutMinutes, 0))
	leaseEquivAssertJob(e, job.JobID, statusLeased, "", "", false)
	payload, ok := e.eventPayloadOf(evJobAgentPicked)
	if !ok {
		t.Fatal("no job_agent_picked event")
	}
	if !reflect.DeepEqual(payload.ExcludeAgents, []int64{excluded}) {
		t.Errorf("exclude_agents = %v, want [%d]", payload.ExcludeAgents, excluded)
	}
	wantRemoved := []Removed{{Agent: excluded, Reason: "excluded: failed the attempt"}}
	if !reflect.DeepEqual(payload.Removed, wantRemoved) {
		t.Errorf("removed = %+v, want %+v", payload.Removed, wantRemoved)
	}
	if payload.Agent != picked {
		t.Errorf("picked agent = %d, want %d", payload.Agent, picked)
	}
}

func TestLeaseEquivForemanReservation(t *testing.T) {
	e := newLeaseEquivEnv(t, func(c *Config) {
		c.Caps.Account = map[string]int{"work": 1, "personal": 1}
	})
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "work")
	e.seedAgent(e.runner1, "kimi", "kimi", "k2", "personal")
	e.seedAgent(e.runner2, "claude", "claude", "sonnet", "work")
	fill := e.submit(e.work())
	filling := e.leaseAny(e.runner2)
	if filling == nil || filling.JobID != fill.JobID {
		t.Fatalf("filling lease = %+v, want job %d", filling, fill.JobID)
	}
	olderp := e.workOn(e.addTask("{}"))
	olderp.Harness = "claude"
	older := e.submit(olderp)
	turnp := e.foremanTurn()
	turnp.Harness = "claude"
	turn := e.submit(turnp)
	otherp := e.workOn(e.addTask("{}"))
	otherp.Harness = "kimi"
	other := e.submit(otherp)

	g := e.lease(e.runner1, []string{"claude", "kimi"}, nil)
	otherTask := secondTaskID(e, other)
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, other.JobID, otherTask, e.runner1, "lease-2", "kimi", "kimi", "k2", 0, defaultCheckTimeoutMinutes, 0, "kimi"))
	for _, job := range []int64{turn.JobID, older.JobID} {
		e.assertHeld(job, caps.LayerAccount)
		leaseEquivAssertJob(e, job, statusQueued, caps.LayerAccount, "work", true)
	}
	leaseEquivAssertJob(e, other.JobID, statusLeased, "", "", false)
}

func TestLeaseEquivPauseSkipsWithoutHold(t *testing.T) {
	e := newLeaseEquivEnv(t, nil)
	paused := leaseEquivPausedJob(e)
	active := e.submit(e.work())
	if _, err := e.eng.Pause(e.ctx, e.int("SELECT project_id FROM jobs WHERE id = ?", paused.JobID), PauseOriginUser, "test"); err != nil {
		t.Fatalf("pause project: %v", err)
	}

	g := e.leaseAny(e.runner1)
	leaseEquivAssertGrant(t, g, leaseEquivWorkGrant(e, active.JobID, e.task, e.runner1, "lease-1", "", "", "", 0, defaultCheckTimeoutMinutes, 0))
	leaseEquivAssertJob(e, paused.JobID, statusQueued, "", "", false)
	leaseEquivAssertJob(e, active.JobID, statusLeased, "", "", false)
}

func leaseEquivPausedJob(e *env) SubmitResult {
	e.t.Helper()
	project := e.addProject("https://example.invalid/paused.git")
	plan := e.addPlanState(project, "paused", "active", e.clock.Now())
	task := e.addTaskToPlan(plan, "paused", taskReady)
	p := e.workOn(task)
	p.ProjectID = project
	return e.submit(p)
}

func leaseEquivJobsSnapshot(e *env) [][]*string {
	e.t.Helper()
	var snapshot [][]*string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT * FROM jobs ORDER BY id")
		if err != nil {
			return err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		for rows.Next() {
			values := make([]sql.RawBytes, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			row := make([]*string, len(columns))
			for i, value := range values {
				if value != nil {
					text := string(value)
					row[i] = &text
				}
			}
			snapshot = append(snapshot, row)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatalf("snapshot jobs: %v", err)
	}
	return snapshot
}

func leaseEquivDirect(e *env) (*LeaseGrant, error) {
	e.t.Helper()
	var grant *LeaseGrant
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		var err error
		grant, err = e.eng.leaseTx(tx, e.runner1, nil, nil, e.clock.Now())
		return err
	})
	return grant, err
}

func TestLeaseEquivNoLeaseWritesNothing(t *testing.T) {
	t.Run("empty queue", func(t *testing.T) {
		e := newLeaseEquivEnv(t, nil)
		beforeJobs := leaseEquivJobsSnapshot(e)
		beforeEvents := e.int("SELECT COUNT(*) FROM events")
		grant, err := leaseEquivDirect(e)
		if grant != nil || err != nil {
			t.Fatalf("leaseTx = %+v, %v; want nil, nil", grant, err)
		}
		if after := leaseEquivJobsSnapshot(e); !reflect.DeepEqual(after, beforeJobs) {
			t.Errorf("jobs changed: before %v, after %v", beforeJobs, after)
		}
		if after := e.int("SELECT COUNT(*) FROM events"); after != beforeEvents {
			t.Errorf("events count = %d, want %d", after, beforeEvents)
		}
	})

	t.Run("paused project", func(t *testing.T) {
		e := newLeaseEquivEnv(t, nil)
		job := leaseEquivPausedJob(e)
		if _, err := e.eng.Pause(e.ctx, e.int("SELECT project_id FROM jobs WHERE id = ?", job.JobID), PauseOriginUser, "test"); err != nil {
			t.Fatalf("pause project: %v", err)
		}
		beforeJobs := leaseEquivJobsSnapshot(e)
		beforeEvents := e.int("SELECT COUNT(*) FROM events")
		grant, err := leaseEquivDirect(e)
		if grant != nil || err != nil {
			t.Fatalf("leaseTx = %+v, %v; want nil, nil", grant, err)
		}
		leaseEquivAssertJob(e, job.JobID, statusQueued, "", "", false)
		if after := leaseEquivJobsSnapshot(e); !reflect.DeepEqual(after, beforeJobs) {
			t.Errorf("jobs changed: before %v, after %v", beforeJobs, after)
		}
		if after := e.int("SELECT COUNT(*) FROM events"); after != beforeEvents {
			t.Errorf("events count = %d, want %d", after, beforeEvents)
		}
	})
}
