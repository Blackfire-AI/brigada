package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The tests of the warning for a task that never lands but changed files
// (§6.2, §10): the task_changed_never_lands event, its needs-you line,
// the done report and the one wake.

// doneWith is a passing done result on branch with extra result fields,
// such as `"changed_paths":["a.go"]`; "" adds none.
func doneWith(branch, extra string) Completion {
	c := doneOn(branch, passCheck)
	if extra != "" {
		c.Result = strings.Replace(c.Result, `"status":"done"`, `"status":"done",`+extra, 1)
	}
	return c
}

// changedLine returns the task's changed-but-never-lands needs-you line,
// if status shows one.
func (e *env) changedLine(task int64) (NeedsYouItem, bool) {
	e.t.Helper()
	info, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	for _, it := range info.NeedsYou {
		if it.Kind == "task" && it.ID == task && strings.Contains(it.Reason, "never lands") {
			return it, true
		}
	}
	return NeedsYouItem{}, false
}

func (e *env) changedEvents(task int64) int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND task_id = ?", evTaskChangedNeverLands, task)
}

// answerPlan creates a plan of one answer task and leases its work.
func (e *env) answerPlan(author int64) (plan, task int64, g *LeaseGrant) {
	e.t.Helper()
	res := e.createPlan([]PlanTask{{Name: "ask", Title: "the question", Class: "answer", Spec: "answer the question"}})
	task = res.Tasks[0].TaskID
	g = e.leaseAny(author)
	if g == nil || g.TaskID != task {
		e.t.Fatalf("lease = %+v, want the answer task's work", g)
	}
	return res.PlanID, task, g
}

// assertNoChangedWarning: no event, no line, and the done report names
// nothing.
func (e *env) assertNoChangedWarning(task int64) {
	e.t.Helper()
	if state := e.str("SELECT state FROM tasks WHERE id = ?", task); state != taskDone {
		e.t.Fatalf("task state = %q, want done", state)
	}
	if n := e.changedEvents(task); n != 0 {
		e.t.Errorf("%s events = %d, want none", evTaskChangedNeverLands, n)
	}
	if it, ok := e.changedLine(task); ok {
		e.t.Errorf("needs-you line = %+v, want none", it)
	}
	if p, ok := e.eventPayloadOf(evPlanDone); ok && strings.Contains(p.Reason, "never lands") {
		e.t.Errorf("plan_done report = %q, want no changed-files warning", p.Reason)
	}
}

// TestAnswerDoneWithChangedPathsWarns: an answer task whose done result
// carries changed paths gets one event, one needs-you line naming the
// task, class, branch and count, its name in the done report, and one
// foreman wake.
func TestAnswerDoneWithChangedPathsWarns(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement", "answer")
	_, task, g := e.answerPlan(author)
	wakes := e.foremanWakesToday()
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go","docs/b.md"]`)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", task); state != taskDone {
		t.Fatalf("task state = %q, want done", state)
	}
	if n := e.changedEvents(task); n != 1 {
		t.Fatalf("%s events = %d, want one", evTaskChangedNeverLands, n)
	}
	p, _ := e.taskEvent(task, evTaskChangedNeverLands)
	if p.Class != "answer" || p.Branch != g.Branch || p.Count != 2 {
		t.Errorf("event = class %q branch %q count %d, want answer, %q, 2", p.Class, p.Branch, p.Count, g.Branch)
	}
	want := fmt.Sprintf("task %d (class answer) changed 2 paths on branch %s; answer never lands", task, g.Branch)
	info, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	var lines int
	for _, it := range info.NeedsYou {
		if it.Kind == "task" && it.ID == task {
			lines++
			if it.Reason != want || it.State != taskDone {
				t.Errorf("needs-you line = %q (state %s), want %q on a done task", it.Reason, it.State, want)
			}
		}
	}
	if lines != 1 {
		t.Errorf("needs-you lines of the task = %d, want one", lines)
	}
	done, ok := e.eventPayloadOf(evPlanDone)
	if !ok || !strings.Contains(done.Reason, want) {
		t.Errorf("plan_done report = %q (%t), want it to name %q", done.Reason, ok, want)
	}
	if strings.Contains(done.Reason, "all tasks landed") {
		t.Errorf("plan_done report = %q, want no claim that all landed", done.Reason)
	}
	if got := e.foremanWakesToday() - wakes; got != 1 {
		t.Errorf("foreman wakes = %d, want one", got)
	}
	if n := e.int(`SELECT COUNT(*) FROM foreman_inbox i JOIN events ev ON ev.id = i.event_id
		WHERE ev.kind = ? AND ev.task_id = ?`, evTaskChangedNeverLands, task); n != 1 {
		t.Errorf("inbox rows of the warning = %d, want one", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind IN ('review', 'land')", task); n != 0 {
		t.Errorf("review and land jobs = %d, want none: nothing lands", n)
	}
	if n := e.int("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", task); n != 0 {
		t.Errorf("land holds = %d, want none: nothing is held", n)
	}
}

