package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/landing"
)

// issueRepoGH is the project's repository in these tests: on GitHub, so
// an unset tracker reads it through the IssueFetch seam.
const issueRepoGH = "github.com/acme/widget"

// issueEnv is an env whose project is on GitHub with require_issue on
// (when on is set), reading issues through a counting fetch. Each number
// answers open unless answers says otherwise. The fetch fails the test
// when it runs while an engine write transaction is open.
type issueEnv struct {
	*env
	calls   atomic.Int32
	mu      sync.Mutex
	answers map[int]func(ctx context.Context) (*Issue, error)
}

func newIssueEnv(t *testing.T, on bool) *issueEnv {
	t.Helper()
	ie := &issueEnv{answers: map[int]func(context.Context) (*Issue, error){}}
	var eng *Engine
	ie.env = newEnvCfg(t, func(c *Config) {
		c.IssueFetch = func(ctx context.Context, repoURL string, n int, comments bool) (*Issue, error) {
			ie.calls.Add(1)
			// The write transactions hold sweepTxSem from begin to
			// settle: a forge read must never run under it.
			select {
			case eng.sweepTxSem <- struct{}{}:
				<-eng.sweepTxSem
			default:
				t.Errorf("issue %d read while a store write transaction is open", n)
			}
			if comments {
				t.Errorf("issue %d read with its comments", n)
			}
			ie.mu.Lock()
			a := ie.answers[n]
			ie.mu.Unlock()
			if a != nil {
				return a(ctx)
			}
			return &Issue{Number: n, State: "open"}, nil
		}
	})
	eng = ie.eng
	ie.exec("UPDATE projects SET repo_url = ? WHERE id = ?", issueRepoGH, ie.project)
	if on {
		ie.setRequireIssue(true)
	}
	return ie
}

func (ie *issueEnv) setRequireIssue(on bool) {
	ie.t.Helper()
	ie.exec("UPDATE projects SET settings = json_set(settings, '$.require_issue', json(?)) WHERE id = ?", fmt.Sprint(on), ie.project)
}

func (ie *issueEnv) answer(n int, iss *Issue, err error) {
	ie.mu.Lock()
	defer ie.mu.Unlock()
	ie.answers[n] = func(context.Context) (*Issue, error) { return iss, err }
}

// counts is what a refused call must leave as it found: every table's
// rows, events apart, which the caller compares by kind.
func (ie *issueEnv) counts() map[string]int64 {
	ie.t.Helper()
	out := map[string]int64{}
	if err := ie.st.View(ie.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
		if err != nil {
			return err
		}
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			names = append(names, n)
		}
		rows.Close()
		for _, n := range names {
			var c int64
			if err := tx.QueryRow(`SELECT COUNT(*) FROM "` + n + `"`).Scan(&c); err != nil {
				return err
			}
			out[n] = c
		}
		return nil
	}); err != nil {
		ie.t.Fatalf("count the tables: %v", err)
	}
	return out
}

// refusedEvents is the payloads of the issue_check_refused events.
func (ie *issueEnv) refusedEvents() []eventPayload {
	ie.t.Helper()
	var out []eventPayload
	if err := ie.st.View(ie.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT payload FROM events WHERE kind = ? ORDER BY id", evIssueCheckRefused)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var p eventPayload
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	}); err != nil {
		ie.t.Fatalf("read the refusal events: %v", err)
	}
	return out
}

