package engine

import (
	"database/sql"
	"testing"
	"time"
)

func completeLimitOn(e *env, runner, agent int64, harness string, c Completion) {
	e.t.Helper()
	p := e.workHarnessed(harness)
	p.RequireAgent = agent
	e.submit(p)
	g := e.lease(runner, []string{harness}, nil)
	if g == nil {
		e.t.Fatalf("no job leased on agent %d", agent)
	}
	if got := e.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID); got != agent {
		e.t.Fatalf("job %d did not lease on required agent %d", g.JobID, agent)
	}
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete: %s", ans)
	}
}

func coolingModelOf(e *env, id int64) string {
	e.t.Helper()
	return e.str("SELECT cooling_model FROM agents WHERE id = ?", id)
}

// TestModelLimitCoolsOnlyItsLine covers both model limits the Claude errors
// page shows: the short alias and a full model id cool together, another
// model in the quota scope remains eligible, and another scope is untouched.
func TestModelLimitCoolsOnlyItsLine(t *testing.T) {
	for _, tc := range []struct {
		name, failed, full, other, otherTier string
	}{
		{"Opus", "opus", "claude-opus-5-5", "sonnet", "standard"},
		{"Sonnet", "sonnet", "claude-sonnet-4-20250514", "claude-opus-5-5", "heavy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			failed := e.addAgent(e.runner1, "claude", tc.failed, "work")
			full := e.addAgent(e.runner1, "claude", tc.full, "work")
			other := e.addAgent(e.runner1, "claude", tc.other, "work")
			otherScope := e.addAgent(e.runner2, "claude", tc.full, "elsewhere")
			until := e.clock.Now().Add(3 * time.Hour)
			completeLimitOn(e, e.runner1, failed, "claude", Completion{
				Error: "worker CLI failed (limit)", ErrorKind: "limit",
				LimitUntil: until.Format(time.RFC3339), LimitModel: tc.full,
			})
			if payload, ok := e.eventPayloadOf(evAgentCooling); !ok || payload.CoolingModel != tc.failed {
				t.Errorf("agent_cooling payload = %+v (%t), want cooling_model %s", payload, ok, tc.failed)
			}

			for _, id := range []int64{failed, full} {
				if _, _, cool := e.agentState(id); cool != fmtTime(until) || coolingModelOf(e, id) != tc.failed {
					t.Errorf("agent %d cooling = %q/%q, want %s/%s", id, cool, coolingModelOf(e, id), fmtTime(until), tc.failed)
				}
			}
			for _, id := range []int64{other, otherScope} {
				if _, _, cool := e.agentState(id); cool != "" || coolingModelOf(e, id) != "" {
					t.Errorf("unaffected agent %d cooling = %q/%q, want none", id, cool, coolingModelOf(e, id))
				}
			}

			task := e.addTask("{}")
			if tc.otherTier != "standard" {
				e.exec("UPDATE tasks SET effective_tier = ? WHERE id = ?", tc.otherTier, task)
			}
			p := e.workOn(task)
			p.Harness = "claude"
			e.submit(p)
			g := e.lease(e.runner1, []string{"claude"}, nil)
			if g == nil || g.AgentModel != tc.other {
				t.Fatalf("lease after %s limit = %+v, want the remaining model %s", tc.failed, g, tc.other)
			}
		})
	}
}

// TestLimitWithoutAKnownModelCoolsTheWholeScope covers an older runner's
// missing field and an untrusted value alike: both retain whole-scope cooling.
func TestLimitWithoutAKnownModelCoolsTheWholeScope(t *testing.T) {
	for _, tc := range []struct{ name, model string }{{"missing", ""}, {"unknown", "not-a-model"}, {"tier word", "pro"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
			opus := e.addAgent(e.runner1, "claude", "opus", "work")
			until := e.clock.Now().Add(time.Hour)
			completeLimitOn(e, e.runner1, sonnet, "claude", Completion{
				Error: "limit", ErrorKind: "limit", LimitUntil: until.Format(time.RFC3339), LimitModel: tc.model,
			})
			for _, id := range []int64{sonnet, opus} {
				if _, _, cool := e.agentState(id); cool != fmtTime(until) || coolingModelOf(e, id) != "" {
					t.Errorf("agent %d cooling = %q/%q, want whole scope until %s", id, cool, coolingModelOf(e, id), fmtTime(until))
				}
			}
		})
	}
}