// TestStoredUnknownClassDoneWithChangedPathsWarns: a task of a stored
// class outside the table is warned of under its own class name.
func TestStoredUnknownClassDoneWithChangedPathsWarns(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement", "answer")
	_, task, g := e.answerPlan(author)
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", task)
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go"]`)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	want := fmt.Sprintf("task %d (class spike) changed 1 path on branch %s; spike never lands", task, g.Branch)
	if it, ok := e.changedLine(task); !ok || it.Reason != want {
		t.Errorf("needs-you line = %q (%t), want %q", it.Reason, ok, want)
	}
}

// TestChangedWarningNeedsThisResultsPaths: no warning for a result whose
// only commit is the runner's stamp (an empty changed_paths), for a
// result that names no paths at all (the runner could not read them), or
// for a stale tasks.changed_paths an earlier round left.
func TestChangedWarningNeedsThisResultsPaths(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		stale bool
	}{
		"the stamp commit only":            {extra: `"changed_paths":[]`},
		"no paths and not unchanged":       {extra: ""},
		"no paths, unchanged false":        {extra: `"unchanged":false`},
		"a stale column, a result of none": {extra: "", stale: true},
		"a stale column, an empty result":  {extra: `"changed_paths":[]`, stale: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement", "answer")
			_, task, g := e.answerPlan(author)
			if tc.stale {
				e.exec(`UPDATE tasks SET changed_paths = '["old.go"]' WHERE id = ?`, task)
			}
			wakes := e.foremanWakesToday()
			if ans := e.complete(g, doneWith(g.Branch, tc.extra)); ans != AnsOK {
				t.Fatalf("complete: %s", ans)
			}
			e.assertNoChangedWarning(task)
			// The plan's own done wakes the foreman, as it always did.
			if got := e.foremanWakesToday() - wakes; got != 1 {
				t.Errorf("foreman wakes = %d, want the plan's done alone", got)
			}
		})
	}
}

// TestImplementDoneNeverWarnsOfChangedPaths: an implement task lands, so
// its changed paths warn of nothing.
func TestImplementDoneNeverWarnsOfChangedPaths(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	res := e.createPlan([]PlanTask{{Name: "lib", Title: "the lib", Spec: "write the lib"}})
	task := res.Tasks[0].TaskID
	g := e.leaseAny(author)
	if g == nil || g.TaskID != task {
		t.Fatalf("lease = %+v, want the task's work", g)
	}
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go"]`)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	e.approveReview(reviewer)
	e.assertNoChangedWarning(task)
}

