package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// The exit codes of `brigada wait` beyond the shared 0, 1 and 2: the
// engine is not answering, and --timeout passed with nothing to report.
// Both still print their one JSON line.
const (
	waitExitEngineDown = 3
	waitExitTimeout    = 4
)

// The event names `brigada wait` prints, the schema's vocabulary.
const (
	waitPlanAwaitingApproval = "plan_awaiting_approval"
	waitPlanFinished         = "plan_finished"
	waitTaskFinished         = "task_finished"
	waitTaskNeedsHelp        = "task_needs_help"
	waitWaitOver             = "wait_over"
	waitReport               = "report"
	waitNeedsYou             = "needs_you"
	waitRunnerDown           = "runner_down"
	waitCooling              = "cooling"
	waitEngineDown           = "engine_down"
	waitTimeout              = "timeout"
)

// waitCategories are --for's words, each the events it selects. The
// engine going down is always reported: nothing else can happen then.
var waitCategories = map[string][]string{
	"approval":  {waitPlanAwaitingApproval},
	"plan":      {waitPlanFinished},
	"task":      {waitTaskFinished, waitTaskNeedsHelp, waitWaitOver},
	"report":    {waitReport},
	"needs_you": {waitNeedsYou},
	"runner":    {waitRunnerDown},
	"cooling":   {waitCooling},
}

// waitCategoryOrder is waitCategories' keys in the order help lists them.
var waitCategoryOrder = []string{"approval", "plan", "task", "report", "needs_you", "runner", "cooling"}

// The plan and task states wait reports on reaching.
var (
	waitPlanEnd  = []string{"done", "cancelled", "failed"}
	waitTaskEnd  = []string{"done", "failed", "retired", "cancelled"}
	waitTaskHelp = []string{"needs_user", "needs_foreman"}
)

// reportHeadLines is how many lines of a new report a wait event carries;
// `brigada report --job N` prints the whole.
const reportHeadLines = 8

// waitEvent is one thing that happened, as `brigada wait` prints it: the
// documented schema (docs/guide/04-while-work-runs.md, "Watching from a script or an agent").
// Fields that do not apply to the event are left out.
type waitEvent struct {
	Event   string `json:"event"`
	Plan    int64  `json:"plan,omitempty"`
	Task    int64  `json:"task,omitempty"`
	Job     int64  `json:"job,omitempty"`
	Project int64  `json:"project,omitempty"`
	Kind    string `json:"kind,omitempty"`
	State   string `json:"state,omitempty"`
	From    string `json:"from,omitempty"`
	Title   string `json:"title,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Release int64  `json:"release,omitempty"`
	Until   string `json:"until,omitempty"`
	// WaitsOn and Ended are a wait_over's (§6.1): the task the parked
	// one (Task) waited for, and how it ended — landed, cancelled,
	// failed or retired.
	WaitsOn int64  `json:"waits_on,omitempty"`
	Ended   string `json:"ended,omitempty"`
	// Head is a report's first lines; Truncated says the report goes on,
	// and Command is how to print the whole.
	Head      string `json:"head,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Command   string `json:"command,omitempty"`
}

// waitOutput is the one JSON line `brigada wait` prints on exit.
type waitOutput struct {
	// Event is the first of Events: the one that ended the wait.
	Event  string      `json:"event"`
	At     string      `json:"at"`
	Events []waitEvent `json:"events"`
	// NeedsYou is the whole needs-you queue now, standing decisions
	// included, so a reader sees what still waits beside what changed.
	NeedsYou []engine.NeedsYouItem `json:"needs_you"`
	// Cursor is the state this wait saw last; passed back with --cursor,
	// the next wait reports only what changed after it.
	// It is empty only when the engine was down before wait read anything.
	Cursor string `json:"cursor"`
}

