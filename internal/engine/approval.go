package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// The approval limit (§6.3): a plan the user has not pre-approved starts
// on its own only below a size and risk limit; above it the plan waits,
// in plan state planAwaitingApproval, for the user's yes.
//
// The plan state's stored word is "pending_approval": the schema's CHECK
// on plans.state and the design name it so, and SQLite cannot widen a
// CHECK without rebuilding the table the tasks cascade from. The event
// that announces it is plan_awaiting_approval.
const planAwaitingApproval = "pending_approval"

// Plan states the user's decision sets.
const planCancelled = "cancelled"

// planReviewing is the plan state of a plan under review (§6.2):
// its plan_review job is queued or running, no work job of the plan is,
// and the approval rules wait for the verdict.
const planReviewing = "reviewing"

// planNeedsForeman is the plan state of a plan its review parked (§6.2):
// a changes verdict with a round left leaves the plan here, findings
// recorded, no work queued and no review job running — the foreman's to
// answer with an amendment (the next round) or plan_accept (accepted as
// reviewed, with a reason). As a task's needs_foreman, it never
// auto-retries: nothing moves until the foreman or the user acts.
const planNeedsForeman = "needs_foreman"

// The shipped approval limit (§6.3): the task count is off unless the
// project sets one, as is its cost counterpart, the plan budget
// (planbudget.go).
const defaultApprovalMaxTasks = 0

// defaultApprovalClasses is the class table's default-approved classes
// (class.go).
var defaultApprovalClasses = defaultApprovedClasses()

// Project setting keys, in the projects.settings JSON (§6.3 "Configurable
// per project"):
//
//	approval_max_tasks          int; more tasks than this need approval.
//	                            Absent = 0, off: no count rule. Negative
//	                            is off too; the other rules still apply.
//	amendment_growth_max_pct    int; the percent an amendment of an active
//	                            plan may grow the approved plan by (§6.3).
//	                            Absent = 0, off: no growth rule. A stored
//	                            0 is off too; the parser refuses a new 0,
//	                            a negative and a non-integer. The growth
//	                            rule reads it (plangrowth.go).
//	approval_budget             the plan budget, the cost rule: a
//	                            whole number of tokens, a $
//	                            amount, or both joined with "+". Absent =
//	                            none. A plan whose recorded spend passes
//	                            it holds its new jobs (planbudget.go).
//	approval_classes            list of classes (or a comma-separated
//	                            string) that run without approval. Absent
//	                            or empty = implement,review,answer.
//	approval_protected_paths    list of glob patterns; a task whose spec
//	                            or check mentions a matching path needs
//	                            approval, and at the land gate a task
//	                            whose recorded changed paths match holds
//	                            the landing (§6.3, §7.1). Absent = none.
//	approval_tool_grants        list of tool-grant patterns, a subset
//	                            of ToolGrantAllowlist; a task granting
//	                            a pattern outside it needs approval
//	                            (§6.3). Absent = none: every grant asks.
//	requester_approval_rules    legacy list accepted on import and in the
//	                            store, ignored since company roles were
//	                            removed. Absent = none.
//	gate_plan                   auto or ask; ask holds every plan at the
//	                            plan gate (§6.3). Absent = auto.
//	plan_review                 bool; the plan review before a plan's (or
//	                            an amendment's) tasks queue (§6.2).
//	                            Absent = the engine default, on.
//	plan_review.tier            the reviewer's tier: light, standard or
//	                            heavy. Absent = standard.
//	plan_review.effort          the reviewer's effort: low, medium, high
//	                            or max. Absent = medium.
//	gate_land, gate_push        the land and push gates the land job
//	                            enforces (§6.3, §7.1): gate_land ask
//	                            holds every landing, gate_push decides
//	                            the push after it and also takes never.
//	                            Absent: auto for both.
//	approval_tiers              list of tiers whose tasks wait at the
//	                            land gate (§6.3). Absent = none.
//	approval_restarted          bool; a task that spent a restart or a
//	                            tier bump waits at the land gate
//	                            (§6.3). Absent = false.
//	approval_retro              bool; a plan holding a retro task waits
//	                            at the plan gate (§6.3, §14.3).
//	                            Absent = false.
//	require_issue               bool; a new implement task names an
//	                            open issue (§6.1). Absent = false.
//	land_target, after_land     the landing target branch and the command
//	                            the runner runs after a successful land
//	                            (§7.1). Absent: the default branch, none.
//	gate_release                auto, ask or never: what follows green CI
//	                            on a release's candidate commit. Absent =
//	                            never.
//	after_release_label         the runner label of the after_release job.
//	                            Absent = git.
//	release_notify              legacy list accepted in the store and
//	                            ignored since company roles were removed.
//	                            Absent = none.
//	after_release               the command run after a release's push.
//	                            Absent = none.
//	release_ci_timeout_minutes  minutes a release waits for green CI.
//	                            Absent = 60.
//	release_required_checks     status contexts that must be present and
//	                            successful. Absent = none.
type approvalSettings struct {
	MaxTasks              *int       `json:"approval_max_tasks"`
	AmendmentGrowthMaxPct int        `json:"amendment_growth_max_pct"`
	Budget                string     `json:"approval_budget"`
	Classes               stringList `json:"approval_classes"`
	ProtectedPaths        stringList `json:"approval_protected_paths"`
	ToolGrants            stringList `json:"approval_tool_grants"`
	GatePlan              string     `json:"gate_plan"`
	GateLand              string     `json:"gate_land"`
	GatePush              string     `json:"gate_push"`
	PlanReview            *bool      `json:"plan_review"`
	PlanReviewTier        string     `json:"plan_review.tier"`
	PlanReviewEffort      string     `json:"plan_review.effort"`
	ApprovalTiers         stringList `json:"approval_tiers"`
	ApprovalRestarted     bool       `json:"approval_restarted"`
	ApprovalRetro         bool       `json:"approval_retro"`
	RequireIssue          bool       `json:"require_issue"`
	LandTarget            string     `json:"land_target"`
	AfterLand             string     `json:"after_land"`
	LandReady             string     `json:"land_ready"`
	// The release job's settings (§7.1). A release request, green CI, each
	// push attempt and an approval read GateRelease, the CI wait
	// ReleaseCITimeout and ReleaseRequiredChk, the last phase AfterRelease
	// and its label.
	GateRelease        string     `json:"gate_release"`
	AfterReleaseLabel  string     `json:"after_release_label"`
	AfterRelease       string     `json:"after_release"`
	ReleaseCITimeout   *int       `json:"release_ci_timeout_minutes"`
	ReleaseRequiredChk stringList `json:"release_required_checks"`
	DefaultCheck       string     `json:"default_check"`
	// ExtraRepos is the project's default list (§5.8): a repository a task
	// names outside it needs approval.
	ExtraRepos []ExtraRepo `json:"extra_repos"`
}