// refused runs a plan_create expected to be refused with want and checks
// that it left nothing but one issue_check_refused event, with reads
// forge reads in all.
func (ie *issueEnv) refused(tasks []PlanTask, want string, reads int32) {
	ie.t.Helper()
	before := ie.counts()
	events := len(ie.refusedEvents())
	ie.calls.Store(0)
	_, err := ie.eng.CreatePlan(ie.ctx, ie.project, "issue plan", tasks)
	if err == nil || err.Error() != want {
		ie.t.Errorf("create = %v\nwant %s", err, want)
	}
	if err != nil && (!errors.Is(err, ErrIssueRequired) || errors.Is(err, ErrIssueRead)) {
		ie.t.Errorf("err %v is not ErrIssueRequired alone", err)
	}
	if n := ie.calls.Load(); n != reads {
		ie.t.Errorf("%d forge reads, want %d", n, reads)
	}
	after := ie.counts()
	for table, n := range after {
		if table == "events" {
			continue
		}
		if before[table] != n {
			ie.t.Errorf("table %s: %d rows, was %d", table, n, before[table])
		}
	}
	if after["events"] != before["events"]+1 {
		ie.t.Errorf("events: %d, was %d; want one more", after["events"], before["events"])
	}
	got := ie.refusedEvents()
	if len(got) != events+1 {
		ie.t.Fatalf("issue_check_refused events = %d, want %d", len(got), events+1)
	}
	p := got[len(got)-1]
	if p.Caller != issueCallerPlanCreate || p.Reason == "" || (p.TaskLabel != "" && !strings.HasPrefix(want, p.TaskLabel+": ")) {
		ie.t.Errorf("event = %+v", p)
	}
}

// accepted runs a plan_create expected to pass, with reads forge reads.
func (ie *issueEnv) accepted(tasks []PlanTask, reads int32) CreatePlanResult {
	ie.t.Helper()
	ie.calls.Store(0)
	res, err := ie.eng.CreatePlan(ie.ctx, ie.project, "issue plan", tasks)
	if err != nil {
		ie.t.Fatalf("create: %v", err)
	}
	if n := ie.calls.Load(); n != reads {
		ie.t.Errorf("%d forge reads, want %d", n, reads)
	}
	return res
}

func issueTask(name string, f func(*PlanTask)) PlanTask {
	t := PlanTask{Name: name, Spec: "work for " + name}
	if f != nil {
		f(&t)
	}
	return t
}

const noneNamedGH = `task 1 "fix-flaky": require_issue is on for this project: an implement task names its change's issue, in refs (or closes), or in commit_lines as the exact line "Refs acme/widget#n" for this project's repository acme/widget. If the change has no issue, ask the requester, or the user with ask_user, to have one opened. Then call again.`

// TestRequireIssueNoneNamed (acceptance 1, 2): an implement task naming
// no issue — or only lines that name none — is refused with no forge
// read, and nothing is created. The bare-number line is built from parts.
func TestRequireIssueNoneNamed(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.refused([]PlanTask{issueTask("fix-flaky", nil)}, noneNamedGH, 0)
	bare := "Refs " + "#" + "7"
	for _, line := range []string{"Refs other/widget#7", bare, "Refs acme/widget#7 and more"} {
		ie.refused([]PlanTask{issueTask("fix-flaky", func(p *PlanTask) { p.CommitLines = []string{line} })}, noneNamedGH, 0)
	}
	if n := ie.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPlanCreated); n != 0 {
		t.Errorf("plan_created events = %d, want none", n)
	}
}