// waitState is what a cursor carries: what wait has seen, so the next
// wait reports only what is new. It holds ids and states, never text.
type waitState struct {
	Plans   map[string][]int64 `json:"p,omitempty"` // state → plan ids
	Tasks   map[string][]int64 `json:"t,omitempty"` // state → task ids
	Needs   []string           `json:"n,omitempty"` // kind:id:state of the needs-you entries
	Report  int64              `json:"r,omitempty"` // the newest report's event id
	Cooling []string           `json:"c,omitempty"` // agents cooling with a job held on them
	// CoolingTasks names, beside each agent in Cooling, the ids of the
	// tasks whose jobs it holds — every scope's, so a cursor one scope
	// wrote serves another. A cursor without it is an older one: the
	// agent names alone are kept, and it is read.
	CoolingTasks map[string][]int64 `json:"ct,omitempty"`
	Runner       string             `json:"u,omitempty"` // "up", "down" or "" (unknown)
	Waits        []int64            `json:"w,omitempty"` // the wait_over event ids of standing links
}

func encodeCursor(s waitState) string {
	b, _ := json.Marshal(s)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(c string) (waitState, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return waitState{}, errors.New("--cursor is not a cursor brigada wait printed")
	}
	var s waitState
	if err := json.Unmarshal(b, &s); err != nil {
		return waitState{}, errors.New("--cursor is not a cursor brigada wait printed")
	}
	return s, nil
}

// waitView is one poll's facts, indexed for comparison.
type waitView struct {
	plans    map[int64]engine.StatusPlan
	tasks    map[int64]engine.StatusTask
	taskPlan map[int64]int64
	needs    map[string]engine.NeedsYouItem
	cooling  map[string][]engine.HeldJob
	report   int64
	runner   string
	// waitOvers are the parked tasks whose standing link's wait_over is
	// appended (§6.1), by that event's id.
	waitOvers map[int64]engine.StatusTask
}

func newWaitView(st api.Status, runner string) waitView {
	v := waitView{
		plans: map[int64]engine.StatusPlan{}, tasks: map[int64]engine.StatusTask{}, taskPlan: map[int64]int64{},
		needs: map[string]engine.NeedsYouItem{}, cooling: map[string][]engine.HeldJob{}, runner: runner,
		waitOvers: map[int64]engine.StatusTask{},
	}
	for _, p := range st.Plans {
		v.plans[p.ID] = p
		for _, t := range p.Tasks {
			v.tasks[t.ID] = t
			v.taskPlan[t.ID] = p.ID
			if t.WaitOver != nil {
				v.waitOvers[t.WaitOver.Event] = t
			}
		}
	}
	for _, it := range st.NeedsYou {
		v.needs[needsKey(it)] = it
	}
	for _, h := range st.Held {
		if h.Layer == "cooling" && h.Agent != "" {
			// Every held job is kept: a scoped wait picks the in-scope
			// one instead of dropping the agent because the first held
			// job belongs to another plan or has no task.
			v.cooling[h.Agent] = append(v.cooling[h.Agent], h)
		}
	}
	if st.Report != nil {
		v.report = st.Report.EventID
	}
	return v
}

func needsKey(it engine.NeedsYouItem) string {
	return it.Kind + ":" + strconv.FormatInt(it.ID, 10) + ":" + it.State
}

// state is the view as a cursor carries it.
func (v waitView) state() waitState {
	s := waitState{Plans: map[string][]int64{}, Tasks: map[string][]int64{}, Report: v.report, Runner: v.runner}
	for id, p := range v.plans {
		s.Plans[p.State] = append(s.Plans[p.State], id)
	}
	for id, t := range v.tasks {
		s.Tasks[t.State] = append(s.Tasks[t.State], id)
	}
	for _, m := range []map[string][]int64{s.Plans, s.Tasks} {
		for k := range m {
			slices.Sort(m[k])
		}
	}
	for k := range v.needs {
		s.Needs = append(s.Needs, k)
	}
	slices.Sort(s.Needs)
	for a, held := range v.cooling {
		s.Cooling = append(s.Cooling, a)
		var ids []int64
		for _, h := range held {
			if h.TaskID != 0 {
				ids = append(ids, h.TaskID)
			}
		}
		if len(ids) > 0 {
			if s.CoolingTasks == nil {
				s.CoolingTasks = map[string][]int64{}
			}
			slices.Sort(ids)
			s.CoolingTasks[a] = ids
		}
	}
	slices.Sort(s.Cooling)
	s.Waits = sortedKeys(v.waitOvers)
	return s
}

