package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// amendPlanState is one plan_amend write (amendPlanTx) as its phases
// share it: what the prepare phase reads, what the graph and rule phases
// decide over it, and what the write phases put in the result. Each
// phase is a method, amendPlanTx runs the phases in the order they are
// defined here, and none commits: the caller owns the transaction as it
// always did.
type amendPlanState struct {
	e  *Engine
	tx *sql.Tx
	// project scopes the plan to one project as AmendPlan was asked; 0
	// names any.
	project, plan int64
	// am is the amendment as this write applies it: its Add carries the
	// default check, the resolved extra repositories and the narrow tool
	// grants.
	am     PlanAmendment
	now    time.Time
	nowStr string

	// The plan and its project, as prepare reads them: the project, the
	// state, and whether a review round is running — it reads the plan
	// as it was queued (§6.2), so the amendment's tasks wait for its
	// verdict.
	proj            int64  // the plan's project
	state           string // the plan's state as read
	reviewRoundLive bool
	// baseRef is the branch an added task starts from: the project's
	// land target when one is set, else its default branch.
	baseRef  string
	settings approvalSettings
	// nodes holds the plan's tasks, then those the amendment adds, and
	// existing counts the former. A task ref resolves to a node's index
	// through byID and byName.
	nodes    []amendNode
	existing int
	byID     map[int64]int
	byName   map[string]int
	// Per added task: what its prompts carry (§5.9, §5.10), and the
	// extra-repository record it carries.
	addSnaps     []TaskInstructions
	addExtraRecs []string

	// What the amendment does, as its rules admit it: node indexes, in
	// the amendment's order.
	cancelled    []int
	cancelReason map[int]string // per newly cancelled task, its reason verbatim; noCancelReason when blank
	retargeted   []int
	retiered     []int
	respecced    []int
	noted        []int
	// respecText is what each respec adds, which is all the plan rules
	// judge; the maps beside it are what each respec sets.
	respecText        map[int]string
	respecSkills      map[int][]string
	respecGrants      map[int][]string
	respecIssues      map[int]bool
	respecCommitLines map[int][]string

	// The rules' verdict.
	// amendReview says an active plan the amendment gives tasks to turns
	// reviewing over them (§6.2).
	amendReview bool
	// kept is the plan's tasks that stay, as the rules judge them.
	kept     []PlanTask
	newState string // the state the amendment leaves the plan in
	verdict  approvalVerdict
	// addedHold is per added task the hold reasons joined, "" when none;
	// respecHold is per respecified task, likewise. addedKinds and
	// respecKinds are those reasons' hold kinds, once each in reason
	// order: what the task_plan_held event persists (§6.3).
	addedHold   []string
	addedKinds  [][]string
	respecHold  map[int]string
	respecKinds map[int][]string

	// The result's summaries (§6.3 "Summaries and invariants"): the kept
	// shape the amendment leaves, projected before anything is written
	// (summarizeTx), and its growth against the plan's baseline.
	shape  PlanShape
	growth GrowthSummary

	// The three task-state statements writeTasksTx runs. Their literals
	// sit in amendPlanTx's own body because the park scan
	// (taskparkscan_test.go) attributes each literal to the function whose
	// AST holds it and allowlists all three at amendPlanTx there.
	cancelSQL, respecPendingSQL, insertSQL string

	res AmendPlanResult
}

// prepareTx reads the plan, its project and the rules' settings, and
// refuses what cannot be amended: an empty amendment; a plan out of the
// scope or missing (ErrNoPlan); a project that is not active; a plan
// that is not live (ErrPlanNotLive). The plan's tasks load as the node
// list the graph phases work on, with the indexes a task ref resolves
// through.
func (s *amendPlanState) prepareTx() error {
	tx := s.tx
	if len(s.am.Add) == 0 && len(s.am.Cancel) == 0 && len(s.am.Retarget) == 0 && len(s.am.Retier) == 0 && len(s.am.Respec) == 0 && len(s.am.Note) == 0 {
		return fmt.Errorf("nothing to amend: give tasks to add, cancel, retarget, retier, respec or note")
	}
	var state, baseRef string
	err := tx.QueryRow(`SELECT p.project_id, p.state, j.default_branch FROM plans p
		JOIN projects j ON j.id = p.project_id WHERE p.id = ?`, s.plan).Scan(&s.proj, &state, &baseRef)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && s.project != 0 && s.proj != s.project) {
		return ErrNoPlan
	}
	if err != nil {
		return fmt.Errorf("read plan %d: %w", s.plan, err)
	}
	if err := activeProjectTx(tx, s.proj); err != nil {
		return err
	}
	if state != "active" && state != planAwaitingApproval && state != planReviewing && state != planNeedsForeman {
		return fmt.Errorf("%w: plan %d is %s; only an active, awaiting, reviewing or parked plan is amended", ErrPlanNotLive, s.plan, state)
	}
	s.state, s.baseRef = state, baseRef
	// A running review round reads the plan as it was queued (§6.2):
	// tasks added or respecified under it stay pending and wait for the
	// round's verdict, which queues the next round over them — approve
	// included — instead of starting their work.
	if s.state == planReviewing && (len(s.am.Add) > 0 || len(s.am.Respec) > 0) {
		live, err := liveJobTx(tx, planReviewKey(s.plan))
		if err != nil {
			return err
		}
		s.reviewRoundLive = live != nil
	}

	nodes, err := loadAmendNodesTx(tx, s.plan)
	if err != nil {
		return err
	}
	s.nodes, s.existing = nodes, len(nodes)
	s.byID, s.byName = map[int64]int{}, map[string]int{}
	for i, n := range nodes {
		s.byID[n.id] = i
		if n.name != "" {
			s.byName[n.name] = i
		}
	}
	settings, err := projectApprovalTx(tx, s.proj)
	if err != nil {
		return err
	}
	s.settings = settings
	// A task the amendment adds starts from the project's land target
	// when one is set (§6.1, §6.3), as a created task does; the default
	// branch read above is the fallback.
	if t := settings.LandTarget; t != "" {
		s.baseRef = t
	}
	s.am.Add = settings.withDefaultCheck(s.am.Add)
	// The extra repositories (§5.8) of an added task resolve now, as the
	// default check does.
	extraDef, err := projectExtraReposTx(tx, s.proj)
	if err != nil {
		return err
	}
	s.am.Add, s.addExtraRecs, err = resolveTaskExtras(extraDef, s.am.Add, func(i int) string { return fmt.Sprintf("added task %d", i+1) })
	if err != nil {
		return err
	}
	s.addSnaps = make([]TaskInstructions, len(s.am.Add))
	return nil
}

