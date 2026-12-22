package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// seedPlan creates a plan with the setting off, then restores it: its
// first task is ready with a work job, "b" waits on it, pending, with f
// applied. It returns the plan and b's id.
func (ie *issueEnv) seedPlan(f func(*PlanTask)) (plan, b int64) {
	ie.t.Helper()
	on := ie.int("SELECT COALESCE(json_extract(settings, '$.require_issue'), 0) FROM projects WHERE id = ?", ie.project) != 0
	ie.setRequireIssue(false)
	res := ie.createPlan([]PlanTask{issueTask("a", nil), issueTask("b", func(p *PlanTask) {
		p.Deps = []string{"a"}
		if f != nil {
			f(p)
		}
	})})
	ie.setRequireIssue(on)
	return res.PlanID, res.Tasks[1].TaskID
}

// rows is the content of the tables an amendment writes, so a refused
// one shows every row it left changed, not only their number.
func (ie *issueEnv) rows() string {
	ie.t.Helper()
	var b strings.Builder
	if err := ie.st.View(ie.ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"plans", "tasks", "task_deps", "jobs", "foreman_inbox"} {
			rows, err := tx.Query("SELECT * FROM " + table + " ORDER BY rowid")
			if err != nil {
				return err
			}
			cols, err := rows.Columns()
			if err != nil {
				rows.Close()
				return err
			}
			for rows.Next() {
				vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					rows.Close()
					return err
				}
				fmt.Fprintln(&b, table, vals)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()
		}
		return nil
	}); err != nil {
		ie.t.Fatalf("read the rows: %v", err)
	}
	return b.String()
}

// amendRefused runs a plan_amend expected to be refused with want, after
// reads forge reads, and checks it left one issue_check_refused event
// naming the plan and nothing else. change, when not nil, is what a hook
// does to the store during the call: the rows are compared from its end.
func (ie *issueEnv) amendRefused(plan int64, am PlanAmendment, want string, reads int32, change func()) {
	ie.t.Helper()
	before, counts := ie.rows(), ie.counts()
	if change != nil {
		hook := func() {
			ie.eng.issueBeforeTx, ie.eng.issueBeforePass2 = nil, nil
			change()
			before, counts = ie.rows(), ie.counts()
		}
		if reads < 0 { // in the window before the single transaction
			ie.eng.issueBeforeTx, reads = hook, 0
		} else {
			ie.eng.issueBeforePass2 = hook
		}
	}
	events := len(ie.refusedEvents())
	ie.calls.Store(0)
	res, err := ie.eng.AmendPlan(ie.ctx, ie.project, plan, am)
	if err == nil || err.Error() != want {
		ie.t.Errorf("amend = %v\nwant %s", err, want)
	}
	if err != nil && (!errors.Is(err, ErrIssueRequired) || errors.Is(err, ErrIssueRead)) {
		ie.t.Errorf("err %v is not ErrIssueRequired alone", err)
	}
	if res.PlanID != 0 || len(res.Added)+len(res.Respecced) != 0 {
		ie.t.Errorf("a refused amend answered %+v", res)
	}
	if n := ie.calls.Load(); n != reads {
		ie.t.Errorf("%d forge reads, want %d", n, reads)
	}
	if after := ie.rows(); after != before {
		ie.t.Errorf("the refused amend changed rows:\n%s\nwas:\n%s", after, before)
	}
	after := ie.counts()
	counts["events"]++
	for table, n := range after {
		if counts[table] != n {
			ie.t.Errorf("table %s: %d rows, want %d", table, n, counts[table])
		}
	}
	got := ie.refusedEvents()
	if len(got) != events+1 {
		ie.t.Fatalf("issue_check_refused events = %d, want %d", len(got), events+1)
	}
	p := got[len(got)-1]
	if p.Caller != issueCallerPlanAmend || p.Plan != plan || p.Reason == "" || (p.TaskLabel != "" && strings.TrimPrefix(want, p.TaskLabel+": ") != p.Reason) {
		ie.t.Errorf("event = %+v, want the refusal of plan %d", p, plan)
	}
}

// amended runs a plan_amend expected to pass, with reads forge reads.
func (ie *issueEnv) amended(plan int64, am PlanAmendment, reads int32) AmendPlanResult {
	ie.t.Helper()
	ie.calls.Store(0)
	res, err := ie.eng.AmendPlan(ie.ctx, ie.project, plan, am)
	if err != nil {
		ie.t.Fatalf("amend: %v", err)
	}
	if n := ie.calls.Load(); n != reads {
		ie.t.Errorf("%d forge reads, want %d", n, reads)
	}
	return res
}