// withDefaultCheck returns the tasks with every omitted check set to the
// project's default check (§6.1), resolved now so the task stores it and
// a later change of the default leaves it alone. No default: unchanged.
func (s approvalSettings) withDefaultCheck(tasks []PlanTask) []PlanTask {
	if s.DefaultCheck == "" {
		return tasks
	}
	out := make([]PlanTask, len(tasks))
	copy(out, tasks)
	for i := range out {
		if out[i].Check == "" {
			out[i].Check = s.DefaultCheck
		}
	}
	return out
}

// stringList reads a JSON array of strings, or one comma-separated
// string, as the settings' list values.
type stringList []string

func (l *stringList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*l = nil
		for _, s := range strings.Split(one, ",") {
			if s = strings.TrimSpace(s); s != "" {
				*l = append(*l, s)
			}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*l = nil
	for _, s := range many {
		if s = strings.TrimSpace(s); s != "" {
			*l = append(*l, s)
		}
	}
	return nil
}

// approvalVerdict is what the limit made of a plan: Needed, and the
// reasons it gives — the task count when one is set and the plan is over
// it, the classes outside the allowed set, the protected paths its specs
// and checks mention, and the plan gate set to ask (§6.3).
type approvalVerdict struct {
	Needed  bool
	Tasks   int
	Limit   int
	Gate    bool // gate_plan is ask: every plan waits
	Classes []string
	Paths   []string
	// Checks are the task checks other than the project's default_check
	// (§6.3), each once.
	Checks []string
	// Extras describes each extra repository a task names outside the
	// project's default list (§5.8), with its ref.
	Extras []string
	// Grants are the tool-grant patterns a task names outside
	// approval_tool_grants (§6.3), each once.
	Grants []string
	// Retro marks a plan holding a retro task under approval_retro
	// (§14.3); RetroOffered is the count of tasks its offer held, which
	// evaluate cannot know: the caller reads it from the offer.
	Retro        bool
	RetroOffered int
}

// reasons renders the verdict as short phrases, one per reason.
func (v approvalVerdict) reasons(allowed []string, defaultCheck string) []string {
	var out []string
	if v.Gate {
		out = append(out, "gate_plan is "+GateAsk)
	}
	if v.Limit > 0 && v.Tasks > v.Limit {
		out = append(out, maxTasksHoldReason(v.Tasks, v.Limit))
	}
	if len(v.Classes) > 0 {
		out = append(out, fmt.Sprintf("class %s outside %s", strings.Join(v.Classes, ", "), strings.Join(allowed, ",")))
	}
	if len(v.Paths) > 0 {
		out = append(out, protectedPathsReason(v.Paths))
	}
	for _, c := range v.Checks {
		out = append(out, checkHoldReason(c, defaultCheck))
	}
	if len(v.Extras) > 0 {
		out = append(out, "extra repositories outside the project default: "+strings.Join(v.Extras, ", "))
	}
	if len(v.Grants) > 0 {
		out = append(out, toolGrantsHoldReason(v.Grants))
	}
	if v.Retro {
		out = append(out, retroHoldReason(v.RetroOffered))
	}
	return out
}

// retroHoldReason words the retro rule's hold (§14.3): the rule's name
// and the count of tasks the retro was offered.
func retroHoldReason(offered int) string {
	return fmt.Sprintf("held by rule %s: a retro of %d offered tasks", SettingApprovalRetro, offered)
}

// retroOfferedCountTx counts the tasks of the offer the retro task is
// bound to (§14.1); 0 when no offer names it.
func retroOfferedCountTx(tx *sql.Tx, retroTask int64) (int, error) {
	var n int
	err := tx.QueryRow("SELECT json_array_length(tasks) FROM retro_offers WHERE retro_task_id = ?", retroTask).Scan(&n)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read the retro offer of task %d: %w", retroTask, err)
	}
	return n, nil
}