// prepareAddedTasksTx validates each added task as a created one is,
// resolves what its prompts carry, and appends its node to the list.
func (s *amendPlanState) prepareAddedTasksTx() error {
	// What an added task's prompts carry resolves here, as a created
	// task's does (§5.9, §5.10), before anything is written.
	for i, t := range s.am.Add {
		if t.Retro {
			return fmt.Errorf("added task %d %q: plan_amend never adds a retro task; a retro is the one task of a plan_create answering the open retro offer (§14.1)", i+1, t.Name)
		}
		if err := validateTaskTierEffort(t); err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		if err := validateTaskCaps(t.Caps); err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		grants, err := validateToolGrants(t.ToolGrants)
		if err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		t.ToolGrants = grants
		s.am.Add[i].ToolGrants = grants // stored, held and leased in the narrow form
		if err := validateIssueLines(t.Closes, t.Refs); err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		if err := validateCommitLines(t.CommitLines); err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		if t.Spec == "" {
			return fmt.Errorf("added task %d: spec is required: the worker's task, verbatim (§1.4)", i+1)
		}
		if err := ValidateClass(t.Class); err != nil {
			return fmt.Errorf("added task %d %q: %w", i+1, t.Name, err)
		}
		label := t.Name
		if label == "" {
			label = fmt.Sprintf("added task %d", i+1)
		}
		ti, terr := resolveTaskInstructionsTx(s.tx, s.proj, label, t.Skills)
		if terr != nil {
			return terr
		}
		s.addSnaps[i] = ti
		if t.Name != "" {
			if j, dup := s.byName[t.Name]; dup {
				return fmt.Errorf("task name %q is already used by %s: names are unique in a plan", t.Name, s.nodes[j].label())
			}
			s.byName[t.Name] = len(s.nodes)
		}
		class := classOrDefault(t.Class)
		title := t.Title
		if title == "" {
			title = taskTitleOf(t.Spec)
		}
		s.nodes = append(s.nodes, amendNode{base: -1, cont: -1, name: t.Name, state: taskPending, spec: t.Spec, check: t.Check, class: class, title: title,
			extra: t.ExtraRepos, extraRec: s.addExtraRecs[i], grants: t.ToolGrants})
	}
	return nil
}

// resolve maps a task ref — a plan task's name, or its id as a decimal —
// to the node's index.
func (s *amendPlanState) resolve(ref string) (int, error) {
	if i, ok := s.byName[ref]; ok {
		return i, nil
	}
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		if i, ok := s.byID[id]; ok {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%q names no task of plan %d", ref, s.plan)
}

// liveDeps resolves a dependency list; a dependency that ended failed,
// cancelled or retired will never be done and is refused. A ref naming
// no task of the plan may name a landed task of another plan (§6.1):
// already satisfied, so no edge waits on it.
func (s *amendPlanState) liveDeps(owner int, refs []string) ([]int, error) {
	var out []int
	seen := map[int]bool{}
	for _, ref := range refs {
		j, err := s.resolve(ref)
		if err != nil {
			sat, why, cerr := crossPlanDepTx(s.tx, s.proj, ref)
			if cerr != nil {
				return nil, cerr
			}
			if sat {
				continue
			}
			if why != "" {
				return nil, fmt.Errorf("%s depends on %q: %s", s.nodes[owner].label(), ref, why)
			}
			return nil, fmt.Errorf("%s depends on %w", s.nodes[owner].label(), err)
		}
		if j == owner {
			return nil, fmt.Errorf("%s depends on itself", s.nodes[owner].label())
		}
		if st := s.nodes[j].state; st == taskCancelled || st == taskFailed || st == taskRetired {
			return nil, fmt.Errorf("%s depends on %s, which is %s and will never be done: re-point it or drop the dependency", s.nodes[owner].label(), s.nodes[j].label(), st)
		}
		if !seen[j] {
			seen[j] = true
			out = append(out, j)
		}
	}
	return out, nil
}

// planCancels marks each cancel on its node: a task that is added by
// this same amendment, done or retired is refused; one already
// cancelled, or cancelled earlier in this list, cancels nothing more.
func (s *amendPlanState) planCancels() error {
	s.cancelReason = map[int]string{}
	for _, c := range s.am.Cancel {
		i, err := s.resolve(c.Task)
		if err != nil {
			return fmt.Errorf("cancel: %w", err)
		}
		switch {
		case i >= s.existing:
			return fmt.Errorf("cancel: %s is added by this same amendment", s.nodes[i].label())
		case s.nodes[i].state == taskDone:
			return fmt.Errorf("cancel: %s is done", s.nodes[i].label())
		case s.nodes[i].state == taskRetired:
			return fmt.Errorf("cancel: %s is retired: a retired task is settled, nothing cancels it", s.nodes[i].label())
		case s.nodes[i].state == taskCancelled || s.nodes[i].cancelNow:
			continue
		}
		s.nodes[i].skipApproved = s.am.SkipApproved
		s.nodes[i].cancelNow = true
		s.nodes[i].state = taskCancelled
		s.cancelled = append(s.cancelled, i)
		s.cancelReason[i] = c.Reason
		if strings.TrimSpace(c.Reason) == "" {
			s.cancelReason[i] = noCancelReason
		}
	}
	return nil
}

// planRetargets takes each re-point onto its node: only a pending task,
// or a stranded done one, is re-pointed, and never twice.
func (s *amendPlanState) planRetargetsTx() error {
	// A re-point may also free a stranded done task (§6.2): one whose
	// landing can never happen because a dependency was cancelled or
	// failed. The blockage is read as the closing rule reads it, over
	// the node set the cancels above already shaped.
	strandedNow, err := planStrandedTx(s.tx, s.nodes)
	if err != nil {
		return err
	}
	for _, rt := range s.am.Retarget {
		i, err := s.resolve(rt.Task)
		if err != nil {
			return fmt.Errorf("retarget: %w", err)
		}
		if i >= s.existing {
			return fmt.Errorf("retarget: %s is added by this same amendment", s.nodes[i].label())
		}
		if s.nodes[i].state != taskPending {
			// The one done task that may be re-pointed (§6.2) is a
			// stranded one: its approved result stands, its branch is
			// unchanged, and dropping or replacing the dead dependency
			// makes it landable without running again. A task stacked
			// on the dead dependency's branch cannot (§7.1): its diff
			// is built on the cancelled work, and a follow-up task on
			// a new base is the way.
			if _, stranded := strandedNow[i]; !stranded {
				return fmt.Errorf("retarget: %s is %s; only a waiting (pending) task's dependencies are re-pointed", s.nodes[i].label(), s.nodes[i].state)
			}
			stacked, serr := stackedOnDeadDepTx(s.tx, s.nodes, i)
			if serr != nil {
				return serr
			}
			if stacked >= 0 {
				return fmt.Errorf("retarget: %s is stacked on %s, which is %s: it carries or relies on the cancelled work and must be restarted on a new base by a follow-up task",
					s.nodes[i].label(), s.nodes[stacked].label(), s.nodes[stacked].state)
			}
		}
		if s.nodes[i].retargetedBy {
			return fmt.Errorf("retarget: %s is re-pointed twice", s.nodes[i].label())
		}
		s.nodes[i].retargetedBy = true
		s.retargeted = append(s.retargeted, i)
	}
	return nil
}

// planRetiers takes each retier onto its node: a pending, ready or
// needs_foreman task changes tier or effort, and never twice in one
// amendment.
func (s *amendPlanState) planRetiers() error {
	seenRetier := map[int]bool{}
	for _, rt := range s.am.Retier {
		i, err := s.resolve(rt.Task)
		if err != nil {
			return fmt.Errorf("retier: %w", err)
		}
		switch s.nodes[i].state {
		case taskPending, taskReady, taskNeedsForeman:
		default:
			return fmt.Errorf("retier: %s is %s; only pending, ready or needs_foreman tasks can change tier or effort", s.nodes[i].label(), s.nodes[i].state)
		}
		if i >= s.existing || seenRetier[i] {
			return fmt.Errorf("retier: %s is added or retiered twice in this amendment", s.nodes[i].label())
		}
		if err := adapter.ValidateTier(rt.Tier); err != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
		}
		if err := adapter.ValidateTaskEffort(rt.Effort); err != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
		}
		if err := validateReviewTierEffort(rt.ReviewTier, rt.ReviewEffort); err != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
		}
		if err := validateTaskCaps(rt.Caps); err != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
		}
		seenRetier[i] = true
		s.retiered = append(s.retiered, i)
	}
	return nil
}