func respecB(f func(*PlanRespec)) PlanAmendment {
	rs := PlanRespec{Task: "b", Spec: "work for b, again"}
	if f != nil {
		f(&rs)
	}
	return PlanAmendment{Respec: []PlanRespec{rs}}
}

func addTask(f func(*PlanTask)) PlanAmendment {
	return PlanAmendment{Add: []PlanTask{issueTask("fix-flaky", f)}}
}

// noneNamedB is the none-named refusal of the pending task b, which a
// respec names by its id.
func noneNamedB(b int64) string {
	return strings.Replace(noneNamedGH, `task 1 "fix-flaky"`, issueTaskLabel(int(b), "b"), 1)
}

// TestRequireIssueAmend (acceptance 6, 12, 25): an added task, and a
// respec that leaves no issue named, are refused with nothing changed and
// one event naming the plan; a respec reads a number it newly names, and
// one that touches none of the three lists reads nothing.
func TestRequireIssueAmend(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.answer(57, nil, fmt.Errorf("%w (gh: Not Found)", ErrIssueNotFound))
	ie.answer(12, &Issue{Number: 12, State: "closed"}, nil)
	ie.answer(31, &Issue{Number: 31, State: "open", PullRequest: true}, nil)
	plan, b := ie.seedPlan(func(p *PlanTask) { p.Refs, p.Closes = []int64{7}, []int64{8} })

	ie.amendRefused(plan, addTask(nil), noneNamedGH, 0, nil)
	for n, why := range map[int]string{
		57: "issue 57 does not exist on the project's tracker",
		12: "issue 12 is closed: name an open issue",
		31: "31 is a pull request, not an issue",
	} {
		ie.amendRefused(plan, addTask(func(p *PlanTask) { p.Refs = []int64{int64(n)} }), `task 1 "fix-flaky": `+why, 1, nil)
		ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{int64(n)} }), issueTaskLabel(int(b), "b")+": "+why, 1, nil)
	}
	// What a refused amendment would have done besides is not done.
	ie.amendRefused(plan, PlanAmendment{
		Add:    []PlanTask{issueTask("fix-flaky", nil)},
		Cancel: []PlanCancel{{Task: "a", Reason: "no"}, {Task: "b"}},
	}, noneNamedGH, 0, nil)

	ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.Refs, rs.Closes = []int64{}, []int64{} }), noneNamedB(b), 0, nil)
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{} }), 0) // closes still names 8
	ie.amended(plan, respecB(nil), 0)
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.Refs, rs.Closes = []int64{9}, []int64{} }), 1)

	// Only the qualified line names an issue, then it is gone.
	ie.amended(plan, respecB(func(rs *PlanRespec) {
		rs.Refs, rs.CommitLines = []int64{}, []string{"Refs ACME/widget#10"}
	}), 1)
	ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"Refs other/widget#10"} }), noneNamedB(b), 0, nil)
	ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{} }), noneNamedB(b), 0, nil)

	// Exempt classes, and the open number through an add.
	ie.amended(plan, PlanAmendment{Add: []PlanTask{
		issueTask("rev", func(p *PlanTask) { p.Class = "review" }),
		issueTask("ans", func(p *PlanTask) { p.Class = "answer" }),
	}}, 0)
	if res := ie.amended(plan, addTask(func(p *PlanTask) { p.CommitLines = []string{"Closes acme/widget#5"} }), 1); len(res.Added) != 1 || res.Added[0].JobID == 0 {
		t.Errorf("amend = %+v, want one added task with its job", res)
	}
	if n := ie.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanAmended); n != 6 {
		t.Errorf("plan_amended events = %d, want one for each of the 6 accepted", n)
	}

	// A pending review or answer task is exempt on a respec too.
	ie.exec("UPDATE tasks SET class = 'review' WHERE id = ?", b)
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{} }), 0)
}

// TestRequireIssueAmendReadsNewNumbersOnly (acceptance 6b): a respec
// sends the forge only the numbers the stored lists did not name, so a
// task whose issue closed since still takes one.
func TestRequireIssueAmendReadsNewNumbersOnly(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.answer(12, &Issue{Number: 12, State: "closed"}, nil)
	plan, b := ie.seedPlan(func(p *PlanTask) { p.Refs = []int64{12} })
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"Reviewed-by: the team", "Refs acme/widget#12"} }), 0)
	// 12 answers closed: reading it would refuse the call.
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{12, 13} }), 1)
	if got := ie.str("SELECT refs FROM tasks WHERE id = ?", b); got != "[12,13]" {
		t.Errorf("refs = %s", got)
	}
}