// toolGrantsHoldReason words the tool-grant rule's hold (§6.3): the
// patterns granted outside approval_tool_grants.
func toolGrantsHoldReason(grants []string) string {
	return fmt.Sprintf("%s %s outside %s", holdToolGrants, strings.Join(grants, ", "), SettingApprovalToolGrants)
}

// grantsOutside returns the task's tool grants the project has not
// pre-approved in approval_tool_grants (§6.3), in the task's order.
func (s approvalSettings) grantsOutside(grants []string) []string {
	var out []string
	approved := narrowToolGrants(s.ToolGrants)
	for _, g := range narrowToolGrants(grants) {
		if !slicesContains(approved, g) && !slicesContains(out, g) {
			out = append(out, g)
		}
	}
	return out
}

// projectApprovalTx reads the project's approval settings with the
// defaults of MaxTasks, Classes and GateRelease applied: GateRelease is
// always the release gate in force, auto, ask or never, and never when the
// key is unset.
func projectApprovalTx(tx *sql.Tx, project int64) (approvalSettings, error) {
	var raw string
	if err := tx.QueryRow("SELECT settings FROM projects WHERE id = ?", project).Scan(&raw); err != nil {
		return approvalSettings{}, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	var s approvalSettings
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return approvalSettings{}, fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
	}
	if s.MaxTasks == nil {
		d := defaultApprovalMaxTasks
		s.MaxTasks = &d
	}
	if len(s.Classes) == 0 {
		s.Classes = defaultApprovalClasses
	}
	if s.GateRelease != GateAuto && s.GateRelease != GateAsk {
		s.GateRelease = GateNever
	}
	return s, nil
}

// planReviewSettings is the plan review's resolved settings (§6.2):
// on or off, and the reviewer's tier and effort. The project's
// plan_review keys set them; the engine-wide default (Config.PlanReview,
// on when unset) fills the on/off a project never set, and standard and
// medium the tier and effort.
type planReviewSettings struct {
	On     bool
	Tier   string
	Effort string
}

// planReview resolves the settings over the engine's own default: a
// project that set plan_review wins, else the default the engine was
// built with. The tier and effort default to standard and medium.
func (e *Engine) planReview(s approvalSettings) planReviewSettings {
	return planReviewOf(&e.cfg, s)
}

// planReviewOf is planReview over a config, for the lease paths that
// hold the config without an engine.
func planReviewOf(cfg *Config, s approvalSettings) planReviewSettings {
	pr := planReviewSettings{On: true, Tier: adapter.TierStandard, Effort: defaultTaskEffort}
	if cfg.PlanReview != nil {
		pr.On = *cfg.PlanReview
	}
	if s.PlanReview != nil {
		pr.On = *s.PlanReview
	}
	if s.PlanReviewTier != "" {
		pr.Tier = s.PlanReviewTier
	}
	if s.PlanReviewEffort != "" {
		pr.Effort = s.PlanReviewEffort
	}
	return pr
}