// stateIndex turns a cursor's state → ids lists back into id → state.
func stateIndex(m map[string][]int64) map[int64]string {
	out := map[int64]string{}
	for state, ids := range m {
		for _, id := range ids {
			out[id] = state
		}
	}
	return out
}

// waitScope narrows what wait reports: one plan, one task, a set of
// events. The engine going down is reported whatever the scope.
type waitScope struct {
	plan, task int64
	events     map[string]bool
}

func (sc waitScope) wants(event string) bool { return sc.events[event] }

// planInScope says whether plan p's events are in scope.
func (sc waitScope) planInScope(p int64) bool {
	return sc.task == 0 && (sc.plan == 0 || sc.plan == p)
}

// taskInScope says whether task t, of plan p, is in scope.
func (sc waitScope) taskInScope(t, p int64) bool {
	if sc.task != 0 {
		return sc.task == t
	}
	return sc.plan == 0 || sc.plan == p
}

// needsInScope says whether a needs-you entry is in scope: a plan's or a
// task's in the scoped plan or task, and every entry that is not a plan's
// or a task's — a limited foreman, a spent wake budget, a broken agent —
// since any of them stops the scoped work too.
func (sc waitScope) needsInScope(it engine.NeedsYouItem, v waitView) bool {
	switch it.Kind {
	case "plan":
		return sc.planInScope(it.ID)
	case "task":
		plan := it.PlanID
		if plan == 0 {
			plan = v.taskPlan[it.ID]
		}
		return sc.taskInScope(it.ID, plan)
	}
	return true
}