// TestWholeScopeLimitMergesWithModelCooling covers both deadline orders: a
// shorter whole-scope limit leaves a later model deadline and mark alone; a
// later one moves the model agents too and clears their marks.
func TestWholeScopeLimitMergesWithModelCooling(t *testing.T) {
	e := newEnv(t)
	opus := e.addAgent(e.runner1, "claude", "opus", "work")
	full := e.addAgent(e.runner1, "claude", "claude-opus-5-5", "work")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
	now := e.clock.Now()
	modelUntil := now.Add(4 * time.Hour)
	shortUntil := now.Add(2 * time.Hour)
	longUntil := now.Add(6 * time.Hour)
	cool := func(agent int64, until time.Time, model string) {
		t.Helper()
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			return e.eng.coolAccountTx(tx, &jobRow{AgentID: agent}, Completion{
				LimitUntil: until.Format(time.RFC3339), LimitModel: model,
			}, now)
		}); err != nil {
			t.Fatalf("cool: %v", err)
		}
	}

	cool(opus, modelUntil, "opus")
	cool(sonnet, shortUntil, "")
	for _, id := range []int64{opus, full} {
		if _, _, cool := e.agentState(id); cool != fmtTime(modelUntil) || coolingModelOf(e, id) != "opus" {
			t.Errorf("agent %d after shorter scope limit = %q/%q, want later Opus cooling kept", id, cool, coolingModelOf(e, id))
		}
	}
	if _, _, cool := e.agentState(sonnet); cool != fmtTime(shortUntil) || coolingModelOf(e, sonnet) != "" {
		t.Errorf("Sonnet after shorter scope limit = %q/%q, want whole-scope cooling", cool, coolingModelOf(e, sonnet))
	}

	cool(sonnet, longUntil, "")
	for _, id := range []int64{opus, full, sonnet} {
		if _, _, cool := e.agentState(id); cool != fmtTime(longUntil) || coolingModelOf(e, id) != "" {
			t.Errorf("agent %d after later scope limit = %q/%q, want %s with no model mark", id, cool, coolingModelOf(e, id), fmtTime(longUntil))
		}
	}
}

// TestModelLimitAlwaysCoolsFailedAgent covers a failed agent whose own model
// does not match the line named in the limit.
func TestModelLimitAlwaysCoolsFailedAgent(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
	opus := e.addAgent(e.runner1, "claude", "opus", "work")
	until := e.clock.Now().Add(time.Hour)
	completeLimitOn(e, e.runner1, sonnet, "claude", Completion{
		Error: "limit", ErrorKind: "limit", LimitUntil: until.Format(time.RFC3339), LimitModel: "opus",
	})
	for _, id := range []int64{sonnet, opus} {
		if _, _, cool := e.agentState(id); cool != fmtTime(until) {
			t.Errorf("agent %d cooling = %q, want %s", id, cool, fmtTime(until))
		}
	}
}

// TestModelCoolingVisibleInStatusAndCapacity checks the stored mark reaches
// both JSON models, while a lapsed deadline exposes no mark.
func TestModelCoolingVisibleInStatusAndCapacity(t *testing.T) {
	e := newEnv(t)
	opus := e.addAgent(e.runner1, "claude", "opus", "work")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
	until := e.clock.Now().Add(time.Hour)
	completeLimitOn(e, e.runner1, opus, "claude", Completion{
		Error: "limit", ErrorKind: "limit", LimitUntil: until.Format(time.RFC3339), LimitModel: "opus",
	})

	status, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status.Cooling) != 1 || status.Cooling[0].ID != opus || status.Cooling[0].CoolingModel != "opus" {
		t.Errorf("status cooling = %+v, want only Opus with its model mark", status.Cooling)
	}
	snap, err := e.eng.Capacity(e.ctx, 0)
	if err != nil {
		t.Fatalf("capacity: %v", err)
	}
	if got := snapAgent(t, snap, opus); got.CoolingModel != "opus" {
		t.Errorf("capacity Opus model = %q, want opus", got.CoolingModel)
	}
	if got := snapAgent(t, snap, sonnet); got.Quota != quotaReady || got.CoolingModel != "" {
		t.Errorf("capacity Sonnet = %+v, want ready with no model mark", got)
	}

	e.exec("UPDATE agents SET cooling_until = ? WHERE id = ?", fmtTime(e.clock.Now().Add(-time.Minute)), opus)
	snap, err = e.eng.Capacity(e.ctx, 0)
	if err != nil {
		t.Fatalf("capacity after lapse: %v", err)
	}
	if got := snapAgent(t, snap, opus); got.Quota != quotaReady || got.CoolingModel != "" {
		t.Errorf("lapsed Opus = %+v, want ready with no model mark", got)
	}
}