// planRespecs takes each spec edit onto its node: a pending task alone,
// with no job yet, has its spec changed, never twice in one amendment.
// The node carries the edited spec, and the grants, issue numbers and
// commit lines the edit sets, for the rules and the write to read.
func (s *amendPlanState) planRespecs() error {
	// A spec edit takes a task that has no job yet: only a pending one.
	s.respecText = map[int]string{}
	s.respecSkills = map[int][]string{}
	s.respecGrants = map[int][]string{}
	s.respecIssues = map[int]bool{}
	s.respecCommitLines = map[int][]string{}
	for _, rs := range s.am.Respec {
		i, err := s.resolve(rs.Task)
		if err != nil {
			return fmt.Errorf("respec: %w", err)
		}
		if i >= s.existing {
			return fmt.Errorf("respec: %s is added by this same amendment; give its final spec in add", s.nodes[i].label())
		}
		if s.nodes[i].state != taskPending {
			return fmt.Errorf("respec: %s is %s; only a pending task, with no job yet, has its spec changed: for a task that has started, add a follow-up task", s.nodes[i].label(), s.nodes[i].state)
		}
		if _, dup := s.respecText[i]; dup {
			return fmt.Errorf("respec: %s is respecified twice in this amendment", s.nodes[i].label())
		}
		if strings.TrimSpace(rs.Spec) == "" {
			return fmt.Errorf("respec %s: spec is required", s.nodes[i].label())
		}
		switch rs.Mode {
		case "", RespecReplace:
			s.nodes[i].spec = rs.Spec
		case RespecAppend:
			s.nodes[i].spec = strings.TrimRight(s.nodes[i].spec, "\n") + "\n\n" + rs.Spec
		default:
			return fmt.Errorf("respec %s: mode %q is not replace or append", s.nodes[i].label(), rs.Mode)
		}
		grants, err := validateToolGrants(rs.ToolGrants)
		if err != nil {
			return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
		}
		rs.ToolGrants = grants
		if s.nodes[i].retro && len(rs.Closes) > 0 {
			return fmt.Errorf("respec %s: %w", s.nodes[i].label(), retroNamesError([]string{"closes"}))
		}
		if rs.Closes != nil || rs.Refs != nil {
			closes, refs := s.nodes[i].closes, s.nodes[i].refs
			if rs.Closes != nil {
				closes = rs.Closes
			}
			if rs.Refs != nil {
				refs = rs.Refs
			}
			if err := validateIssueLines(closes, refs); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
			s.nodes[i].closes, s.nodes[i].refs = closes, refs
			s.respecIssues[i] = true
		}
		if err := validateCommitLines(rs.CommitLines); err != nil {
			return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
		}
		s.respecCommitLines[i] = rs.CommitLines
		s.respecText[i] = rs.Spec
		s.respecSkills[i] = rs.Skills
		s.respecGrants[i] = rs.ToolGrants
		if rs.ToolGrants != nil {
			s.nodes[i].grants = rs.ToolGrants
		}
		s.respecced = append(s.respecced, i)
	}
	return nil
}

