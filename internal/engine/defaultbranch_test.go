package engine

import (
	"fmt"
	"strings"
	"testing"
)

const missingMainErr = `the project's default branch "main" is not on ` + envRepo + `: run ` + "`brigada init`" + ` in the repository to correct it`

func TestMissingDefaultBranchErrorRedactsAndRecognises(t *testing.T) {
	err := &MissingDefaultBranchError{RepoURL: "https://alice:s3cret@example.invalid/org/repo.git?token=abc#frag", Branch: "main"}
	if !IsMissingDefaultBranchError(fmt.Errorf("fetch: %w", err)) {
		t.Fatal("wrapped MissingDefaultBranchError not recognised")
	}
	for _, bad := range []string{"user", "alice", "s3cret", "token=abc", "frag"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error = %q, leaked %q", err, bad)
		}
	}
	if got := err.Error(); got != `the project's default branch "main" is not on https://***@example.invalid/org/repo.git: run `+"`brigada init`"+` in the repository to correct it` {
		t.Errorf("error = %q", got)
	}
	if branch, ok := MissingDefaultBranchName("prepare the foreman checkout: " + err.Error()); !ok || branch != "main" {
		t.Errorf("MissingDefaultBranchName = %q, %t; want main, true", branch, ok)
	}
	for _, other := range []string{
		"fetch main: exit 128: fatal: couldn't find remote ref refs/heads/main",
		`the project's default branch "main" is not on https://example.invalid/r.git`,
	} {
		if _, ok := MissingDefaultBranchName(other); ok {
			t.Errorf("MissingDefaultBranchName(%q) matched non-missing text", other)
		}
	}
}

func TestLandEnvClassMissingDefaultBranch(t *testing.T) {
	for _, msg := range []string{
		missingMainErr,
		"prepare the foreman checkout: " + missingMainErr,
		`the project's default branch "main" is not on https://tls.example.invalid/brigada.git: run ` + "`brigada init`" + ` in the repository to correct it`,
	} {
		if got := landEnvClass("", msg); got != "remote" {
			t.Errorf("landEnvClass(%q) = %q, want remote", msg, got)
		}
	}
}

func TestSyncMissingDefaultBranchNeedsYou(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingLandTarget: "master"})
	if _, err := e.eng.CreatePlan(e.ctx, e.project, "missing default", []PlanTask{
		{Name: "root", Spec: "the work", Class: "answer"},
	}); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	last := len(infraRetryDelays) - 1
	for i := 0; i < 6; i++ {
		want := infraRetryDelays[min(i, last)]
		if got := e.syncAttempt(Completion{Error: missingMainErr}); got != want {
			t.Fatalf("failure %d: delay = %s, want %s", i+1, got, want)
		}
		items := e.syncNeedsYou()
		if len(items) != 1 {
			t.Fatalf("after failure %d: sync needs-you entries = %+v, want exactly 1", i+1, items)
		}
		it := items[0]
		if it.Kind != "project" || it.ID != e.project || it.State != "default_branch_missing" {
			t.Errorf("entry = %+v, want kind project, id %d, state default_branch_missing", it, e.project)
		}
		for _, want := range []string{`"main"`, "`brigada init`"} {
			if !strings.Contains(it.Reason, want) {
				t.Errorf("entry reason = %q, want it to name %s", it.Reason, want)
			}
		}
		e.waitOutSync(want)
	}
}