// diffWait lists what changed from the seen state to the view, in the
// schema's order: what stops all work first, then decisions, then
// progress. reports are the whole reports the poll read after the seen
// report id.
func diffWait(seen waitState, v waitView, reports []engine.StatusReport, sc waitScope) []waitEvent {
	var out []waitEvent
	// A plan or task reported by its own event is not reported again as
	// its needs-you entry, nor a task's needs-you entry as its state.
	plansSaid, tasksSaid := map[int64]bool{}, map[int64]bool{}
	if sc.wants(waitRunnerDown) && v.runner == "down" && seen.Runner != "down" {
		out = append(out, waitEvent{Event: waitRunnerDown, Reason: "no runner is running: queued work does not start; brigada start starts it"})
	}
	seenPlans, seenTasks := stateIndex(seen.Plans), stateIndex(seen.Tasks)
	for _, id := range sortedKeys(v.plans) {
		p := v.plans[id]
		if !sc.planInScope(id) || seenPlans[id] == p.State {
			continue
		}
		ev := waitEvent{Plan: id, State: p.State, From: seenPlans[id], Title: p.Title}
		switch {
		case p.State == "pending_approval" && sc.wants(waitPlanAwaitingApproval):
			ev.Event = waitPlanAwaitingApproval
			ev.Command = fmt.Sprintf("brigada status --plan %d", id)
		case slices.Contains(waitPlanEnd, p.State) && sc.wants(waitPlanFinished):
			ev.Event = waitPlanFinished
			ev.Command = fmt.Sprintf("brigada history --plan %d", id)
		default:
			continue
		}
		plansSaid[id] = true
		out = append(out, ev)
	}
	seenNeeds := map[string]bool{}
	for _, k := range seen.Needs {
		seenNeeds[k] = true
	}
	if sc.wants(waitNeedsYou) {
		keys := make([]string, 0, len(v.needs))
		for k := range v.needs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			it := v.needs[k]
			if seenNeeds[k] || !sc.needsInScope(it, v) || (it.Kind == "plan" && plansSaid[it.ID]) {
				continue
			}
			ev := waitEvent{Event: waitNeedsYou, Kind: it.Kind, State: it.State, Title: it.Title, Reason: it.Reason}
			switch it.Kind {
			case "plan":
				ev.Plan = it.ID
			case "task":
				ev.Task, ev.Plan = it.ID, it.PlanID
				tasksSaid[it.ID] = true
			case "foreman":
				ev.Project = it.ID
			case "agent":
				ev.Agent = it.Title
			case "release":
				ev.Release = it.ID
			}
			out = append(out, ev)
		}
	}
	// A parked task's blocker ended (§6.1): one event per wait_over,
	// in scope when the parked task or the one it waited for is.
	if sc.wants(waitWaitOver) {
		for _, ev := range sortedKeys(v.waitOvers) {
			t := v.waitOvers[ev]
			if slices.Contains(seen.Waits, ev) ||
				(!sc.taskInScope(t.ID, v.taskPlan[t.ID]) && !sc.taskInScope(t.WaitsOn, v.taskPlan[t.WaitsOn])) {
				continue
			}
			out = append(out, waitEvent{Event: waitWaitOver, Task: t.ID, Plan: v.taskPlan[t.ID], State: t.State, Title: t.Title,
				WaitsOn: t.WaitsOn, Ended: t.WaitOver.Ended,
				Reason:  history.WaitOverText(t.ID, t.WaitsOn, t.WaitOver.Ended),
				Command: fmt.Sprintf("brigada history --task %d", t.ID)})
		}
	}
	for _, id := range sortedKeys(v.tasks) {
		t := v.tasks[id]
		if !sc.taskInScope(id, v.taskPlan[id]) || seenTasks[id] == t.State || tasksSaid[id] {
			continue
		}
		ev := waitEvent{Task: id, Plan: v.taskPlan[id], State: t.State, From: seenTasks[id], Title: t.Title}
		switch {
		case slices.Contains(waitTaskEnd, t.State) && sc.wants(waitTaskFinished):
			ev.Event = waitTaskFinished
		case slices.Contains(waitTaskHelp, t.State) && sc.wants(waitTaskNeedsHelp):
			ev.Event = waitTaskNeedsHelp
			ev.Command = fmt.Sprintf("brigada history --task %d", id)
		default:
			continue
		}
		out = append(out, ev)
	}
	if sc.wants(waitReport) {
		for _, r := range reports {
			if r.EventID <= seen.Report {
				continue
			}
			head := firstNLines(r.Text, reportHeadLines)
			out = append(out, waitEvent{Event: waitReport, Job: r.JobID, Project: r.ProjectID,
				Head: head, Truncated: head != strings.TrimRight(r.Text, "\n"),
				Command: fmt.Sprintf("brigada report --job %d", r.JobID)})
		}
	}
	if sc.wants(waitCooling) {
		seenCool := map[string]bool{}
		for _, a := range seen.Cooling {
			seenCool[a] = true
		}
		agents := make([]string, 0, len(v.cooling))
		for a := range v.cooling {
			agents = append(agents, a)
		}
		slices.Sort(agents)
		scoped := sc.plan != 0 || sc.task != 0
		for _, a := range agents {
			var h engine.HeldJob
			if !scoped {
				// No scope: one event per agent, the first held job kept.
				if seenCool[a] {
					continue
				}
				h = v.cooling[a][0]
			} else {
				// Scoped: one event per agent naming the in-scope held job
				// with the lowest id, when a task in scope waits for the
				// agent and none in scope did when the cursor was written.
				// A held job without a task — a foreman turn, a plan
				// review — names no plan, so it gives no event here.
				inScope := make([]engine.HeldJob, 0, len(v.cooling[a]))
				for _, x := range v.cooling[a] {
					if x.TaskID != 0 && sc.taskInScope(x.TaskID, v.taskPlan[x.TaskID]) {
						inScope = append(inScope, x)
					}
				}
				slices.SortFunc(inScope, func(x, y engine.HeldJob) int { return cmp.Compare(x.ID, y.ID) })
				if len(inScope) == 0 || !coolingNews(seen, a, inScope) {
					continue
				}
				h = inScope[0]
			}
			out = append(out, waitEvent{Event: waitCooling, Agent: a, Task: h.TaskID, Plan: v.taskPlan[h.TaskID], Job: h.ID, Until: h.Until,
				Reason: "a queued job waits for this cooling agent"})
		}
	}
	return out
}