// evaluate applies the limit to a plan's tasks (§6.3).
func (s approvalSettings) evaluate(tasks []PlanTask) approvalVerdict {
	v := approvalVerdict{Tasks: len(tasks), Limit: *s.MaxTasks}
	if s.GatePlan == GateAsk {
		// The plan gate itself (§6.3): ask holds every plan, the rules
		// below only add their reasons.
		v.Needed, v.Gate = true, true
	}
	// A negative limit is off, as 0 is: it turns off the count rule
	// alone, and the per-task rules below still apply.
	if v.Limit > 0 && v.Tasks > v.Limit {
		v.Needed = true
	}
	allowed := map[string]bool{}
	for _, c := range s.Classes {
		allowed[c] = true
	}
	seenClass, seenPath, seenExtra, seenCheck, seenGrant := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	inDefault := map[string]bool{}
	for _, x := range s.ExtraRepos {
		inDefault[x.Repo] = true
	}
	for _, t := range tasks {
		// The user's say over each retro before it runs (§14.3).
		if t.Retro && s.ApprovalRetro {
			v.Needed, v.Retro = true, true
		}
		// A task that names a repository (§5.8) outside the project's
		// default widens what the runner reads with the user's git
		// credentials; one that inherits the default never does.
		for _, x := range t.ExtraRepos {
			if inDefault[x.Repo] {
				continue
			}
			if d := extraRepoDescription(x); !seenExtra[d] {
				seenExtra[d] = true
				v.Extras = append(v.Extras, d)
				v.Needed = true
			}
		}
		// The plan gate judges the class name as stored, not its class
		// table row (§6.3 "Stored classes"): a name outside the table is
		// held unless that exact name is in approval_classes.
		class := classOrDefault(t.Class)
		if !allowed[class] && !seenClass[class] {
			seenClass[class] = true
			v.Classes = append(v.Classes, class)
			v.Needed = true
		}
		for _, p := range matchProtected(s.ProtectedPaths, t.Spec+"\n"+t.Check) {
			if !seenPath[p] {
				seenPath[p] = true
				v.Paths = append(v.Paths, p)
				v.Needed = true
			}
		}
		if c := strings.TrimSpace(t.Check); s.checkDiffers(c) && !seenCheck[c] {
			seenCheck[c] = true
			v.Checks = append(v.Checks, c)
			v.Needed = true
		}
		// A task's tool grants (§6.1) widen what its worker may run; a
		// pattern the project has not pre-approved needs the user's yes.
		for _, g := range s.grantsOutside(t.ToolGrants) {
			if !seenGrant[g] {
				seenGrant[g] = true
				v.Grants = append(v.Grants, g)
				v.Needed = true
			}
		}
	}
	return v
}

// protectedPathsReason words the protected-path rule's hold (§6.3), the
// same for a plan, a task held alone and a landing.
func protectedPathsReason(paths []string) string {
	return "protected paths: " + strings.Join(paths, ", ")
}

// maxTasksHoldReason words the task-count rule's hold (§6.3): the plan's
// task count and the approval_max_tasks it is over, as the awaiting
// plan's reason and an amendment's added tasks carry it.
func maxTasksHoldReason(count, limit int) string {
	return fmt.Sprintf("%d tasks, over the limit of %d", count, limit)
}

// maxTasksHold is the task-count envelope as it reaches an amendment's
// added tasks (§6.3), at the amendment or at its plan review's verdict:
// the hold reason when count, the plan's tasks not cancelled, is over a
// positive approval_max_tasks, "" otherwise.
func (s approvalSettings) maxTasksHold(count int) string {
	if *s.MaxTasks <= 0 || count <= *s.MaxTasks {
		return ""
	}
	return maxTasksHoldReason(count, *s.MaxTasks)
}

// planTaskCountTx counts the plan's tasks that are not cancelled, the
// count approval_max_tasks limits (§6.3): the kept scope's rows, by the
// one predicate the kept shape reads (planKeptTasksWhere).
func planTaskCountTx(tx *sql.Tx, plan int64) (int, error) {
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE "+planKeptTasksWhere, plan, taskCancelled).Scan(&count); err != nil {
		return 0, fmt.Errorf("count the tasks of plan %d: %w", plan, err)
	}
	return count, nil
}

// checkDiffers reports whether a task's check is a command other than
// the project's default_check (§6.3): the runner runs it with the user's
// credentials, so a command the project did not set needs the user's
// yes. The check is compared as the task stores it, after an omitted one
// took the default (withDefaultCheck), so an empty check against no
// default is no difference. A task names no setup of its own — it
// records the project's (§5.7) — so its setup never differs.
func (s approvalSettings) checkDiffers(check string) bool {
	return strings.TrimSpace(check) != strings.TrimSpace(s.DefaultCheck)
}

// checkHoldReason words the check rule's hold of a plan, or of a task
// held alone in an active plan (§6.3): the rule's name, the check and
// the default it differs from, and how to release or change it.
func checkHoldReason(check, defaultCheck string) string {
	return checkHoldHead(check, defaultCheck) +
		" (release: brigada plan approve; change it: cancel the task and add it again with the default check, or set default_check)"
}

func checkHoldHead(check, defaultCheck string) string {
	def := "none"
	if strings.TrimSpace(defaultCheck) != "" {
		def = fmt.Sprintf("%q", boundCheck(defaultCheck))
	}
	return fmt.Sprintf("%s: check %q differs from default_check %s", holdCheck, boundCheck(check), def)
}

// boundCheck shortens a check command for a hold reason.
func boundCheck(check string) string {
	check = strings.TrimSpace(check)
	if r := []rune(check); len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return check
}

