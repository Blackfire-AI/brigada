package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// The issue requirement around a call (§6.1 "Requiring an issue"): with
// require_issue on, a call that creates or changes implement tasks runs
// its whole write twice. Pass 1 is the real write, rolled back always:
// every check the call makes today runs in it first, so an invalid call
// keeps its error and status, reads no tracker and records no event.
// The forge is read between the passes, outside any transaction. Pass 2
// is the real write again, committed only when the setting and every
// checked task's numbers are what pass 1 saw.

// The callers an issue_check_refused event names.
const (
	issueCallerPlanCreate = "plan_create"
	issueCallerPlanAmend  = "plan_amend"
	issueCallerTaskSubmit = "task_submit"
)

// issueCallAgainText refuses a call whose setting or checked tasks moved
// between its passes (§6.1).
const issueCallAgainText = "the project's require_issue or a task changed during this call; call again"

// issueSubmitText refuses an implement task on the debug submit with the
// setting on (§6.1): it names no issue, and no forge is read.
const issueSubmitText = "require_issue is on for this project: the debug submit names no issue; plan it through the foreman with refs, or turn require_issue off"

// errIssuePass1 rolls pass 1 back once it has collected.
var errIssuePass1 = errors.New("the issue check's first pass is always rolled back")

// issueCall is one call the issue requirement gates: its project, its
// caller and plan for the event, and its write. write runs the call's
// whole write in tx, sweep included, and with collect set returns the
// tasks it creates or changes that the rule covers, collected from the
// rows it wrote (issueTasksTx); with collect unset it is the call as it
// runs with the setting off. In pass 2 write may itself refuse with an
// *IssueRefusal, for a change the collected numbers would not show.
type issueCall struct {
	project int64
	caller  string
	plan    int64
	write   func(tx *sql.Tx, collect bool) ([]issueCheckTask, error)
}

// issueCheckedUpdate runs c under the issue requirement. With the
// setting off, as a view reads it, the call is one transaction as before,
// which reads the setting again and refuses with 'call again' if it is
// now on. With it on: pass 1, the forge check over the union of each
// task's numbers to read, then pass 2, which refuses with 'call again'
// when the setting is off or a task's collected numbers differ from pass
// 1's, compared task by task. Each refusal records one
// issue_check_refused event after its transaction rolled back.
func (e *Engine) issueCheckedUpdate(ctx context.Context, c issueCall) error {
	var on bool
	var tracker trackerSetting
	var repo string
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		on, err = requireIssueTx(tx, c.project)
		if err != nil || !on {
			return err
		}
		if tracker, err = projectTrackerTx(tx, c.project); err != nil {
			return err
		}
		return tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", c.project).Scan(&repo)
	})
	if err != nil {
		return fmt.Errorf("read the issue requirement of project %d: %w", c.project, err)
	}
	if e.issueBeforeTx != nil {
		e.issueBeforeTx()
	}
	if !on {
		var refused *IssueRefusal
		err := e.store.Update(ctx, func(tx *sql.Tx) error {
			now, err := requireIssueTx(tx, c.project)
			if err != nil {
				return err
			}
			if now {
				refused = &IssueRefusal{Text: issueCallAgainText}
				return refused
			}
			_, err = c.write(tx, false)
			return err
		})
		if refused != nil && errors.Is(err, ErrIssueRequired) {
			e.recordIssueRefusal(ctx, c, refused)
		}
		return err
	}
	var first []issueCheckTask
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		tasks, err := c.write(tx, true)
		if err != nil {
			return err
		}
		first = tasks
		return errIssuePass1
	})
	if !errors.Is(err, errIssuePass1) {
		return err
	}
	if err := e.checkIssues(ctx, tracker, repo, first); err != nil {
		var ref *IssueRefusal
		if errors.As(err, &ref) {
			e.recordIssueRefusal(ctx, c, ref)
		}
		return err
	}
	if e.issueBeforePass2 != nil {
		e.issueBeforePass2()
	}
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		still, err := requireIssueTx(tx, c.project)
		if err != nil {
			return err
		}
		if !still {
			return &IssueRefusal{Text: issueCallAgainText}
		}
		tasks, err := c.write(tx, true)
		if err != nil {
			return err
		}
		if label, same := sameIssueTasks(first, tasks); !same {
			return &IssueRefusal{Text: issueCallAgainText, Label: label}
		}
		return nil
	})
	var refused *IssueRefusal
	if errors.As(err, &refused) {
		e.recordIssueRefusal(ctx, c, refused)
	}
	return err
}