// TestRequireIssueAccepted (acceptance 2): a qualified commit line alone,
// in any case of owner/repo, and a refs number each pass after one read;
// the squash message built from the task's landing data and a worker's
// message carrying the line has it and no bare issue line, or the refs
// line as today.
func TestRequireIssueAccepted(t *testing.T) {
	ie := newIssueEnv(t, true)
	res := ie.accepted([]PlanTask{issueTask("by-line", func(p *PlanTask) { p.CommitLines = []string{"Refs acme/widget#7"} })}, 1)
	ie.accepted([]PlanTask{issueTask("by-line-case", func(p *PlanTask) { p.CommitLines = []string{"Closes ACME/Widget#8"} })}, 1)
	byRefs := ie.accepted([]PlanTask{issueTask("by-refs", func(p *PlanTask) { p.Refs = []int64{9} })}, 1)
	if n := ie.int("SELECT COUNT(*) FROM events WHERE kind = ?", evIssueCheckRefused); n != 0 {
		t.Errorf("issue_check_refused events = %d, want none", n)
	}

	msgOf := func(task int64, body string) string {
		t.Helper()
		var m *LandMessage
		if err := ie.st.View(ie.ctx, func(tx *sql.Tx) error {
			var err error
			m, err = landMessageTx(tx, task)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		msg, _ := landing.Message(landing.Task{ID: task, Title: m.Title, Spec: m.Spec, CommitMessage: body,
			Closes: landing.IssueNumbers(m.Closes), Refs: landing.IssueNumbers(m.Refs)})
		return msg
	}
	msg := msgOf(res.Tasks[0].TaskID, "feat: by line\n\nthe body\n\nRefs acme/widget#7")
	// The worker's body lands indented, as every body does; the landing
	// requires the line trimmed (landing.MissingLines).
	if !strings.Contains(msg, "\n    Refs acme/widget#7\n") || len(landing.MissingLines(msg, []string{"Refs acme/widget#7"})) != 0 ||
		strings.Contains(msg, "\nRefs "+"#") || strings.Contains(msg, "\nCloses "+"#") {
		t.Errorf("squash message:\n%s", msg)
	}
	msg = msgOf(byRefs.Tasks[0].TaskID, "feat: by refs\n\nthe body")
	if !strings.Contains(msg, "\nRefs "+"#"+"9\n") {
		t.Errorf("squash message lacks the refs line:\n%s", msg)
	}
}

// TestRequireIssueNotOpen (acceptance 3): a missing, closed or
// pull-request number refuses, through refs and through a qualified
// line; one good task beside a bad one creates nothing.
func TestRequireIssueNotOpen(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.answer(57, nil, fmt.Errorf("%w (gh: Not Found)", ErrIssueNotFound))
	ie.answer(12, &Issue{Number: 12, State: "closed"}, nil)
	ie.answer(31, &Issue{Number: 31, State: "open", PullRequest: true}, nil)
	for n, why := range map[int]string{
		57: "issue 57 does not exist on the project's tracker",
		12: "issue 12 is closed: name an open issue",
		31: "31 is a pull request, not an issue",
	} {
		ie.refused([]PlanTask{issueTask("bad", func(p *PlanTask) { p.Refs = []int64{int64(n)} })}, `task 1 "bad": `+why, 1)
		ie.refused([]PlanTask{issueTask("bad", func(p *PlanTask) { p.CommitLines = []string{fmt.Sprintf("Refs acme/widget#%d", n)} })}, `task 1 "bad": `+why, 1)
	}
	ie.refused([]PlanTask{
		issueTask("good", func(p *PlanTask) { p.Refs = []int64{5} }),
		issueTask("bad", func(p *PlanTask) { p.Closes = []int64{12} }),
	}, `task 2 "bad": issue 12 is closed: name an open issue`, 2)
	if p := ie.refusedEvents(); len(p) == 0 || fmt.Sprint(p[len(p)-1].IssueNumbers) != "[12]" || p[len(p)-1].TaskLabel != `task 2 "bad"` {
		t.Errorf("last event = %+v", p)
	}
}

// TestRequireIssueUnreachable (acceptance 4): an unreadable tracker, a
// check over its bound and tracker none each refuse, failing closed.
func TestRequireIssueUnreachable(t *testing.T) {
	ie := newIssueEnv(t, true)
	task := []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs = []int64{4} })}
	ie.answer(4, nil, fmt.Errorf("%w: gh is not logged in on the engine's host", ErrIssueRead))
	ie.refused(task, `task 1 "t": the tracker could not be read, so require_issue refuses the task (nothing was created): gh is not logged in on the engine's host. Try again later. The user can turn require_issue off.`, 1)

	ie.eng.issueBound = 50 * time.Millisecond
	ie.mu.Lock()
	ie.answers[4] = func(ctx context.Context) (*Issue, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("%w: gh failed: %v", ErrIssueRead, ctx.Err())
	}
	ie.mu.Unlock()
	ie.refused(task, `task 1 "t": the tracker could not be read, so require_issue refuses the task (nothing was created): the check took longer than 50ms. Try again later. The user can turn require_issue off.`, 1)

	ie.exec("UPDATE projects SET settings = json_set(settings, '$.tracker', 'none') WHERE id = ?", ie.project)
	ie.refused(task, `task 1 "t": the tracker could not be read, so require_issue refuses the task (nothing was created): the project's tracker setting is none, so no forge is read; set it to github or gitea to read issues (brigada project set tracker=...). Try again later. The user can turn require_issue off.`, 0)
}