func TestSyncMissingDefaultBranchCounterCaseAndClears(t *testing.T) {
	t.Run("unreachable remote has no entry", func(t *testing.T) {
		e := landTargetEnv(t)
		e.set(map[string]string{SettingLandTarget: "master"})
		if _, err := e.eng.CreatePlan(e.ctx, e.project, "unreachable", []PlanTask{
			{Name: "root", Spec: "the work", Class: "answer"},
		}); err != nil {
			t.Fatalf("create plan: %v", err)
		}
		for i := range 3 {
			if got := e.syncAttempt(unreachable); got != infraRetryDelays[i] {
				t.Fatalf("unreachable failure %d: delay = %s, want %s", i+1, got, infraRetryDelays[i])
			}
			if items := e.syncNeedsYou(); len(items) != 0 {
				t.Fatalf("unreachable remote raised sync needs-you entries: %+v", items)
			}
			e.waitOutSync(infraRetryDelays[i])
		}
	})

	newFailedSync := func(t *testing.T) *env {
		t.Helper()
		e := landTargetEnv(t)
		e.set(map[string]string{SettingLandTarget: "master"})
		if _, err := e.eng.CreatePlan(e.ctx, e.project, "clears", []PlanTask{
			{Name: "root", Spec: "the work", Class: "answer"},
		}); err != nil {
			t.Fatalf("create plan: %v", err)
		}
		e.syncAttempt(Completion{Error: missingMainErr})
		if items := e.syncNeedsYou(); len(items) != 1 {
			t.Fatalf("sync needs-you after missing branch failure = %+v, want 1", items)
		}
		return e
	}

	t.Run("a later sync settles", func(t *testing.T) {
		e := newFailedSync(t)
		e.waitOutSync(infraRetryDelays[0])
		if got := e.syncAttempt(Completion{Result: `{"outcome":"current"}`}); got != 0 {
			t.Fatalf("settled sync re-queued with delay %s", got)
		}
		if items := e.syncNeedsYou(); len(items) != 0 {
			t.Errorf("entry stayed after a settled sync: %+v", items)
		}
	})

	t.Run("the recorded default branch is another one", func(t *testing.T) {
		e := newFailedSync(t)
		e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
		if items := e.syncNeedsYou(); len(items) != 0 {
			t.Errorf("entry stayed after the default branch changed: %+v", items)
		}
	})

	t.Run("the project no longer has a land target off its default branch", func(t *testing.T) {
		e := newFailedSync(t)
		e.set(map[string]string{SettingLandTarget: ""})
		if items := e.syncNeedsYou(); len(items) != 0 {
			t.Errorf("entry stayed after land_target cleared: %+v", items)
		}
		e.set(map[string]string{SettingLandTarget: "master"})
		if items := e.syncNeedsYou(); len(items) != 1 {
			t.Errorf("entry did not return when land_target was set back off main: %+v", items)
		}
	})
}

func TestLandMissingDefaultBranchIsRemoteCauseAndRetryable(t *testing.T) {
	check := func(t *testing.T, e *env, t1, t2 int64) {
		t.Helper()
		wantCause := "remote:" + envRepo
		for _, task := range []int64{t1, t2} {
			if got := e.str("SELECT land_env_cause FROM tasks WHERE id = ?", task); got != wantCause {
				t.Errorf("task %d cause = %q, want %q", task, got, wantCause)
			}
		}
		if got := e.countEvents(evLandEnvFailed); got != 1 {
			t.Errorf("land_env_failed events = %d, want 1", got)
		}
		res, err := e.eng.RetryLanding(e.ctx, e.project, t1)
		if err != nil || res.Outcome != LandRetryQueued {
			t.Fatalf("RetryLanding = %+v (%v), want queued once the branch is corrected", res, err)
		}
		if got := e.str("SELECT state FROM tasks WHERE id = ?", t1); got != taskDone {
			t.Errorf("retried task state = %q, want done", got)
		}
	}

	t.Run("single", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("missing-author", "anthropic", "implement")
		reviewer := e.agented("missing-reviewer", "google", "implement", "review")
		t1, t2 := e.task, e.addTask("{}")
		e.setSettings(`{"land_batch_max":1}`)
		for _, task := range []int64{t1, t2} {
			e.runTaskToDone(task, author, reviewer)
			g := e.leaseGit(author)
			if g == nil || g.Kind != KindLand || g.TaskID != task {
				t.Fatalf("the land job of task %d = %+v", task, g)
			}
			if ans := e.complete(g, Completion{Error: missingMainErr}); ans != AnsOK {
				t.Fatalf("complete the land job of task %d: %s", task, ans)
			}
		}
		check(t, e, t1, t2)
	})

	t.Run("batch", func(t *testing.T) {
		e, tasks, blocker := landBatchEnv(t)
		if ans, err := e.eng.Cancel(e.ctx, blocker); err != nil || ans != AnsOK {
			t.Fatalf("cancel the stand-in batch: %s, %v", ans, err)
		}
		e.formBatch()
		g := e.leaseGit(e.runner1)
		if g == nil || !g.LandBatch {
			t.Fatalf("leased %+v, want the batch grant", g)
		}
		if ans := e.complete(g, batchResult(t, missingMainErr)); ans != AnsOK {
			t.Fatalf("complete the batch: %s", ans)
		}
		check(t, e, tasks[0], tasks[1])
	})
}