// TestChangedLineOutlivesItsPlan: a one-task answer plan closes in the
// transaction of the task's done, and the line stays in the needs-you
// queue: until 7 days after the done, or until the task is retired.
func TestChangedLineOutlivesItsPlan(t *testing.T) {
	setup := func(t *testing.T) (*env, int64) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement", "answer")
		plan, task, g := e.answerPlan(author)
		if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go"]`)); ans != AnsOK {
			t.Fatalf("complete: %s", ans)
		}
		if state := e.str("SELECT state FROM plans WHERE id = ?", plan); state != planDone {
			t.Fatalf("plan state = %q, want done", state)
		}
		if _, ok := e.changedLine(task); !ok {
			t.Fatal("no needs-you line after the plan closed")
		}
		return e, task
	}
	t.Run("gone 7 days after the done", func(t *testing.T) {
		e, task := setup(t)
		e.clock.Advance(changedNeverLandsKeep - time.Second)
		if _, ok := e.changedLine(task); !ok {
			t.Error("the line is gone before 7 days passed")
		}
		e.clock.Advance(time.Second)
		if it, ok := e.changedLine(task); ok {
			t.Errorf("needs-you line = %+v, want none 7 days after the done", it)
		}
		if state := e.str("SELECT state FROM tasks WHERE id = ?", task); state != taskDone {
			t.Errorf("task state = %q, want done: the end of the line writes nothing", state)
		}
	})
	t.Run("gone once retired", func(t *testing.T) {
		e, task := setup(t)
		if _, err := e.eng.Retire(e.ctx, e.project, []int64{task}, "the changes are not wanted", "user"); err != nil {
			t.Fatalf("retire: %v", err)
		}
		if it, ok := e.changedLine(task); ok {
			t.Errorf("needs-you line = %+v, want none once the task is retired", it)
		}
	})
}

// TestChangedLineFollowsTheLatestDone: the one way a done task that never
// lands runs again is the stale-base rule (issue #124). The answer task
// stacked on an implement dependency ends done with changed paths; the
// dependency is restarted and finishes again, the sweep parks the answer
// task — its line gives way to the needs_foreman entry — and the restarted
// answer task's done result carries no paths, so the line stays gone.
func TestChangedLineFollowsTheLatestDone(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement", "answer")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	res := e.createPlan([]PlanTask{
		{Name: "lib", Title: "the lib", Spec: "write the lib"},
		{Name: "ask", Title: "the question", Class: "answer", Spec: "read the lib and answer", Deps: []string{"lib"}},
	})
	lib, ask := res.Tasks[0].TaskID, res.Tasks[1].TaskID

	g := e.leaseAny(author)
	if g == nil || g.TaskID != lib {
		t.Fatalf("lease = %+v, want lib's work", g)
	}
	if ans := e.complete(g, doneOn(branchOf(lib), passCheck)); ans != AnsOK {
		t.Fatalf("complete lib: %s", ans)
	}
	e.approveReview(reviewer)
	g = e.leaseAny(author)
	if g == nil || g.TaskID != ask {
		t.Fatalf("lease = %+v, want the answer task's work", g)
	}
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go","b.go"]`)); ans != AnsOK {
		t.Fatalf("complete the answer task: %s", ans)
	}
	want := fmt.Sprintf("task %d (class answer) changed 2 paths on branch %s; answer never lands", ask, g.Branch)
	if it, ok := e.changedLine(ask); !ok || it.Reason != want {
		t.Fatalf("needs-you line = %q (%t), want %q", it.Reason, ok, want)
	}

	// The dependency is reopened: its landing conflicts, it parks, and
	// the foreman restarts it onto -r1, where it finishes again.
	lg := e.leaseGit(author)
	if lg == nil || lg.TaskID != lib || lg.Kind != KindLand {
		t.Fatalf("lease = %+v, want lib's land job", lg)
	}
	if ans := e.complete(lg, Completion{Result: `{"target_branch":"main","commit":"","check_passed":false,"conflict_files":["a.go"]}`}); ans != AnsOK {
		t.Fatalf("fail lib's landing: %s", ans)
	}
	if _, err := e.eng.RestartTask(e.ctx, e.project, lib, "rebase onto the new head"); err != nil {
		t.Fatalf("restart lib: %v", err)
	}
	r1 := fmt.Sprintf("brigada/task-%d-r1", lib)
	g = e.leaseAny(author)
	if g == nil || g.TaskID != lib || g.Branch != r1 {
		t.Fatalf("lease = %+v, want lib's restarted work on %s", g, r1)
	}
	if ans := e.complete(g, doneOn(r1, passCheck)); ans != AnsOK {
		t.Fatalf("complete the restarted lib: %s", ans)
	}
	e.approveReview(reviewer)

	// The sweep parked the answer task: the line is hidden and the
	// needs_foreman entry stands in its place.
	if state := e.str("SELECT state FROM tasks WHERE id = ?", ask); state != taskNeedsForeman {
		t.Fatalf("answer task state after lib's rebuild = %q, want needs_foreman", state)
	}
	if it, ok := e.changedLine(ask); ok {
		t.Errorf("needs-you line = %+v, want none while the task is parked", it)
	}
	if it, ok := e.needsYouTask(ask); !ok || it.State != taskNeedsForeman || !strings.Contains(it.Reason, "superseded") {
		t.Errorf("needs-you entry = %+v (%t), want the needs_foreman park on the stale base", it, ok)
	}

	// The foreman's restart runs it again; its new done carries no paths.
	if _, err := e.eng.RestartTask(e.ctx, e.project, ask, "rebuild on the reworked lib"); err != nil {
		t.Fatalf("restart the answer task: %v", err)
	}
	if it, ok := e.changedLine(ask); ok {
		t.Errorf("needs-you line = %+v, want none while the task runs again", it)
	}
	g = e.leaseAny(author)
	if g == nil || g.TaskID != ask {
		t.Fatalf("lease = %+v, want the answer task's restarted work", g)
	}
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":[]`)); ans != AnsOK {
		t.Fatalf("complete the restarted answer task: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", ask); state != taskDone {
		t.Fatalf("answer task state = %q, want done", state)
	}
	if it, ok := e.changedLine(ask); ok {
		t.Errorf("needs-you line = %+v, want none: the latest done warned of nothing", it)
	}
	if n := e.changedEvents(ask); n != 1 {
		t.Errorf("%s events = %d, want the first done's alone", evTaskChangedNeverLands, n)
	}
}