// sameIssueTasks compares two passes' collections task by task (§6.1):
// the same tasks in the same order, each with the same retro mark, the
// same numbers named and the same numbers to read. A difference names
// the first task it touches, "" when the task lists themselves differ.
func sameIssueTasks(a, b []issueCheckTask) (string, bool) {
	if len(a) != len(b) {
		return "", false
	}
	for i := range a {
		if a[i].Label != b[i].Label {
			return "", false
		}
		if a[i].Retro != b[i].Retro || !slices.Equal(a[i].Named, b[i].Named) || !slices.Equal(a[i].Read, b[i].Read) {
			return a[i].Label, false
		}
	}
	return "", true
}

// requireIssueTx reads the project's require_issue; a project that is
// gone reads as off, so the call's own checks refuse it as they do today.
func requireIssueTx(tx *sql.Tx, project int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM projects WHERE id = ?)", project).Scan(&exists); err != nil || !exists {
		return false, err
	}
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return false, err
	}
	return s.RequireIssue, nil
}

// issueTasksTx collects the rule's tasks among the tasks a call wrote
// (§6.1): each implement task, labelled by its place in the call, with
// the numbers its stored refs, closes and commit lines name — a retro's
// refs and Refs lines alone. Review and answer tasks are exempt. A new
// task reads every number it names.
func issueTasksTx(tx *sql.Tx, project int64, created []CreatedTask) ([]issueCheckTask, error) {
	var repo string
	if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", project).Scan(&repo); err != nil {
		return nil, fmt.Errorf("read the repository of project %d: %w", project, err)
	}
	var out []issueCheckTask
	for i, ct := range created {
		var name, class, refs, closes, lines string
		var retro bool
		if err := tx.QueryRow("SELECT name, class, retro, refs, closes, commit_lines FROM tasks WHERE id = ?", ct.TaskID).
			Scan(&name, &class, &retro, &refs, &closes, &lines); err != nil {
			return nil, fmt.Errorf("read task %d: %w", ct.TaskID, err)
		}
		if class != classImplement {
			continue
		}
		named := storedIssueNumbers(retro, refs, closes, lines, repo)
		out = append(out, issueCheckTask{Label: issueTaskLabel(i+1, name), Retro: retro, Named: named, Read: named})
	}
	return out, nil
}

// storedIssueNumbers is the numbers a task's stored refs, closes and
// commit_lines name, a retro's by the retro's rule.
func storedIssueNumbers(retro bool, refs, closes, lines, repo string) []int {
	if retro {
		return retroIssueNumbersNamed(issueInts(parseIssueLines(refs)), parseCommitLines(lines), repo)
	}
	return issueNumbersNamed(issueInts(parseIssueLines(refs)), issueInts(parseIssueLines(closes)), parseCommitLines(lines), repo)
}

// respecRow is what the issue check depends on in a respecced task's
// stored row: one that differs between the passes refuses the call with
// 'call again' (§6.1).
type respecRow struct {
	id                  int64
	name, class, state  string
	retro               bool
	refs, closes, lines string
}

func (r respecRow) label() string { return issueTaskLabel(int(r.id), r.name) }