// TestRequireIssueAmendRetro: a respec of a pending retro collects with
// the retro's rule — a Closes line names nothing — and refuses in its words.
func TestRequireIssueAmendRetro(t *testing.T) {
	ie := newIssueEnv(t, true)
	plan, b := ie.seedPlan(func(p *PlanTask) { p.CommitLines = []string{"Closes acme/widget#7"} })
	ie.exec("UPDATE tasks SET retro = 1 WHERE id = ?", b)
	ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"Closes acme/widget#7"} }),
		issueTaskLabel(int(b), "b")+`: require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line "Refs acme/widget#n" for this project's repository acme/widget; a retro takes no closes, and a "Closes ..." line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`, 0, nil)
	// The stored Closes line named nothing for a retro, so 7 is new.
	ie.amended(plan, respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"Refs acme/widget#7"} }), 1)
}

// TestRequireIssueAmendOff (acceptance 9): with the setting off an add
// and a respec naming no issue pass as before, with no read and no event.
func TestRequireIssueAmendOff(t *testing.T) {
	ie := newIssueEnv(t, false)
	plan, _ := ie.seedPlan(func(p *PlanTask) { p.Refs = []int64{7} })
	am := respecB(func(rs *PlanRespec) { rs.Refs, rs.Closes, rs.CommitLines = []int64{}, []int64{}, []string{} })
	am.Add = []PlanTask{issueTask("fix-flaky", nil)}
	if res := ie.amended(plan, am, 0); len(res.Added) != 1 || len(res.Respecced) != 1 || res.Added[0].JobID == 0 {
		t.Errorf("amend = %+v", res)
	}
	if n := len(ie.refusedEvents()); n != 0 {
		t.Errorf("issue_check_refused events = %d", n)
	}
}

// TestRequireIssueAmendCallAgain (acceptance 10, 10d, 10e): the setting
// flipped, or a respecced task's row changed, between the passes refuses
// with 'call again' and changes nothing.
func TestRequireIssueAmendCallAgain(t *testing.T) {
	seed := func(t *testing.T, on bool) (*issueEnv, int64, int64) {
		ie := newIssueEnv(t, on)
		plan, b := ie.seedPlan(func(p *PlanTask) { p.Refs = []int64{7} })
		return ie, plan, b
	}
	t.Run("the setting off", func(t *testing.T) {
		ie, plan, _ := seed(t, true)
		ie.amendRefused(plan, addTask(func(p *PlanTask) { p.Refs = []int64{4} }), issueCallAgainText, 1, func() { ie.setRequireIssue(false) })
	})
	t.Run("the setting on before the single transaction", func(t *testing.T) {
		ie, plan, _ := seed(t, false)
		ie.amendRefused(plan, addTask(nil), issueCallAgainText, -1, func() { ie.setRequireIssue(true) })
	})
	t.Run("a concurrent respec of the same task", func(t *testing.T) {
		ie, plan, _ := seed(t, true)
		ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.Closes = []int64{8} }), issueCallAgainText, 1, func() {
			ie.amended(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{9} }), 1)
			ie.calls.Store(1)
		})
	})
	t.Run("an emptied task beside an add naming its number", func(t *testing.T) {
		ie, plan, b := seed(t, true)
		am := respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"Reviewed-by: the team"} })
		am.Add = []PlanTask{issueTask("new-a", func(p *PlanTask) { p.Refs = []int64{7} })}
		ie.amendRefused(plan, am, issueCallAgainText, 1, func() {
			ie.setRequireIssue(false)
			if _, err := ie.eng.AmendPlan(ie.ctx, ie.project, plan, respecB(func(rs *PlanRespec) { rs.Refs, rs.Closes = []int64{}, []int64{} })); err != nil {
				t.Errorf("the concurrent amend: %v", err)
			}
			ie.setRequireIssue(true)
		})
		if p := ie.refusedEvents(); p[len(p)-1].TaskLabel != issueTaskLabel(int(b), "b") {
			t.Errorf("event = %+v, want the respecced task named", p[len(p)-1])
		}
	})
	// Columns that can move without moving the numbers collected, or whose
	// move the amendment would refuse in other words.
	for _, set := range []string{"state = 'running'", "class = 'review'", "retro = 1", "commit_lines = '[\"Refs acme/widget#7\"]'", "commit_lines = '[\"Reviewed-by: the team\"]'"} {
		t.Run(set, func(t *testing.T) {
			ie, plan, b := seed(t, true)
			ie.amendRefused(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{7, 8} }), issueCallAgainText, 1, func() {
				ie.exec("UPDATE tasks SET "+set+" WHERE id = ?", b)
			})
		})
	}
}