// TestDoneReportNamesChangedTaskAfterTheLineEnded: the 7-day end is the
// needs-you line's alone. A plan that closes more than 7 days after the
// answer task ended done with changed paths still names it in its done
// report.
func TestDoneReportNamesChangedTaskAfterTheLineEnded(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement", "answer")
	res := e.createPlan([]PlanTask{
		{Name: "ask", Title: "the question", Class: "answer", Spec: "answer the question"},
		{Name: "later", Title: "the later question", Class: "answer", Spec: "answer the later question", Deps: []string{"ask"}},
	})
	ask, later := res.Tasks[0].TaskID, res.Tasks[1].TaskID
	g := e.leaseAny(author)
	if g == nil || g.TaskID != ask {
		t.Fatalf("lease = %+v, want the first answer task's work", g)
	}
	if ans := e.complete(g, doneWith(g.Branch, `"changed_paths":["a.go"]`)); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	want := fmt.Sprintf("task %d (class answer) changed 1 path on branch %s; answer never lands", ask, g.Branch)
	if state := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); state == planDone {
		t.Fatal("the plan closed with a task still to run")
	}

	e.clock.Advance(changedNeverLandsKeep + 48*time.Hour)
	if it, ok := e.changedLine(ask); ok {
		t.Errorf("needs-you line = %+v, want none 9 days after the done", it)
	}
	g = e.leaseAny(author)
	if g == nil || g.TaskID != later {
		t.Fatalf("lease = %+v, want the later task's work", g)
	}
	if ans := e.complete(g, doneWith(g.Branch, "")); ans != AnsOK {
		t.Fatalf("complete the later task: %s", ans)
	}
	if state := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); state != planDone {
		t.Fatalf("plan state = %q, want done", state)
	}
	done, ok := e.eventPayloadOf(evPlanDone)
	if !ok || !strings.Contains(done.Reason, want) {
		t.Errorf("plan_done report = %q (%t), want it to name %q", done.Reason, ok, want)
	}
	if strings.Contains(done.Reason, fmt.Sprintf("task %d (class", later)) {
		t.Errorf("plan_done report = %q, want the later task unnamed: its done changed nothing", done.Reason)
	}
}