// TestRequireIssueExempt (acceptance 5): review and answer tasks need no
// issue, and a fix round and a restart read nothing.
func TestRequireIssueExempt(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.accepted([]PlanTask{
		issueTask("rev", func(p *PlanTask) { p.Class = "review" }),
		issueTask("ans", func(p *PlanTask) { p.Class = "answer" }),
	}, 0)

	// A fix round and a restart of a task, in an env of its own so the
	// author leases that task's work.
	ie = newIssueEnv(t, true)
	author := ie.agented("author", "anthropic", "implement")
	ie.submit(ie.work())
	g := ie.leaseAny(author)
	if ans := ie.complete(g, doneOnSession("task/1-1", failCheck, "hs-author-1")); ans != AnsOK {
		t.Fatalf("complete the failed-check work: %s", ans)
	}
	if ie.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", ie.task) == 0 {
		t.Fatalf("no fix round queued; have %v", ie.eventKinds())
	}
	ie.exec("UPDATE tasks SET state = ? WHERE id = ?", taskNeedsForeman, ie.task)
	_, _ = ie.eng.RestartTask(ie.ctx, ie.project, ie.task, "again")
	if n := ie.calls.Load(); n != 0 {
		t.Errorf("a fix round and a restart read the forge %d times", n)
	}
}

// TestRequireIssueDebugSubmit (acceptance 8): with the setting on, the
// debug submit refuses an implement task with no forge read and records
// it; review is accepted, and a submit that creates its project is too.
func TestRequireIssueDebugSubmit(t *testing.T) {
	ie := newIssueEnv(t, true)
	before := ie.int("SELECT COUNT(*) FROM tasks")
	_, err := ie.eng.SubmitTask(ie.ctx, TaskParams{RepoURL: "https://" + issueRepoGH + ".git", BaseRef: "main", Spec: "do it"})
	if err == nil || err.Error() != issueSubmitText || !errors.Is(err, ErrIssueRequired) {
		t.Errorf("submit = %v\nwant %s", err, issueSubmitText)
	}
	if n := ie.int("SELECT COUNT(*) FROM tasks"); n != before {
		t.Errorf("tasks = %d, was %d", n, before)
	}
	if p := ie.refusedEvents(); len(p) != 1 || p[0].Caller != issueCallerTaskSubmit || p[0].Reason != issueSubmitText || p[0].TaskLabel != "" {
		t.Errorf("events = %+v", p)
	}
	if _, err := ie.eng.SubmitTask(ie.ctx, TaskParams{RepoURL: "https://" + issueRepoGH + ".git", BaseRef: "main", Spec: "look", Class: "review"}); err != nil {
		t.Errorf("review submit: %v", err)
	}
	if _, err := ie.eng.SubmitTask(ie.ctx, TaskParams{RepoURL: "https://example.invalid/new.git", BaseRef: "main", Spec: "do it"}); err != nil {
		t.Errorf("submit creating its project: %v", err)
	}
	if n := ie.calls.Load(); n != 0 {
		t.Errorf("%d forge reads, want none", n)
	}
}

// TestRequireIssueOff (acceptance 9): with the setting off a plan naming
// no issue is created as before, with no read and no event.
func TestRequireIssueOff(t *testing.T) {
	ie := newIssueEnv(t, false)
	res := ie.accepted([]PlanTask{issueTask("fix-flaky", nil)}, 0)
	if res.State != "active" || len(res.Tasks) != 1 || res.Tasks[0].JobID == 0 {
		t.Errorf("plan = %+v", res)
	}
	if n := ie.int("SELECT COUNT(*) FROM events WHERE kind = ?", evIssueCheckRefused); n != 0 {
		t.Errorf("issue_check_refused events = %d", n)
	}
}