// planHold is one rule that holds a task at the plan gate (§6.3): the
// hold's kind and the words of its reason. taskHolds gives the per-task
// rules; the task count and the amendment growth join them for an
// amendment's added task, so holdKinds of the whole list is what the
// task_plan_held event persists.
type planHold struct {
	kind, reason string
}

// holdReasons lists the reasons of the rules holding a task, in their
// order and nil for none.
func holdReasons(holds []planHold) []string {
	if len(holds) == 0 {
		return nil
	}
	reasons := make([]string, len(holds))
	for i, h := range holds {
		reasons[i] = h.reason
	}
	return reasons
}

// holdReason joins the reasons of the rules holding a task, as its hold
// carries them.
func holdReason(holds []planHold) string { return strings.Join(holdReasons(holds), "; ") }

// holdKinds lists the kinds of the rules holding a task, once each, in
// reason order.
func holdKinds(holds []planHold) []string {
	var kinds []string
	for _, h := range holds {
		kinds = appendKind(kinds, h.kind)
	}
	return kinds
}

// appendKind adds a kind to a hold's kinds unless it is there already.
func appendKind(kinds []string, kind string) []string {
	if !slicesContains(kinds, kind) {
		kinds = append(kinds, kind)
	}
	return kinds
}

// joinReason joins one more reason to a task's hold reasons with "; ".
func joinReason(reasons, reason string) string {
	if reasons == "" {
		return reason
	}
	return reasons + "; " + reason
}

// taskHolds names the plan rules one added or respecified task trips
// (§6.3), empty when it trips none: a class outside approval_classes, a
// protected path its spec or check mentions, a check other than the
// project's default_check, an extra repository outside the project's
// default, or a tool grant outside approval_tool_grants — each once, in
// that order. The whole-plan triggers — the task count and gate_plan —
// are the plan's, not one task's, and never hold an amendment of an
// active plan; the plan budget is not per task but holds any task about
// to start, an added one included (planbudget.go).
func (s approvalSettings) taskHolds(t PlanTask) []planHold {
	var out []planHold
	// The name as stored, as the plan gate judges it (§6.3 "Stored
	// classes"), not its class table row.
	class := classOrDefault(t.Class)
	allowed := map[string]bool{}
	for _, c := range s.Classes {
		allowed[c] = true
	}
	if !allowed[class] {
		out = append(out, planHold{holdClass, fmt.Sprintf("class %s outside %s", class, strings.Join(s.Classes, ","))})
	}
	if paths := matchProtected(s.ProtectedPaths, t.Spec+"\n"+t.Check); len(paths) > 0 {
		out = append(out, planHold{holdPath, protectedPathsReason(paths)})
	}
	if s.checkDiffers(t.Check) {
		out = append(out, planHold{holdCheck, checkHoldReason(t.Check, s.DefaultCheck)})
	}
	inDefault := map[string]bool{}
	for _, x := range s.ExtraRepos {
		inDefault[x.Repo] = true
	}
	var extras []string
	for _, x := range t.ExtraRepos {
		if inDefault[x.Repo] {
			continue
		}
		extras = append(extras, extraRepoDescription(x))
	}
	if len(extras) > 0 {
		out = append(out, planHold{holdExtras, "extra repositories outside the project default: " + strings.Join(extras, ", ")})
	}
	if grants := s.grantsOutside(t.ToolGrants); len(grants) > 0 {
		out = append(out, planHold{holdToolGrants, toolGrantsHoldReason(grants)})
	}
	return out
}

// taskHoldReasons is taskHolds' reasons alone, nil for none.
func (s approvalSettings) taskHoldReasons(t PlanTask) []string {
	return holdReasons(s.taskHolds(t))
}

// matchProtected returns the patterns that match a path the text
// mentions. The documented choice, per pattern:
//
//   - a pattern with no glob character (* ? [) matches by simple
//     containment: the text contains it;
//   - a pattern with glob characters is tried with filepath.Match against
//     every path-like word of the text (split on whitespace, quotes and
//     brackets; a leading "./" dropped), so "internal/store/*.sql"
//     matches "internal/store/migrations.sql" but not a deeper path;
//     a pattern ending in "/**" matches everything under its directory.
func matchProtected(patterns []string, text string) []string {
	if len(patterns) == 0 {
		return nil
	}
	words := strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', ':', '(', ')', '[', ']', '{', '}', '<', '>', '=':
			return true
		}
		return false
	})
	for i, w := range words {
		w = strings.TrimPrefix(w, "./")
		words[i] = strings.TrimRight(w, ".")
	}
	var hit []string
	for _, p := range patterns {
		if !strings.ContainsAny(p, "*?[") {
			if strings.Contains(text, p) {
				hit = append(hit, p)
			}
			continue
		}
		dir := ""
		if strings.HasSuffix(p, "/**") {
			dir = strings.TrimSuffix(p, "**")
		}
		for _, w := range words {
			if dir != "" && strings.HasPrefix(w, dir) {
				hit = append(hit, p)
				break
			}
			if ok, err := filepath.Match(p, w); err == nil && ok {
				hit = append(hit, p)
				break
			}
		}
	}
	return hit
}