// respecRowsTx reads the row of each respec's task, by name or decimal id
// as the amendment resolves it. One naming no task reads as the zero row:
// the amendment refuses it.
func respecRowsTx(tx *sql.Tx, plan int64, respecs []PlanRespec) ([]respecRow, error) {
	out := make([]respecRow, len(respecs))
	for i, rs := range respecs {
		id, _ := strconv.ParseInt(rs.Task, 10, 64)
		r := &out[i]
		err := tx.QueryRow(`SELECT id, name, class, state, retro, refs, closes, commit_lines FROM tasks
			WHERE plan_id = ?1 AND ((name <> '' AND name = ?2) OR id = ?3) ORDER BY name = ?2 DESC LIMIT 1`, plan, rs.Task, id).
			Scan(&r.id, &r.name, &r.class, &r.state, &r.retro, &r.refs, &r.closes, &r.lines)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the respecced task %q of plan %d: %w", rs.Task, plan, err)
		}
	}
	return out, nil
}

// sameRespecRows compares the respecced tasks' rows of two passes; a
// difference names the first task it touches.
func sameRespecRows(a, b []respecRow) (string, bool) {
	for i := range a {
		if a[i] != b[i] {
			return a[i].label(), false
		}
	}
	return "", true
}

// respecIssueTasksTx collects the rule's tasks among the respecced ones
// (§6.1), after the write: each implement task whose respec replaces
// refs, closes or commit_lines, labelled by its task id. It names what
// the lists it now holds name, and reads only the numbers that its lists
// before the write, in before, did not.
func respecIssueTasksTx(tx *sql.Tx, project int64, respecs []PlanRespec, before []respecRow) ([]issueCheckTask, error) {
	var repo string
	if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", project).Scan(&repo); err != nil {
		return nil, fmt.Errorf("read the repository of project %d: %w", project, err)
	}
	var out []issueCheckTask
	for i, rs := range respecs {
		was := before[i]
		if was.class != classImplement || (rs.Refs == nil && rs.Closes == nil && rs.CommitLines == nil) {
			continue
		}
		var refs, closes, lines string
		if err := tx.QueryRow("SELECT refs, closes, commit_lines FROM tasks WHERE id = ?", was.id).Scan(&refs, &closes, &lines); err != nil {
			return nil, fmt.Errorf("read task %d: %w", was.id, err)
		}
		named := storedIssueNumbers(was.retro, refs, closes, lines, repo)
		held := storedIssueNumbers(was.retro, was.refs, was.closes, was.lines, repo)
		var read []int
		for _, n := range named {
			if !slices.Contains(held, n) {
				read = append(read, n)
			}
		}
		out = append(out, issueCheckTask{Label: was.label(), Retro: was.retro, Named: named, Read: read})
	}
	return out, nil
}

func issueInts(nums []int64) []int {
	out := make([]int, 0, len(nums))
	for _, n := range nums {
		out = append(out, int(n))
	}
	return out
}

// recordIssueRefusal records one issue_check_refused event for a refused
// call (§6.1), in its own transaction after the refusing one rolled back:
// the caller, the plan on an amend, the task label, the numbers and the
// reason. It counts against no budget; a failed write is logged and the
// refusal stands.
func (e *Engine) recordIssueRefusal(ctx context.Context, c issueCall, ref *IssueRefusal) {
	numbers := make([]int64, 0, len(ref.Numbers))
	for _, n := range ref.Numbers {
		numbers = append(numbers, int64(n))
	}
	payload := eventPayload{Caller: c.caller, Plan: c.plan, TaskLabel: ref.Label, IssueNumbers: numbers, Reason: boundNote(ref.reason())}
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		_, err := appendEventTx(tx, evIssueCheckRefused, c.project, 0, 0, payload, e.cfg.Now())
		return err
	})
	if err != nil {
		e.cfg.Warnf("record the issue check refusal of a %s call on project %d: %v", c.caller, c.project, err)
	}
}