// TestRequireIssueCallAgain (acceptance 10, 10b): the setting turned off
// between the check and pass 2, or on between the view and the single
// transaction, refuses with 'call again' and creates nothing.
func TestRequireIssueCallAgain(t *testing.T) {
	ie := newIssueEnv(t, true)
	ie.eng.issueBeforePass2 = func() { ie.setRequireIssue(false) }
	ie.refused([]PlanTask{issueTask("t", func(p *PlanTask) { p.Refs = []int64{4} })}, issueCallAgainText, 1)
	ie.eng.issueBeforePass2 = nil

	// Off at the view, on by the transaction: no read.
	ie.eng.issueBeforeTx = func() { ie.setRequireIssue(true) }
	ie.refused([]PlanTask{issueTask("t", nil)}, issueCallAgainText, 0)
}

// TestIssueCheckedUpdateComparesPerTask (acceptance 10c): two tasks
// whose numbers swap between the passes, the union unchanged, refuse
// with 'call again'.
func TestIssueCheckedUpdateComparesPerTask(t *testing.T) {
	ie := newIssueEnv(t, true)
	pass := 0
	err := ie.eng.issueCheckedUpdate(ie.ctx, issueCall{project: ie.project, caller: issueCallerPlanAmend, plan: ie.plan,
		write: func(tx *sql.Tx, collect bool) ([]issueCheckTask, error) {
			pass++
			a, b := []int{4}, []int{5}
			if pass == 2 {
				a, b = b, a
			}
			return []issueCheckTask{{Label: `task 1 "a"`, Named: a, Read: a}, {Label: `task 2 "b"`, Named: b, Read: b}}, nil
		}})
	if err == nil || err.Error() != issueCallAgainText {
		t.Errorf("err = %v, want call again", err)
	}
	if p := ie.refusedEvents(); len(p) != 1 || p[0].Caller != issueCallerPlanAmend || p[0].Plan != ie.plan || p[0].TaskLabel != `task 1 "a"` {
		t.Errorf("events = %+v", p)
	}
}

// TestRequireIssueOverCap (acceptance 11): over 20 distinct numbers in
// one call are refused with no read.
func TestRequireIssueOverCap(t *testing.T) {
	ie := newIssueEnv(t, true)
	var tasks []PlanTask
	for i := 0; i < 3; i++ {
		var refs []int64
		for n := 1; n <= 7; n++ {
			refs = append(refs, int64(100+i*7+n))
		}
		tasks = append(tasks, issueTask(fmt.Sprintf("t%d", i+1), func(p *PlanTask) { p.Refs = refs }))
	}
	ie.refused(tasks, `task 3 "t3": require_issue reads at most 20 distinct issues in one call, and this call names 21: split the plan into calls that name at most 20 each. Nothing was created.`, 0)
}