// Refusals the plan decisions give the caller.
var (
	ErrNoPlan          = errors.New("no such plan")
	ErrPlanNotAwaiting = errors.New("plan is not awaiting approval")
	// ErrPlanNotParked refuses a plan_accept on a plan not parked at
	// needs_foreman by a changes verdict (§6.2).
	ErrPlanNotParked = errors.New("plan is not parked at needs_foreman")
	// ErrPlanVersionStale marks a decision that names a plan version the
	// plan has moved past (§4.6): an amendment landed after the
	// user looked, so nothing is applied and the plan must be shown again.
	ErrPlanVersionStale = errors.New("plan changed since it was shown")
)

// PlanDecision is what approving or rejecting a plan did: the plan's
// new state and, for an approval, the first wave's tasks with the work
// job queued for each. Settings holds the key=value pairs an approval
// that stops asking changed (§6.3), and Unchanged one line per released
// hold whose setting it left alone, saying why.
type PlanDecision struct {
	PlanID int64
	State  string
	Tasks  []CreatedTask
	// Held lists the released tasks the plan budget held again at once
	// (§6.3): an active plan's spend still past approval_budget.
	Held      []HeldTask
	Settings  []string
	Unchanged []string
}

// ApprovePlan is the user's yes (§6.3): the plan turns active and its
// first wave — the tasks with no dependencies — turns ready with its
// work jobs queued, exactly as an active plan's would have been, all in
// one transaction. project scopes the plan to one project; 0 names any.
// The foreman never calls it: confirmation is the user's.
func (e *Engine) ApprovePlan(ctx context.Context, project, plan int64) (PlanDecision, error) {
	return e.ApprovePlanVersion(ctx, project, plan, 0, false)
}

// ApprovePlanVersion is ApprovePlan for the plan version the user was
// shown (§4.6): a plan amended since is refused whole with
// ErrPlanVersionStale. Version 0 names no version and checks nothing.
// stopAsking also changes, through the `brigada project set` path, the
// one setting each hold reason maps to (§6.3), so the same question is
// not asked twice; without it the approval behaves as it always has.
func (e *Engine) ApprovePlanVersion(ctx context.Context, project, plan, version int64, stopAsking bool) (PlanDecision, error) {
	var res PlanDecision
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		r, err := e.approvePlanTx(tx, project, plan, version, stopAsking, planDecider{}, now)
		res = r
		return err
	})
	if err != nil {
		return PlanDecision{}, fmt.Errorf("approve plan %d: %w", plan, err)
	}
	return res, nil
}

// planDecider is the user's decision at the plan gate.
type planDecider struct{}

// payload is the decision event's payload: the plan and its state.
func (d planDecider) payload(plan int64, status string) eventPayload {
	return eventPayload{Plan: plan, Status: status}
}

// approvePlanTx is the approval's transaction body: the plan the
// decision can act on — awaiting, or active with tasks a rule holds —
// turns active with its first wave queued, or has its held tasks
// released. stopAsking changes the settings each hold reason maps to.
func (e *Engine) approvePlanTx(tx *sql.Tx, project, plan, version int64, stopAsking bool, d planDecider, now time.Time) (PlanDecision, error) {
	proj, held, err := approvablePlanTx(tx, project, plan, version)
	if err != nil {
		return PlanDecision{}, err
	}
	if held != nil {
		return e.releasePlanHoldsTx(tx, proj, plan, held, stopAsking, d, now)
	}
	var changed, unchanged []string
	if stopAsking {
		s, asks, checks, err := planHoldEvalTx(tx, proj, plan)
		if err != nil {
			return PlanDecision{}, err
		}
		changed, unchanged, err = e.stopAskingTx(tx, proj, s, asks, checks, false, now)
		if err != nil {
			return PlanDecision{}, fmt.Errorf("stop the plan gate asking: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE plans SET state = 'active', updated_at = ? WHERE id = ?`, fmtTime(now), plan); err != nil {
		return PlanDecision{}, fmt.Errorf("activate plan %d: %w", plan, err)
	}
	// The first wave: the pending tasks waiting for nothing open (a
	// plan an amendment held may have tasks whose dependencies are
	// already done). A plan's spend cannot have passed its budget
	// yet — an awaiting plan has queued nothing — so nothing parks.
	first, _, err := e.readyPlanTasksTx(tx, proj, plan, now)
	if err != nil {
		return PlanDecision{}, err
	}
	res := PlanDecision{PlanID: plan, State: "active", Tasks: first, Settings: changed, Unchanged: unchanged}
	payload := d.payload(plan, "active")
	payload.Count = int64(len(first))
	if err := inboxEventTx(tx, evPlanApproved, proj, 0, 0, payload, now); err != nil {
		return PlanDecision{}, err
	}
	// An amendment may have left nothing to run (every task done,
	// cancelled or stuck behind one): the approved plan is finished.
	closed, err := e.finishPlanIfClosedTx(tx, proj, plan, 0, 0, now)
	if err != nil {
		return PlanDecision{}, err
	}
	if closed {
		res.State = planDone
	}
	// The approved plan's kept shape is its baseline (§6.3), unless it has
	// one or finished at once.
	if err := e.initApprovedShapeTx(tx, plan); err != nil {
		return PlanDecision{}, err
	}
	return res, e.wakeForemanTx(tx, proj, now)
}

// RejectPlan is the user's no (§6.3): the plan and its tasks are
// cancelled; nothing was queued, so no job needs stopping. The foreman
// hears of it through its inbox.
func (e *Engine) RejectPlan(ctx context.Context, project, plan int64) (PlanDecision, error) {
	return e.RejectPlanVersion(ctx, project, plan, 0)
}

// RejectPlanVersion is RejectPlan for the plan version the user was
// shown; see ApprovePlanVersion.
func (e *Engine) RejectPlanVersion(ctx context.Context, project, plan, version int64) (PlanDecision, error) {
	var res PlanDecision
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		r, err := e.rejectPlanTx(tx, project, plan, version, planDecider{}, "", now)
		res = r
		return err
	})
	if err != nil {
		return PlanDecision{}, fmt.Errorf("reject plan %d: %w", plan, err)
	}
	return res, nil
}