// planNotes takes each note onto its node: a note rides a task that has
// not settled and that this amendment does not cancel, once.
func (s *amendPlanState) planNotes() error {
	// A note (§6.2) rides a task that has not settled: pending, ready,
	// running or parked alike. The next job it creates carries it.
	notedSeen := map[int]bool{}
	for _, nt := range s.am.Note {
		i, err := s.resolve(nt.Task)
		if err != nil {
			return fmt.Errorf("note: %w", err)
		}
		if i >= s.existing {
			return fmt.Errorf("note: %s is added by this same amendment; its spec carries what it needs", s.nodes[i].label())
		}
		switch s.nodes[i].state {
		case taskDone, taskCancelled, taskRetired:
			return fmt.Errorf("note: %s is %s; a settled task runs no next job to carry a note", s.nodes[i].label(), s.nodes[i].state)
		}
		if s.nodes[i].cancelNow {
			return fmt.Errorf("note: %s is cancelled by this same amendment", s.nodes[i].label())
		}
		if notedSeen[i] {
			return fmt.Errorf("note: %s is noted twice in this amendment", s.nodes[i].label())
		}
		notedSeen[i] = true
		s.noted = append(s.noted, i)
	}
	return nil
}

// pickBase resolves a named base, which must be one of the owner's
// deps; -1 when none is named.
func (s *amendPlanState) pickBase(owner int, ref string) (int, error) {
	if ref == "" {
		return -1, nil
	}
	if j, err := s.resolve(ref); err == nil {
		for _, d := range s.nodes[owner].deps {
			if d == j {
				return j, nil
			}
		}
	}
	if err := CheckBaseFetchable(ref); err != nil {
		return -1, fmt.Errorf("%s has %w", s.nodes[owner].label(), err)
	}
	return -1, fmt.Errorf("%s has base %q, which is not one of its deps: a base is a task it depends on", s.nodes[owner].label(), ref)
}

// pickContinue does the same for a named continued dep.
func (s *amendPlanState) pickContinue(owner int, ref string) (int, error) {
	if ref == "" {
		return -1, nil
	}
	if j, err := s.resolve(ref); err == nil {
		for _, d := range s.nodes[owner].deps {
			if d == j {
				return j, nil
			}
		}
	}
	return -1, fmt.Errorf("%s continues %q, which is not one of its deps: a continued dep is a task it depends on", s.nodes[owner].label(), ref)
}

// alignContinue applies the base rule (§6.1): the continued dep is the
// task's base, so a base naming another dep is refused and an unnamed
// base defaults to it.
func (s *amendPlanState) alignContinue(owner, base, cont int, baseRef, contRef string) (int, error) {
	switch {
	case cont < 0:
		return base, nil
	case base < 0:
		return cont, nil
	case base != cont:
		return -1, fmt.Errorf("%s has base %q but continues %q: a continuing task's base is its continued dep",
			s.nodes[owner].label(), baseRef, contRef)
	}
	return base, nil
}

// repointDepsTx resolves the dependencies of each re-pointed and added
// task after the cancels, against the whole amended node set, so a task
// cannot wait on one this amendment cancels, and aligns each base and
// continued dep with them.
func (s *amendPlanState) repointDepsTx() error {
	for _, i := range s.retargeted {
		var refs []string
		var base, cont string
		for _, rt := range s.am.Retarget {
			if j, _ := s.resolve(rt.Task); j == i {
				refs, base, cont = rt.Deps, rt.Base, rt.Continue
			}
		}
		deps, err := s.liveDeps(i, refs)
		if err != nil {
			return fmt.Errorf("retarget: %w", err)
		}
		s.nodes[i].deps = deps
		if s.nodes[i].base, err = s.pickBase(i, base); err != nil {
			return fmt.Errorf("retarget: %w", err)
		}
		if s.nodes[i].cont, err = s.pickContinue(i, cont); err != nil {
			return fmt.Errorf("retarget: %w", err)
		}
		if s.nodes[i].base, err = s.alignContinue(i, s.nodes[i].base, s.nodes[i].cont, base, cont); err != nil {
			return fmt.Errorf("retarget: %w", err)
		}
	}
	for k, t := range s.am.Add {
		i := s.existing + k
		deps, err := s.liveDeps(i, t.Deps)
		if err != nil {
			return err
		}
		s.nodes[i].deps = deps
		if s.nodes[i].base, err = s.pickBase(i, t.Base); err != nil {
			return err
		}
		if s.nodes[i].cont, err = s.pickContinue(i, t.Continue); err != nil {
			return err
		}
		if s.nodes[i].base, err = s.alignContinue(i, s.nodes[i].base, s.nodes[i].cont, t.Base, t.Continue); err != nil {
			return err
		}
	}
	return nil
}

// checkCycle runs the whole graph, as plan_create validates: no cycle.
// Names and deps were checked above; the search runs on node indexes, so
// no user name can collide with anything.
func (s *amendPlanState) checkCycle() error {
	graph := make([][]int, len(s.nodes))
	for i, n := range s.nodes {
		graph[i] = n.deps
	}
	if c := findCycle(graph); c != nil {
		names := make([]string, len(c))
		for k, idx := range c {
			names[k] = s.nodes[idx].label()
		}
		return fmt.Errorf("dependency cycle: %s", strings.Join(names, " -> "))
	}
	return nil
}

// checkCancelledDependents refuses a cancel that leaves a dependent
// pointing at the cancelled task (§6.2).
func (s *amendPlanState) checkCancelledDependents() error {
	// Cancelling with dependents (§6.2): a cancelled task must not leave
	// a dependent pointing at it. A dependent is covered in this same
	// amendment only by being cancelled too or — when pending, with no
	// job yet — re-pointed off the cancelled task, which the dep
	// resolution above already moved. A dependent that already ended
	// cancelled, failed or retired cannot continue work, so it never
	// blocks. Every other state has a job, a branch or an approved
	// result built on the cancelled task's branch, and the whole
	// amendment is refused, each offender named with its state.
	for _, i := range s.cancelled {
		var offenders []string
		for d := range s.nodes {
			if d == i || !slices.Contains(s.nodes[d].deps, i) {
				continue
			}
			if s.nodes[d].state == taskCancelled || s.nodes[d].state == taskFailed || s.nodes[d].state == taskRetired {
				continue
			}
			offenders = append(offenders, fmt.Sprintf("%s (%s)", s.nodes[d].label(), s.nodes[d].state))
		}
		if len(offenders) > 0 {
			return fmt.Errorf("cancel: %s has dependents built on its branch: %s; cancel each in this same amendment, or re-point a pending one off it",
				s.nodes[i].label(), strings.Join(offenders, ", "))
		}
	}
	return nil
}