// TestRequireIssueAmendKeepsTodaysRefusals (acceptance 17, 22, 23): with
// the setting on, an amendment an existing check refuses keeps that
// refusal byte for byte, reads nothing and records no event — each here
// also adds a task naming no issue, which only the new check refuses.
func TestRequireIssueAmendKeepsTodaysRefusals(t *testing.T) {
	bare := issueTask("new", nil)
	with := func(f func(*PlanTask)) []PlanTask { return []PlanTask{issueTask("new", f)} }
	cases := []struct {
		name  string
		am    PlanAmendment
		setup string // run on the seeded plan, with its id as ?1
		other bool   // called from another project's scope
		is    error
	}{
		{name: "unknown dep", am: PlanAmendment{Add: with(func(p *PlanTask) { p.Deps = []string{"nope"} })}},
		{name: "deps cycle", am: PlanAmendment{Add: with(func(p *PlanTask) { p.Deps = []string{"b"} }),
			Retarget: []PlanRetarget{{Task: "b", Deps: []string{"new"}}}}},
		{name: "cancel with a running dependent", am: PlanAmendment{Add: []PlanTask{bare}, Cancel: []PlanCancel{{Task: "a"}}},
			setup: "UPDATE tasks SET state = 'running' WHERE plan_id = ?1 AND name = 'b'"},
		{name: "respec of a started task", am: PlanAmendment{Add: []PlanTask{bare}, Respec: []PlanRespec{{Task: "a", Spec: "s", Refs: []int64{}}}},
			setup: "UPDATE tasks SET state = 'running' WHERE plan_id = ?1 AND name = 'a'"},
		{name: "unknown task name", am: PlanAmendment{Add: []PlanTask{bare}, Respec: []PlanRespec{{Task: "nope", Spec: "s", Refs: []int64{}}}}},
		{name: "invalid commit line", am: respecB(func(rs *PlanRespec) { rs.CommitLines = []string{"two\nlines"} })},
		{name: "an added retro", am: PlanAmendment{Add: with(func(p *PlanTask) { p.Retro = true })}},
		{name: "nothing to amend"},
		{name: "another project's plan", am: PlanAmendment{Add: []PlanTask{bare}}, other: true, is: ErrNoPlan},
		{name: "a done plan", am: PlanAmendment{Add: []PlanTask{bare}}, setup: "UPDATE plans SET state = 'done' WHERE id = ?1", is: ErrPlanNotLive},
		{name: "a cancelled plan", am: PlanAmendment{Add: []PlanTask{bare}}, setup: "UPDATE plans SET state = 'cancelled' WHERE id = ?1", is: ErrPlanNotLive},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var texts [2]string
			for i, on := range []bool{false, true} {
				ie := newIssueEnv(t, on)
				plan, _ := ie.seedPlan(func(p *PlanTask) { p.Refs = []int64{7} })
				if c.setup != "" {
					ie.exec(c.setup, plan)
				}
				scope := ie.project
				if c.other {
					ie.exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
						SELECT 'github.com/acme/other', default_branch, '{}', foreman_harness, foreman_model, created_at, updated_at FROM projects WHERE id = ?`, ie.project)
					scope = ie.int("SELECT id FROM projects WHERE repo_url = 'github.com/acme/other'")
				}
				before, counts := ie.rows(), ie.counts()
				_, err := ie.eng.AmendPlan(ie.ctx, scope, plan, c.am)
				if err == nil || errors.Is(err, ErrIssueRequired) || (c.is != nil && !errors.Is(err, c.is)) {
					t.Fatalf("require_issue %v: amend = %v, want today's refusal", on, err)
				}
				texts[i] = err.Error()
				if n := ie.calls.Load(); n != 0 {
					t.Errorf("%d forge reads", n)
				}
				if after := ie.rows(); after != before || ie.counts()["events"] != counts["events"] {
					t.Errorf("rows or events changed")
				}
			}
			if texts[0] != texts[1] {
				t.Errorf("on = %q\noff = %q", texts[1], texts[0])
			}
		})
	}
	// No scope (project 0) still reads the plan's own project's setting.
	ie := newIssueEnv(t, true)
	plan, _ := ie.seedPlan(nil)
	if _, err := ie.eng.AmendPlan(ie.ctx, 0, plan, addTask(nil)); err == nil || err.Error() != noneNamedGH {
		t.Errorf("unscoped amend = %v", err)
	}
}