// TestRequireIssueKeepsTodaysRefusals (acceptance 17, 18, 24): with the
// setting on, a call an existing check refuses keeps that refusal's text
// byte for byte, reads nothing and records no event.
func TestRequireIssueKeepsTodaysRefusals(t *testing.T) {
	cases := []struct {
		name  string
		tasks []PlanTask
		opts  CreatePlanOptions
	}{
		{"invalid refs number", []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs = []int64{-1} })}, CreatePlanOptions{}},
		{"number in both lists", []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs, p.Closes = []int64{4}, []int64{4} })}, CreatePlanOptions{}},
		{"over the per-task limit", []PlanTask{issueTask("t", func(p *PlanTask) {
			for n := int64(1); n <= 11; n++ {
				p.Refs = append(p.Refs, n)
			}
		})}, CreatePlanOptions{}},
		{"invalid commit line", []PlanTask{issueTask("t", func(p *PlanTask) { p.CommitLines = []string{"Refs acme/widget#4", ""} })}, CreatePlanOptions{}},
		{"unknown class", []PlanTask{issueTask("t", func(p *PlanTask) { p.Class = "frobnicate" })}, CreatePlanOptions{}},
		{"missing spec", []PlanTask{{Name: "t", Refs: []int64{4}}}, CreatePlanOptions{}},
		{"unknown dep", []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs, p.Deps = []int64{4}, []string{"nope"} })}, CreatePlanOptions{}},
		{"deps cycle", []PlanTask{
			issueTask("a", func(p *PlanTask) { p.Refs, p.Deps = []int64{4}, []string{"b"} }),
			issueTask("b", func(p *PlanTask) { p.Refs, p.Deps = []int64{4}, []string{"a"} }),
		}, CreatePlanOptions{}},
		{"unknown skill", []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs, p.Skills = []int64{4}, []string{"no-such-skill"} })}, CreatePlanOptions{}},
		{"retro naming a check", []PlanTask{{Spec: "look", Retro: true, Check: "make test"}}, CreatePlanOptions{}},
		{"retro with closes", []PlanTask{{Spec: "look", Retro: true, Closes: []int64{4}}}, CreatePlanOptions{}},
	}
	errOf := func(ie *issueEnv, tasks []PlanTask, opts CreatePlanOptions) string {
		_, err := ie.eng.CreatePlanWith(ie.ctx, ie.project, "issue plan", tasks, opts)
		if err == nil {
			return "<nil>"
		}
		return err.Error()
	}
	for _, c := range cases {
		off := newIssueEnv(t, false)
		want := errOf(off, c.tasks, c.opts)
		on := newIssueEnv(t, true)
		before := on.counts()
		got := errOf(on, c.tasks, c.opts)
		if want == "<nil>" || got != want {
			t.Errorf("%s: on = %q\noff = %q", c.name, got, want)
		}
		if n := on.calls.Load(); n != 0 {
			t.Errorf("%s: %d forge reads", c.name, n)
		}
		if after := on.counts(); after["events"] != before["events"] || after["plans"] != before["plans"] || after["tasks"] != before["tasks"] {
			t.Errorf("%s: rows changed: %v -> %v", c.name, before, after)
		}
	}

	// An inactive project.
	off, on := newIssueEnv(t, false), newIssueEnv(t, true)
	for _, ie := range []*issueEnv{off, on} {
		if _, err := ie.eng.ArchiveProject(ie.ctx, issueRepoGH, true); err != nil {
			t.Fatalf("archive: %v", err)
		}
	}
	task := []PlanTask{issueTask("t", func(p *PlanTask) { p.Refs = []int64{4} })}
	if want, got := errOf(off, task, CreatePlanOptions{}), errOf(on, task, CreatePlanOptions{}); want == "<nil>" || got != want {
		t.Errorf("archived: on = %q, off = %q", got, want)
	}
	if n := on.calls.Load() + int32(len(on.refusedEvents())); n != 0 {
		t.Errorf("archived: reads and events = %d", n)
	}
}

// TestRequireIssueRetro (acceptance 18): a retro naming no issue is
// refused in the retro's words, and the offer stays open.
func TestRequireIssueRetro(t *testing.T) {
	ie := newIssueEnv(t, false)
	ie.offerOpen(2)
	ie.setRequireIssue(true)
	ie.refused([]PlanTask{retroTask()}, `task 1 "": require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line "Refs acme/widget#n" for this project's repository acme/widget; a retro takes no closes, and a "Closes ..." line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`, 0)
	if _, ok := ie.openOffer(); !ok {
		t.Error("the refused retro took the offer")
	}
	// A Closes line alone names nothing for a retro; a Refs line does.
	rt := retroTask()
	rt.CommitLines = []string{"Closes acme/widget#4"}
	ie.refused([]PlanTask{rt}, `task 1 "": require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line "Refs acme/widget#n" for this project's repository acme/widget; a retro takes no closes, and a "Closes ..." line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`, 0)
	rt.CommitLines = []string{"Refs acme/widget#4"}
	ie.accepted([]PlanTask{rt}, 1)
}