// rejectPlanTx is the rejection's transaction body: an awaiting plan and
// its tasks are cancelled, and the foreman hears it with the reason given
// ("" when there is none).
func (e *Engine) rejectPlanTx(tx *sql.Tx, project, plan, version int64, d planDecider, reason string, now time.Time) (PlanDecision, error) {
	proj, err := awaitingPlanTx(tx, project, plan, version)
	if err != nil {
		return PlanDecision{}, err
	}
	payload := d.payload(plan, planCancelled)
	payload.Reason = boundNote(reason)
	if err := e.cancelPlanTx(tx, proj, plan, evPlanRejected, payload, now); err != nil {
		return PlanDecision{}, err
	}
	return PlanDecision{PlanID: plan, State: planCancelled}, e.wakeForemanTx(tx, proj, now)
}

// approvablePlanTx finds the plan the user's yes can act on: one
// awaiting approval (held nil), or an active plan with tasks a plan
// rule holds alone (§6.3), which it returns. An active plan with none,
// or a plan in any other state, is not awaiting approval. The version
// check is awaitingPlanTx's.
func approvablePlanTx(tx *sql.Tx, project, plan, version int64) (int64, []int64, error) {
	proj, err := awaitingPlanTx(tx, project, plan, version)
	if err == nil || !errors.Is(err, ErrPlanNotAwaiting) {
		return proj, nil, err
	}
	var state string
	if qerr := tx.QueryRow("SELECT project_id, state FROM plans WHERE id = ?", plan).Scan(&proj, &state); qerr != nil {
		return 0, nil, fmt.Errorf("read plan %d: %w", plan, qerr)
	}
	if state != "active" {
		return 0, nil, err
	}
	held, herr := ruleHeldTasksTx(tx, plan)
	if herr != nil {
		return 0, nil, herr
	}
	if len(held) == 0 {
		return 0, nil, fmt.Errorf("%w: plan %d is active and no task of it waits at the plan gate", ErrPlanNotAwaiting, plan)
	}
	var have int64
	if qerr := tx.QueryRow("SELECT version FROM plans WHERE id = ?", plan).Scan(&have); qerr != nil {
		return 0, nil, fmt.Errorf("read plan %d: %w", plan, qerr)
	}
	if version != 0 && version != have {
		return 0, nil, fmt.Errorf("%w: plan %d is at version %d, not the version %d you were shown; read the plan again and show it to the user", ErrPlanVersionStale, plan, have, version)
	}
	return proj, held, nil
}

