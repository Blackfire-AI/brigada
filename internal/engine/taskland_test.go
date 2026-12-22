package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestTaskLandReadsTheRealStore runs TaskLand over the real schema:
// dependencies, the approving review after the last author job, and the
// author's summary and family.
func TestTaskLandReadsTheRealStore(t *testing.T) {
	e := newEnv(t)
	dep := e.addTask("{}")
	e.exec(`INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)`, e.plan, e.task, dep)
	e.seedAgent(e.runner1, "claude", "claude", "sonnet", "acct")
	agent := e.int(`SELECT id FROM agents WHERE model = 'sonnet'`)
	e.exec(`UPDATE tasks SET state = 'done' WHERE id = ?`, e.task)

	job := func(kind, key, result string, agentID int64) {
		e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, agent_id, result, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'fresh', 'p', 'done', NULLIF(?, 0), ?, ?, ?)`,
			e.project, e.task, kind, key, agentID, result, seedTS, seedTS)
	}
	worker := `{"result":"{\"status\":\"done\",\"summary\":\"did the work\",\"commit_message\":\"feat(x): do it\\n\\nThe body.\"}"}`
	job("work", "w1", worker, agent)
	findings := strings.Repeat("substantive ", 40)
	approve := fmt.Sprintf(`{"result":"{\"verdict\":\"approve\",\"findings\":\"%s\"}"}`, findings)
	job("review", "r1", approve, 0)

	got, err := e.eng.TaskLand(e.ctx, e.task)
	if err != nil || got == nil {
		t.Fatalf("TaskLand: %v, %v", got, err)
	}
	if len(got.Deps) != 1 || got.Deps[0] != dep {
		t.Errorf("deps = %v, want [%d]", got.Deps, dep)
	}
	if !got.Approved {
		t.Errorf("a substantive approve after the last author job must read as approved")
	}
	if got.Summary != "did the work" || got.Family != "claude" || got.Model != "sonnet" {
		t.Errorf("summary/family/model = %q/%q/%q", got.Summary, got.Family, got.Model)
	}
	if want := "feat(x): do it\n\nThe body."; got.CommitMessage != want {
		t.Errorf("commit message = %q, want %q", got.CommitMessage, want)
	}

	// A later author job starts a new cycle: the old approve no longer counts.
	job("fix", "f1", worker, agent)
	got, err = e.eng.TaskLand(e.ctx, e.task)
	if err != nil || got.Approved {
		t.Errorf("an approve before the last author job must not count: %v approved=%v", err, got != nil && got.Approved)
	}

	if none, err := e.eng.TaskLand(e.ctx, 99999); err != nil || none != nil {
		t.Errorf("a missing task reads as nil, got %v, %v", none, err)
	}
}

// TestTaskLandTakesTheNewestUsableCommitMessage: the commit message is
// the newest usable one of any work or fix job, whatever its status
// (§7.1); the summary stays the last done job's.
func TestTaskLandTakesTheNewestUsableCommitMessage(t *testing.T) {
	e := newEnv(t)
	n := 0
	job := func(kind, status, summary, message string) {
		n++
		block, err := json.Marshal(map[string]string{"status": status, "summary": summary, "commit_message": message})
		if err != nil {
			t.Fatal(err)
		}
		stored, err := json.Marshal(map[string]string{"result": string(block)})
		if err != nil {
			t.Fatal(err)
		}
		e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'fresh', 'p', ?, ?, ?, ?)`,
			e.project, e.task, kind, fmt.Sprintf("k%d", n), status, string(stored), seedTS, seedTS)
	}
	check := func(wantMessage, wantSummary string) {
		t.Helper()
		got, err := e.eng.TaskLand(e.ctx, e.task)
		if err != nil || got == nil {
			t.Fatalf("TaskLand: %v, %v", got, err)
		}
		if got.CommitMessage != wantMessage || got.Summary != wantSummary {
			t.Errorf("commit message/summary = %q/%q, want %q/%q", got.CommitMessage, got.Summary, wantMessage, wantSummary)
		}
	}

	job("work", "done", "first", "")
	check("", "first")
	job("fix", "done", "second", "feat: two")
	job("fix", "done", "third", "")
	check("feat: two", "third")
	// A time-capped or failed run whose result parses counts.
	job("fix", "failed", "capped", "feat: capped")
	check("feat: capped", "third")
	job("fix", "done", "fourth", "\n\nno subject")
	check("feat: capped", "fourth")
	job("fix", "done", "fifth", "feat: five")
	check("feat: five", "fifth")
}