// summarizeTx computes the summaries the result carries (§6.3 "Summaries
// and invariants"): the kept shape the amendment leaves — keptShapeTx's
// projection, which the rules below hold by — and its growth against the
// plan's baseline, which the step before made sure stands for an active
// plan. The same evaluation fills a hold's reason (judgeRulesTx,
// planReviewAppliedTx), so the result never disagrees with one.
func (s *amendPlanState) summarizeTx() error {
	shape, err := s.keptShapeTx()
	if err != nil {
		return err
	}
	base, err := readApprovedShapeTx(s.tx, s.plan)
	if err != nil {
		return err
	}
	s.shape = shape
	s.growth = growthSummaryOf(base, shape, len(s.am.Add), s.settings.AmendmentGrowthMaxPct)
	return nil
}

// judgeRulesTx judges the amendment by the approval rules (§6.3) and
// computes the state it leaves the plan in.
func (s *amendPlanState) judgeRulesTx() error {
	// An active plan is judged by what it adds: only the added tasks and
	// the text a respec adds are checked against the per-task rules — a
	// class outside the allowed set, a protected path, an extra
	// repository (added tasks only), a check other than the project's
	// default_check — and one that trips is held alone, its own
	// needs-you line naming the rule, while the plan stays active.
	// gate_plan never applies to a plan already running; the task count
	// does — an amendment that grows the plan past approval_max_tasks
	// holds the added tasks (below). An awaiting plan is re-evaluated
	// whole, as at creation, and stays awaiting. An active plan the
	// project reviews (§6.2) holds its added and respecified tasks
	// pending instead: the plan turns reviewing, the per-task rules wait
	// for the verdict, and a reviewing plan amended is the foreman's
	// answer to a changes verdict, which starts the next round.
	review := s.e.planReview(s.settings)
	s.amendReview = review.On && s.state == "active" && (len(s.am.Add) > 0 || len(s.respecced) > 0)
	var keptRetro int64 // the kept retro task's id; plan_amend adds none
	for _, n := range s.nodes {
		if n.state != taskCancelled {
			s.kept = append(s.kept, PlanTask{Spec: n.spec, Check: n.check, Class: n.class, ExtraRepos: n.extra, ToolGrants: n.grants, Retro: n.retro})
			if n.retro {
				keptRetro = n.id
			}
		}
	}
	s.newState = s.state
	// A parked plan's amendment is the foreman's answer to the changes
	// verdict that parked it (§6.2): the answer re-enters the review —
	// round 2 — and the review's own conclusion sets the state the plan
	// reaches; the review phase runs after the writes.
	if s.state == planNeedsForeman {
		s.newState = planReviewing
	}
	s.addedHold = make([]string, len(s.am.Add))
	s.addedKinds = make([][]string, len(s.am.Add))
	s.respecHold, s.respecKinds = map[int]string{}, map[int][]string{}
	switch {
	case s.amendReview:
		s.newState = planReviewing
	case s.state == "active":
		for _, i := range s.respecced {
			// A respec's grants (§6.1) are judged as it names them; one
			// that keeps the task's grants adds none to judge.
			if holds := s.settings.taskHolds(PlanTask{Spec: s.respecText[i], Check: s.nodes[i].check, Class: s.nodes[i].class, ToolGrants: s.respecGrants[i]}); len(holds) > 0 {
				s.respecHold[i], s.respecKinds[i] = holdReason(holds), holdKinds(holds)
			}
		}
		for k := range s.am.Add {
			n := s.nodes[s.existing+k]
			if holds := s.settings.taskHolds(PlanTask{Spec: n.spec, Check: n.check, Class: n.class, ExtraRepos: n.extra, ToolGrants: n.grants}); len(holds) > 0 {
				s.addedHold[k], s.addedKinds[k] = holdReason(holds), holdKinds(holds)
			}
		}
		// The task-count envelope reaches an amendment (§6.3): growing an
		// active plan past approval_max_tasks holds the tasks the
		// amendment adds at the plan gate, with the max_tasks reason
		// naming the post-amendment total, while the plan stays active
		// and its other work runs on. gate_plan still never holds an
		// amendment.
		if why := s.settings.maxTasksHold(len(s.kept)); why != "" {
			for k := range s.am.Add {
				s.addedHold[k], s.addedKinds[k] = joinReason(s.addedHold[k], why), appendKind(s.addedKinds[k], holdMaxTasks)
			}
		}
		// The amendment-growth rule follows the count (§6.3): the kept
		// shape the amendment leaves past its baseline's allowance holds
		// the tasks it adds, and only those — an amendment adding none
		// holds nothing for growth, whatever a dimension reads.
		if why, ok, err := s.growthHoldTx(); err != nil {
			return err
		} else if ok {
			for k := range s.am.Add {
				s.addedHold[k], s.addedKinds[k] = joinReason(s.addedHold[k], why), appendKind(s.addedKinds[k], holdAmendGrowth)
			}
		}
	default:
		// The plan stays awaiting approval whatever the verdict finds:
		// only the user's decision moves it.
		if s.state == planAwaitingApproval {
			s.verdict = s.settings.evaluate(s.kept)
			if s.verdict.Retro {
				var err error
				if s.verdict.RetroOffered, err = retroOfferedCountTx(s.tx, keptRetro); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// writeTasksTx writes the rows of the tasks the amendment names, in
// the one order the result keeps: the cancels first, then the retiers,
// the respecs, the notes and the adds. Each task's events ride its own
// writes.
func (s *amendPlanState) writeTasksTx() error {
	tx, e, now, nowStr := s.tx, s.e, s.now, s.nowStr
	s.res = AmendPlanResult{PlanID: s.plan, State: s.newState, Shape: s.shape, Growth: s.growth}
	// Cancels first: a cancelled task's live jobs stop with it, and one
	// task_cancelled_by_amend event carries the plan, the reason verbatim
	// — "no reason given" when blank — and who asked. A cancel also
	// settles the task (§13.2): settled_at starts the branch-retention
	// window, for its branch can never land again.
	for _, i := range s.cancelled {
		if err := e.cancelTaskJobsTx(tx, s.nodes[i].id, "task cancelled by plan_amend", now); err != nil {
			return err
		}
		if _, err := tx.Exec(s.cancelSQL,
			taskCancelled, s.nodes[i].skipApproved, nowStr, nowStr, s.nodes[i].id); err != nil {
			return fmt.Errorf("cancel task %d: %w", s.nodes[i].id, err)
		}
		if _, err := appendEventTx(tx, evTaskCancelledByAmend, s.proj, s.nodes[i].id, 0,
			eventPayload{Status: taskCancelled, Plan: s.plan, Reason: s.cancelReason[i], Caller: s.am.Caller}, now); err != nil {
			return err
		}
		s.res.Cancelled = append(s.res.Cancelled, s.nodes[i].id)
		// A parked task that waits for the cancelled one learns it
		// ended (§6.1).
		if err := e.waitOverTx(tx, s.nodes[i].id, now); err != nil {
			return err
		}
	}
	for k, i := range s.retiered {
		rt := s.am.Retier[k]
		// A new effort sets the effective effort with it; a tier change
		// alone resets the effective effort to the task's own (§8: the
		// escalation ladder starts over on the new tier).
		if _, err := tx.Exec(`UPDATE tasks SET
			tier = CASE WHEN ? = '' THEN tier ELSE ? END,
			effective_tier = CASE WHEN ? = '' THEN effective_tier ELSE ? END,
			effective_effort = CASE WHEN ? <> '' THEN ? WHEN ? <> '' THEN effort ELSE effective_effort END,
			effort = CASE WHEN ? = '' THEN effort ELSE ? END,
			review_tier = CASE WHEN ? = '' THEN review_tier ELSE ? END,
			review_effort = CASE WHEN ? = '' THEN review_effort ELSE ? END,
			updated_at = ? WHERE id = ?`,
			rt.Tier, rt.Tier, rt.Tier, rt.Tier, rt.Effort, rt.Effort, rt.Tier, rt.Effort, rt.Effort,
			rt.ReviewTier, rt.ReviewTier, rt.ReviewEffort, rt.ReviewEffort, nowStr, s.nodes[i].id); err != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
		}
		if len(rt.Caps) > 0 {
			var recorded string
			if err := tx.QueryRow(`SELECT caps FROM tasks WHERE id = ?`, s.nodes[i].id).Scan(&recorded); err != nil {
				return fmt.Errorf("retier %s: read caps: %w", s.nodes[i].label(), err)
			}
			if _, err := tx.Exec(`UPDATE tasks SET caps = ?, updated_at = ? WHERE id = ?`,
				mergeTaskCaps(recorded, rt.Caps), nowStr, s.nodes[i].id); err != nil {
				return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
			}
		}
		// A task that has not started takes the current texts and
		// skills (§5.9 'Versioning'); a started task keeps its record.
		started, serr := taskStartedTx(tx, s.nodes[i].id)
		if serr != nil {
			return fmt.Errorf("retier %s: %w", s.nodes[i].label(), serr)
		}
		if !started {
			if err := reresolveTaskInstructionsTx(tx, s.proj, s.nodes[i].id, s.nodes[i].label(), rt.Skills, now); err != nil {
				return fmt.Errorf("retier %s: %w", s.nodes[i].label(), err)
			}
		}
		s.res.Retiered = append(s.res.Retiered, s.nodes[i].id)
	}
	for _, i := range s.respecced {
		// A respecified task a rule holds parks through the one park
		// function, which tells an entry from a task already held; any
		// other returns to pending. The event carries the rules' kinds.
		held := eventPayload{Status: taskNeedsForeman, Reason: s.respecHold[i], HoldKinds: s.respecKinds[i]}
		if s.respecHold[i] != "" {
			if _, err := tx.Exec(`UPDATE tasks SET spec = ?, updated_at = ? WHERE id = ?`,
				s.nodes[i].spec, nowStr, s.nodes[i].id); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
			if err := e.parkTaskTx(tx, s.nodes[i].id, keepLandCause, evTaskPlanHeld, held, now); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
		} else if _, err := tx.Exec(s.respecPendingSQL,
			s.nodes[i].spec, taskPending, nowStr, s.nodes[i].id); err != nil {
			return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
		}
		if err := recordTaskSpecTx(tx, s.proj, s.nodes[i].id, s.nodes[i].spec, now); err != nil {
			return err
		}
		if s.respecHold[i] != "" {
			if _, err := appendEventTx(tx, evTaskPlanHeld, s.proj, s.nodes[i].id, 0, held, now); err != nil {
				return err
			}
			s.res.Held = append(s.res.Held, HeldTask{TaskID: s.nodes[i].id, Name: s.nodes[i].name, Reason: s.respecHold[i]})
		}
		// A pending task has no job yet, so it has not started: the
		// edit re-resolves its texts and skills (§5.9 'Versioning').
		if err := reresolveTaskInstructionsTx(tx, s.proj, s.nodes[i].id, s.nodes[i].label(), s.respecSkills[i], now); err != nil {
			return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
		}
		if s.respecGrants[i] != nil {
			if _, err := tx.Exec(`UPDATE tasks SET tool_grants = ?, updated_at = ? WHERE id = ?`,
				taskToolGrantsJSON(s.respecGrants[i]), nowStr, s.nodes[i].id); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
		}
		if s.respecIssues[i] {
			if _, err := tx.Exec(`UPDATE tasks SET closes = ?, refs = ?, updated_at = ? WHERE id = ?`,
				issueLinesJSON(s.nodes[i].closes), issueLinesJSON(s.nodes[i].refs), nowStr, s.nodes[i].id); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
		}
		if s.respecCommitLines[i] != nil {
			if _, err := tx.Exec(`UPDATE tasks SET commit_lines = ?, updated_at = ? WHERE id = ?`,
				commitLinesJSON(s.respecCommitLines[i]), nowStr, s.nodes[i].id); err != nil {
				return fmt.Errorf("respec %s: %w", s.nodes[i].label(), err)
			}
		}
		s.res.Respecced = append(s.res.Respecced, s.nodes[i].id)
	}
	for k, i := range s.noted {
		if err := setTaskNoteTx(tx, s.proj, s.nodes[i].id, s.am.Note[k].Note, s.am.Caller, now); err != nil {
			return fmt.Errorf("note %s: %w", s.nodes[i].label(), err)
		}
		s.res.Noted = append(s.res.Noted, s.nodes[i].id)
	}
	setupRec, err := taskProjectSetupTx(tx, s.proj)
	if err != nil {
		return err
	}
	for k := range s.am.Add {
		i := s.existing + k
		// An added task is inserted pending; one a rule holds then parks
		// through the one park function, its entry into needs_foreman.
		r, err := tx.Exec(s.insertSQL,
			s.plan, s.nodes[i].name, s.nodes[i].title, s.nodes[i].spec, s.nodes[i].check, s.nodes[i].class, taskPending, s.baseRef, taskCapsJSON(s.am.Add[k].Caps), setupRec, s.nodes[i].extraRec, taskTier(s.am.Add[k].Tier), taskTier(s.am.Add[k].Tier), s.am.Add[k].Effort, s.am.Add[k].Effort, s.am.Add[k].ReviewTier, s.am.Add[k].ReviewEffort, s.am.Add[k].WaitLanded, taskToolGrantsJSON(s.am.Add[k].ToolGrants), issueLinesJSON(s.am.Add[k].Closes), issueLinesJSON(s.am.Add[k].Refs), commitLinesJSON(s.am.Add[k].CommitLines), nowStr, nowStr)
		if err != nil {
			return fmt.Errorf("create the task: %w", err)
		}
		if s.nodes[i].id, err = r.LastInsertId(); err != nil {
			return fmt.Errorf("create the task: last insert id: %w", err)
		}
		// Under plan review the verdict judges the addition; the mark
		// tells it apart from the batch's respecified tasks.
		if s.newState == planReviewing {
			if _, err := tx.Exec(`UPDATE tasks SET amend_added = 1 WHERE id = ?`, s.nodes[i].id); err != nil {
				return fmt.Errorf("mark task %d as added: %w", s.nodes[i].id, err)
			}
		}
		if err := recordTaskSpecTx(tx, s.proj, s.nodes[i].id, s.nodes[i].spec, now); err != nil {
			return err
		}
		if err := recordTaskInstructionsTx(tx, s.nodes[i].id, s.addSnaps[k], now); err != nil {
			return err
		}
		if s.addedHold[k] != "" {
			held := eventPayload{Status: taskNeedsForeman, Reason: s.addedHold[k], HoldKinds: s.addedKinds[k]}
			if err := e.parkTaskTx(tx, s.nodes[i].id, keepLandCause, evTaskPlanHeld, held, now); err != nil {
				return err
			}
			if _, err := appendEventTx(tx, evTaskPlanHeld, s.proj, s.nodes[i].id, 0, held, now); err != nil {
				return err
			}
			s.res.Held = append(s.res.Held, HeldTask{TaskID: s.nodes[i].id, Name: s.nodes[i].name, Reason: s.addedHold[k]})
		}
		s.res.Added = append(s.res.Added, CreatedTask{TaskID: s.nodes[i].id, Name: s.nodes[i].name})
	}
	return nil
}

// recordDepsTx writes the node's dependency edges to task_deps.
func (s *amendPlanState) recordDepsTx(i int) error {
	for _, j := range s.nodes[i].deps {
		if _, err := s.tx.Exec(`INSERT INTO task_deps (plan_id, task_id, depends_on_task_id, is_base, is_continue) VALUES (?, ?, ?, ?, ?)`,
			s.plan, s.nodes[i].id, s.nodes[j].id, s.nodes[i].base == j, s.nodes[i].cont == j); err != nil {
			return fmt.Errorf("record the dependencies: %w", err)
		}
	}
	return nil
}

// writeDepsTx replaces the dependency rows of each re-pointed task
// and records each added task's. A re-pointed done task is up for
// landing again once its dependencies are.
func (s *amendPlanState) writeDepsTx() error {
	tx, e, now, nowStr := s.tx, s.e, s.now, s.nowStr
	for _, i := range s.retargeted {
		if _, err := tx.Exec(`DELETE FROM task_deps WHERE task_id = ?`, s.nodes[i].id); err != nil {
			return fmt.Errorf("drop the dependencies of task %d: %w", s.nodes[i].id, err)
		}
		// The row update marks the plan for the mirror: a dependency
		// delete has no trigger of its own.
		if _, err := tx.Exec(`UPDATE tasks SET updated_at = ? WHERE id = ?`, nowStr, s.nodes[i].id); err != nil {
			return fmt.Errorf("re-point task %d: %w", s.nodes[i].id, err)
		}
		if err := s.recordDepsTx(i); err != nil {
			return err
		}
		s.res.Retargeted = append(s.res.Retargeted, s.nodes[i].id)
		// A re-pointed done task (§6.2) is landable again the moment its
		// dependencies are: the land rule runs for it here, so its
		// landing — and the plan's closing behind it — waits on nothing
		// else.
		if s.nodes[i].state == taskDone {
			if err := e.maybeLandTaskTx(tx, s.nodes[i].id, now); err != nil {
				return err
			}
		}
	}
	for k := range s.am.Add {
		if err := s.recordDepsTx(s.existing + k); err != nil {
			return err
		}
	}
	return nil
}

// writePlanStateTx persists the state the amendment leaves the plan in,
// and an awaiting plan over its limit records why it waits.
func (s *amendPlanState) writePlanStateTx() error {
	tx, now, nowStr := s.tx, s.now, s.nowStr
	if s.newState != s.state {
		if _, err := tx.Exec(`UPDATE plans SET state = ?, version = version + 1, updated_at = ? WHERE id = ?`, s.newState, nowStr, s.plan); err != nil {
			return fmt.Errorf("hold plan %d for approval: %w", s.plan, err)
		}
	} else if _, err := tx.Exec(`UPDATE plans SET version = version + 1, updated_at = ? WHERE id = ?`, nowStr, s.plan); err != nil {
		return fmt.Errorf("touch plan %d: %w", s.plan, err)
	}
	if s.newState == planAwaitingApproval && s.verdict.Needed {
		s.res.Reasons = s.verdict.reasons(s.settings.Classes, s.settings.DefaultCheck)
		if _, err := appendEventTx(tx, evPlanAwaitingApproval, s.proj, 0, 0, eventPayload{
			Plan:    s.plan,
			Count:   int64(len(s.kept)),
			Classes: s.verdict.Classes,
			Paths:   s.verdict.Paths,
			Reason:  strings.Join(s.res.Reasons, "; "),
		}, now); err != nil {
			return err
		}
	}
	return nil
}

// reviewRoundTx hands the amendment's tasks to the plan review (§6.2):
// under a round still running they are recorded as the plan's waiting
// amendment work, for the verdict to queue the next round over; else a
// round begins or is answered over them, and the result reads the state
// its conclusion reached and the work it started.
func (s *amendPlanState) reviewRoundTx() error {
	tx, e, now := s.tx, s.e, s.now
	// The plan review (§6.2): an active plan the amendment gives tasks
	// to turns reviewing over its added and respecified tasks, which
	// stay pending until the verdict; a reviewing or parked plan's
	// amendment is the foreman's answer to a changes verdict, and starts
	// the next round over the tasks it names. Tasks the amendment adds
	// or respecifies under a round still running are recorded as the
	// plan's waiting amendment work instead: the round keeps judging the
	// plan as it was queued, and its verdict — approve included —
	// queues the next round over them.
	if s.reviewRoundLive {
		var waiting []int64
		for _, i := range s.respecced {
			waiting = append(waiting, s.nodes[i].id)
		}
		for _, a := range s.res.Added {
			waiting = append(waiting, a.TaskID)
		}
		if err := addAmendBatchTx(tx, s.plan, waiting, now); err != nil {
			return err
		}
	}
	if s.amendReview || s.state == planReviewing || s.state == planNeedsForeman {
		var batch []int64
		for _, i := range s.respecced {
			batch = append(batch, s.nodes[i].id)
		}
		for _, a := range s.res.Added {
			batch = append(batch, a.TaskID)
		}
		var err error
		if s.amendReview {
			err = e.planReviewBeginTx(tx, s.proj, s.plan, batch, now)
		} else {
			err = e.planReviewAnswerTx(tx, s.proj, s.plan, batch, now)
		}
		if err != nil {
			return err
		}
		// A review that concluded at once — no reviewer to be had, the
		// rounds spent, an answer with no task to review — moved the
		// plan on already: the result reads the state it reached and the
		// work its conclusion started.
		if err := tx.QueryRow("SELECT state FROM plans WHERE id = ?", s.plan).Scan(&s.newState); err != nil {
			return fmt.Errorf("read plan %d: %w", s.plan, err)
		}
		s.res.State = s.newState
		if s.newState == "active" {
			started, err := startedWorkTx(tx, s.plan, now)
			if err != nil {
				return err
			}
			s.res.Started = started
		}
	}
	return nil
}

// readyWaitingTx re-evaluates the waiting state of an active plan as
// creation does: every pending task whose dependencies are all done
// starts — unless the plan's spend has passed its budget, when it parks
// at the plan gate like a rule-held addition.
func (s *amendPlanState) readyWaitingTx() error {
	if s.newState != "active" {
		return nil
	}
	tx, e, now := s.tx, s.e, s.now
	started, held, err := e.readyPlanTasksTx(tx, s.proj, s.plan, now)
	if err != nil {
		return err
	}
	s.res.Started = append(s.res.Started, started...)
	s.res.Held = append(s.res.Held, held...)
	for k := range s.res.Added {
		for _, st := range s.res.Started {
			if st.TaskID == s.res.Added[k].TaskID {
				s.res.Added[k].JobID = st.JobID
			}
		}
	}
	return nil
}

// recordAmendTx writes the one plan_amended event naming the change.
func (s *amendPlanState) recordAmendTx() error {
	tx, now := s.tx, s.now
	var change []string
	if len(s.res.Added) > 0 {
		names := make([]string, len(s.res.Added))
		for k, a := range s.res.Added {
			names[k] = fmt.Sprintf("task %d", a.TaskID)
			if a.Name != "" {
				names[k] += " " + a.Name
			}
		}
		change = append(change, "added "+strings.Join(names, ", "))
	}
	if len(s.res.Cancelled) > 0 {
		change = append(change, "cancelled "+joinIDs(s.res.Cancelled))
	}
	for _, i := range s.retargeted {
		to := make([]string, len(s.nodes[i].deps))
		for k, j := range s.nodes[i].deps {
			to[k] = s.nodes[j].label()
		}
		if len(to) == 0 {
			to = []string{"nothing"}
		}
		change = append(change, fmt.Sprintf("re-pointed %s to wait on %s", s.nodes[i].label(), strings.Join(to, ", ")))
	}
	if len(s.res.Retiered) > 0 {
		change = append(change, "retiered "+joinIDs(s.res.Retiered))
	}
	if len(s.res.Respecced) > 0 {
		change = append(change, "respecified "+joinIDs(s.res.Respecced))
	}
	if len(s.res.Noted) > 0 {
		change = append(change, "noted "+joinIDs(s.res.Noted))
	}
	for _, h := range s.res.Held {
		label := fmt.Sprintf("task %d", h.TaskID)
		if h.Name != "" {
			label += " " + h.Name
		}
		change = append(change, fmt.Sprintf("held %s for approval: %s", label, h.Reason))
	}
	if _, err := appendEventTx(tx, evPlanAmended, s.proj, 0, 0, eventPayload{
		Retiered: s.res.Retiered,
		Plan:     s.plan,
		Count:    int64(len(s.res.Added) + len(s.res.Cancelled) + len(s.res.Retargeted) + len(s.res.Retiered) + len(s.res.Respecced) + len(s.res.Noted)),
		Status:   s.newState,
		Reason:   strings.Join(change, "; "),
	}, now); err != nil {
		return err
	}
	return nil
}

// finishPlanTx finishes an active plan the amendment left with no live
// work: the result then reads the plan done.
func (s *amendPlanState) finishPlanTx() error {
	if s.newState != "active" {
		return nil
	}
	tx, e, now := s.tx, s.e, s.now
	closed, err := e.finishPlanIfClosedTx(tx, s.proj, s.plan, 0, 0, now)
	if err != nil {
		return err
	}
	if closed {
		s.res.State = planDone
	}
	return nil
}