// releasePlanHoldsTx is the user's yes to an active plan's held tasks
// (§6.3): they return to the ready rule, which queues the ones whose
// dependencies are done and holds again what the plan budget still
// holds, and the plan's approved-shape baseline is reset to its current
// kept shape. stopAsking changes the settings the held tasks' own rules map
// to — a task held for the task count maps to approval_max_tasks, one
// held for a per-task rule to that rule's setting; gate_plan never
// holds a task alone, and a growth hold changes no setting: its answer
// is the unchanged line.
func (e *Engine) releasePlanHoldsTx(tx *sql.Tx, proj, plan int64, held []int64, stopAsking bool, d planDecider, now time.Time) (PlanDecision, error) {
	var changed, unchanged []string
	if stopAsking {
		s, asks, checks, growthHeld, err := heldTaskEvalTx(tx, proj, plan, held)
		if err != nil {
			return PlanDecision{}, err
		}
		if changed, unchanged, err = e.stopAskingTx(tx, proj, s, asks, checks, growthHeld, now); err != nil {
			return PlanDecision{}, fmt.Errorf("stop the plan gate asking: %w", err)
		}
	}
	if err := e.releaseHeldTasksTx(tx, proj, held, now); err != nil {
		return PlanDecision{}, err
	}
	// The user's yes covers the plan as it stands: its current kept shape
	// becomes the approved baseline, for every task released together.
	if err := e.writeApprovedShapeTx(tx, plan); err != nil {
		return PlanDecision{}, err
	}
	queued, reheld, err := e.readyPlanTasksTx(tx, proj, plan, now)
	if err != nil {
		return PlanDecision{}, err
	}
	payload := d.payload(plan, "active")
	payload.Count = int64(len(queued))
	if err := inboxEventTx(tx, evPlanApproved, proj, 0, 0, payload, now); err != nil {
		return PlanDecision{}, err
	}
	res := PlanDecision{PlanID: plan, State: "active", Tasks: queued, Held: reheld, Settings: changed, Unchanged: unchanged}
	closed, err := e.finishPlanIfClosedTx(tx, proj, plan, 0, 0, now)
	if err != nil {
		return PlanDecision{}, err
	}
	if closed {
		res.State = planDone
	}
	return res, e.wakeForemanTx(tx, proj, now)
}

// awaitingPlanTx finds the plan and checks it waits for approval,
// returning its project. A non-zero version must be the plan's current
// one, else the decision is stale (ErrPlanVersionStale).
func awaitingPlanTx(tx *sql.Tx, project, plan, version int64) (int64, error) {
	var proj, have int64
	var state string
	err := tx.QueryRow("SELECT project_id, state, version FROM plans WHERE id = ?", plan).Scan(&proj, &state, &have)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project != 0 && proj != project) {
		return 0, fmt.Errorf("%w: %d", ErrNoPlan, plan)
	}
	if err != nil {
		return 0, fmt.Errorf("read plan %d: %w", plan, err)
	}
	if err := activeProjectTx(tx, proj); err != nil {
		return 0, err
	}
	if state != planAwaitingApproval {
		return 0, fmt.Errorf("%w: plan %d is %s", ErrPlanNotAwaiting, plan, state)
	}
	if version != 0 && version != have {
		return 0, fmt.Errorf("%w: plan %d is at version %d, not the version %d you were shown; read the plan again and show it to the user", ErrPlanVersionStale, plan, have, version)
	}
	return proj, nil
}

// cancelPlanTx shares task/job cancellation and outcome accounting with
// rejection. payload is the closing event's, which it completes with the
// plan and its cancelled state.
func (e *Engine) cancelPlanTx(tx *sql.Tx, proj, plan int64, eventKind string, payload eventPayload, now time.Time) error {
	// The plan's pending review job stops with the plan (§6.2).
	if err := e.cancelPlanReviewTx(tx, plan, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE plans SET state = ?, updated_at = ? WHERE id = ?`, planCancelled, fmtTime(now), plan); err != nil {
		return fmt.Errorf("cancel plan %d: %w", plan, err)
	}
	// A plan an amendment held may have tasks already running. A retired
	// task is settled: its state stays, as a done one's does.
	nodes, err := loadAmendNodesTx(tx, plan)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.state != taskDone && n.state != taskCancelled && n.state != taskRetired {
			if err := e.cancelTaskJobsTx(tx, n.id, "plan rejected", now); err != nil {
				return err
			}
		}
	}
	// The close cancels the plan's live tasks, settling each one (§13.2):
	// settled_at starts the branch-retention window. Done, cancelled and
	// retired tasks keep their state and their own settled_at, for they are
	// settled already.
	if _, err := tx.Exec(`UPDATE tasks SET state = ?, updated_at = ?, settled_at = ? WHERE plan_id = ? AND state NOT IN (?, ?, ?)`,
		taskCancelled, fmtTime(now), fmtTime(now), plan, taskDone, taskCancelled, taskRetired); err != nil {
		return fmt.Errorf("cancel the tasks of plan %d: %w", plan, err)
	}
	// A task of another plan parked with a link to one of these learns it
	// ended (§6.1).
	if err := e.waitOverTx(tx, 0, now); err != nil {
		return err
	}
	if err := recordPlanOutcomeTx(tx, proj, false, now); err != nil {
		return err
	}
	payload.Plan, payload.Status = plan, planCancelled
	if err := inboxEventTx(tx, eventKind, proj, 0, 0, payload, now); err != nil {
		return err
	}
	return nil
}