// coolingNews says whether a scoped cooling event is new: some task in
// scope waiting for the agent now was not when the cursor was written.
// A cursor written before the task ids were kept names the agent without
// them; the waiting work is then reported once more, a repeat being
// harmless where a missed event is the bug.
func coolingNews(seen waitState, agent string, inScope []engine.HeldJob) bool {
	have := map[int64]bool{}
	for _, id := range seen.CoolingTasks[agent] {
		have[id] = true
	}
	for _, h := range inScope {
		if !have[h.TaskID] {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[int64]V) []int64 {
	keys := make([]int64, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// firstNLines keeps s's first n lines, without a trailing newline.
func firstNLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// waitReader is what wait asks of the API client: one read per poll, the
// status with the reports after an id. Tests stub it.
type waitReader interface {
	Status(ctx context.Context) (api.Status, error)
	StatusSince(ctx context.Context, all bool, since int64) (api.Status, error)
}

// waitLoop is wait's body after the flags: poll until something in scope
// changed, the engine stops answering or the deadline passes. seen is
// the cursor's state, nil when none was given. runner reports "up",
// "down" or "" (unknown); sleep waits out one interval or the context.
type waitLoop struct {
	reader   waitReader
	runner   func() string
	scope    waitScope
	seen     *waitState
	interval time.Duration
	deadline time.Time // zero: none
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
}

// run returns the line to print and the exit code.
func (l waitLoop) run(ctx context.Context) (waitOutput, int, error) {
	var seen waitState
	if l.seen != nil {
		// A cursor's report id is where the first read starts.
		seen = *l.seen
	}
	var last waitView
	first := true
	// scopeRead is set once a full read did not find the scoped plan or
	// task either: it does not exist yet, and when it does it is live,
	// which the default view always lists.
	scopeRead := false
	for {
		var st api.Status
		var err error
		if first && l.seen == nil {
			st, err = l.reader.Status(ctx)
		} else {
			st, err = l.reader.StatusSince(ctx, false, seen.Report)
		}
		// failed ends the wait on a read that failed: an error the
		// engine answered, or the engine down, with the cursor what was
		// seen; before a first read without one there is nothing to carry.
		failed := func(err error) (waitOutput, int, error) {
			var se *api.StatusError
			if errors.As(err, &se) || ctx.Err() != nil {
				return waitOutput{}, 1, err
			}
			var cursor *waitState
			if !first || l.seen != nil {
				cursor = &seen
			}
			return l.output([]waitEvent{engineDownEvent}, last, cursor), waitExitEngineDown, nil
		}
		if err != nil {
			return failed(err)
		}
		// Without a cursor, the report the first read saw is the
		// baseline's: what a later read returns after it is news.
		var baseReport int64
		if first && l.seen == nil && st.Report != nil {
			baseReport = st.Report.EventID
		}
		known := &seen
		if first {
			known = l.seen
		}
		if l.missing(st, known, !scopeRead) {
			// The default view keeps only the newest finished plans: a
			// watched plan or task that left it finished out of sight, so
			// this one poll reads every plan.
			since := seen.Report
			if first && l.seen == nil {
				since = baseReport
			}
			full, err := l.reader.StatusSince(ctx, true, since)
			if err != nil {
				// Not the windowed view instead: the missing plan would
				// leave the cursor unreported.
				return failed(err)
			}
			st = full
			scopeRead = true
		}
		v := newWaitView(st, l.runner())
		if first {
			first = false
			if l.seen != nil {
				seen = *l.seen
			} else {
				// No cursor: what has already happened is the baseline,
				// except what stands waiting on someone — the needs-you
				// queue, a stopped runner — and the scoped plan or task
				// itself, which are reported at once.
				seen = v.state()
				// Not the view's report: a full read's may be newer.
				seen.Report = baseReport
				seen.Needs, seen.Runner = nil, ""
				if l.scope.plan != 0 {
					dropID(seen.Plans, l.scope.plan)
				}
				if l.scope.task != 0 {
					dropID(seen.Tasks, l.scope.task)
				}
			}
		}
		evs := diffWait(seen, v, st.Reports, l.scope)
		seen = advance(seen, v, st.Reports, l.scope)
		last = v
		if len(evs) > 0 {
			return l.output(evs, v, &seen), 0, nil
		}
		if !l.deadline.IsZero() && !l.now().Before(l.deadline) {
			return l.output([]waitEvent{{Event: waitTimeout}}, v, &seen), waitExitTimeout, nil
		}
		d := l.interval
		if !l.deadline.IsZero() {
			d = min(d, l.deadline.Sub(l.now()))
		}
		if err := l.sleep(ctx, d); err != nil {
			return waitOutput{}, 1, err
		}
	}
}

// advance is the seen state after a poll: the view, with the report id
// moved past what the poll read. The status's report is read before the
// reports are, so one that lands in between is only among the reports:
// the id is never below the last of them. A read that came back full may
// have left newer reports unread, so the id stops at the last one read
// and the next poll or wait reads on from there.
func advance(seen waitState, v waitView, reports []engine.StatusReport, sc waitScope) waitState {
	s := v.state()
	if v.runner == "" {
		s.Runner = seen.Runner
	}
	s.Report = max(seen.Report, v.report)
	if n := len(reports); n > 0 {
		// Oldest first: the last one read has the highest id.
		last := reports[n-1].EventID
		if sc.wants(waitReport) && n >= engine.ReportsSinceLimit {
			s.Report = last
		} else {
			s.Report = max(s.Report, last)
		}
	}
	return s
}

// missing reports whether st, a default status view, lacks a plan or task
// the wait follows: the scoped plan or task, or a plan the cursor last saw
// unfinished, which has finished out of the view's window of finished
// plans or been removed. scoped false skips the scoped plan and task.
func (l waitLoop) missing(st api.Status, known *waitState, scoped bool) bool {
	plans := map[int64]bool{}
	tasks := map[int64]bool{}
	for _, p := range st.Plans {
		plans[p.ID] = true
		for _, t := range p.Tasks {
			tasks[t.ID] = true
		}
	}
	if scoped && ((l.scope.plan != 0 && !plans[l.scope.plan]) || (l.scope.task != 0 && !tasks[l.scope.task])) {
		return true
	}
	if known == nil {
		return false
	}
	for state, ids := range known.Plans {
		if slices.Contains(waitPlanEnd, state) {
			continue
		}
		for _, id := range ids {
			if !plans[id] {
				return true
			}
		}
	}
	return false
}

func dropID(m map[string][]int64, id int64) {
	for k, ids := range m {
		m[k] = slices.DeleteFunc(ids, func(x int64) bool { return x == id })
	}
}

// engineDownEvent is the event of an engine that does not answer.
var engineDownEvent = waitEvent{Event: waitEngineDown, Reason: "the engine is not answering; brigada start starts it"}

// output is the line to print. A nil cursor prints none: a wait that
// never read the status has nothing to carry over.
func (l waitLoop) output(evs []waitEvent, v waitView, cursor *waitState) waitOutput {
	needs := make([]engine.NeedsYouItem, 0, len(v.needs))
	keys := make([]string, 0, len(v.needs))
	for k := range v.needs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		needs = append(needs, v.needs[k])
	}
	out := waitOutput{Event: evs[0].Event, At: l.now().UTC().Format(time.RFC3339), Events: evs, NeedsYou: needs}
	if cursor != nil {
		out.Cursor = encodeCursor(*cursor)
	}
	return out
}

// waitRunnerProbe is runnerProbe; tests replace it.
var waitRunnerProbe = runnerProbe

// waitEngineRunning tells an engine that does not answer from a connection
// that failed otherwise; tests replace it.
var waitEngineRunning = lifecycle.EngineRunning

// runnerProbe reports the local runner as up, down or unknown from the
// pid its lock file names (§5.1), with signal 0: no lock is taken and
// nothing is written, so a runner starting meanwhile is never refused.
func runnerProbe(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "runner.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return "down"
	}
	if err != nil {
		return ""
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return "down"
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return "down"
	}
	return "up"
}

// parseWaitFor reads --for: a comma-separated list of categories, or
// "all".
func parseWaitFor(list string) (map[string]bool, error) {
	events := map[string]bool{}
	for _, w := range strings.Split(list, ",") {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if w == "all" {
			for _, evs := range waitCategories {
				for _, e := range evs {
					events[e] = true
				}
			}
			continue
		}
		evs, ok := waitCategories[w]
		if !ok {
			return nil, fmt.Errorf("--for: unknown event %q; want all or a list of %s", w, strings.Join(waitCategoryOrder, ", "))
		}
		for _, e := range evs {
			events[e] = true
		}
	}
	if len(events) == 0 {
		return nil, errors.New("--for names no event")
	}
	return events, nil
}

// runWait is `brigada wait` (§10): block until something an operator
// must act on happens, then print one JSON line and exit, so a coding
// agent that started it in the background is woken by its exit. It
// never starts the engine and only reads: one status read per poll.
func runWait(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("wait",
		"brigada wait [--plan ID] [--task ID] [--for LIST] [--cursor C] [--timeout D] [--interval D]",
		"Wait until something needs the operator, then print one JSON line and exit 0: a plan awaiting approval or finished, a task finished or needing help, a parked task's awaited task ended (wait_over), a new foreman report, a new needs-you entry, the runner stopped, a cooling agent holding work. Exit 3: the engine is not answering (it is never started); exit 4: --timeout passed.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	plan := fs.Int64("plan", 0, "report only this plan's events and its tasks' (a plan that does not exist yet is waited for)")
	task := fs.Int64("task", 0, "report only this task's events")
	forList := fs.String("for", "all", "the events to report, comma-separated: all, or "+strings.Join(waitCategoryOrder, ", "))
	cursor := fs.String("cursor", "", "the cursor the previous wait printed: report only what changed after it")
	timeout := fs.Duration("timeout", 0, "give up after this long and exit 4 (0: wait without limit)")
	interval := fs.Duration("interval", 5*time.Second, "how often to read the status (at least 1s)")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "wait takes no arguments, got %q", extra)
	}
	if *plan < 0 || *task < 0 {
		return usagef(stderr, "--plan and --task must be positive ids")
	}
	if *plan != 0 && *task != 0 {
		return usagef(stderr, "--plan cannot be combined with --task")
	}
	if *timeout < 0 {
		return usagef(stderr, "--timeout must not be negative")
	}
	if *interval < time.Second {
		return usagef(stderr, "--interval must be at least 1s")
	}
	events, err := parseWaitFor(*forList)
	if err != nil {
		return usagef(stderr, "%v", err)
	}
	var seen *waitState
	if *cursor != "" {
		s, err := decodeCursor(*cursor)
		if err != nil {
			return usagef(stderr, "%v", err)
		}
		seen = &s
	}
	loop := waitLoop{
		scope:    waitScope{plan: *plan, task: *task, events: events},
		seen:     seen,
		interval: *interval,
		now:      time.Now,
		sleep:    sleepCtx,
	}
	if *timeout > 0 {
		loop.deadline = time.Now().Add(*timeout)
	}
	emit := func(out waitOutput, code int) int {
		b, err := json.Marshal(out)
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintln(stdout, string(b))
		return code
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	loop.runner = func() string { return waitRunnerProbe(runnerStateDir(rt)) }
	var connErr bytes.Buffer
	client, code := connectClient(ctx, rt, "client", true, &connErr)
	if code != 0 {
		if waitEngineRunning(ctx, rt.paths.Socket) {
			// The engine answers: the failure is another one, a token
			// or the configuration, and says so itself.
			stderr.Write(connErr.Bytes())
			return code
		}
		return emit(loop.output([]waitEvent{engineDownEvent}, waitView{}, seen), waitExitEngineDown)
	}
	loop.reader = client
	out, code, err := loop.run(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	return emit(out, code)
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
