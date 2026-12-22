package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// An answer to a hold can change the rule (§6.3): the user's yes on a
// held plan or landing may also stop the rule asking again, through the
// same code path as `brigada project set`, recorded in the history. Every
// hold reason maps to exactly one setting, defined here in one place.

// The hold reasons the gates give (§6.3).
const (
	holdGatePlan = "gate_plan" // gate_plan is ask: every plan waits
	holdGateLand = "gate_land" // gate_land is ask: every landing waits
	holdMaxTasks = "max_tasks" // the plan's task count is over approval_max_tasks
	holdBudget   = "budget"    // the plan's spend passed approval_budget (planbudget.go)
	// holdAmendGrowth: an amendment grew an active plan with an
	// approved-shape baseline past amendment_growth_max_pct (plangrowth.go).
	holdAmendGrowth = "amendment_growth"
	holdClass       = "class"   // a class outside approval_classes
	holdPath        = "path"    // a protected path of approval_protected_paths
	holdTier        = "tier"    // a tier of approval_tiers
	holdRestart     = "restart" // a spent restart under approval_restarted
	holdExtras      = "extras"  // an extra repository outside the project default
	// holdToolGrants: a task's tool grant outside approval_tool_grants,
	// one ask per pattern.
	holdToolGrants = "tool_grants"
	// holdCheck: a task check other than default_check. No answer stops
	// it asking: moving default_check to one task's command would change
	// the check of every task after it, so stop-asking leaves it alone.
	holdCheck = "check_command"
	// holdRetro: a retro plan under approval_retro (§14.3).
	holdRetro = "retro"
)

// holdSettingOf maps every hold reason to the one setting whose change
// stops it asking again (§6.3).
var holdSettingOf = map[string]string{
	holdGatePlan: SettingGatePlan,
	holdGateLand: SettingGateLand,
	holdMaxTasks: SettingApprovalMaxTasks,
	holdBudget:   SettingApprovalBudget,
	holdClass:    SettingApprovalClasses,
	holdPath:     SettingApprovalProtectedPaths,
	holdTier:     SettingApprovalTiers,
	holdRestart:  SettingApprovalRestarted,
	holdExtras:   SettingExtraRepos,
	holdCheck:    SettingDefaultCheck,
	holdRetro:    SettingApprovalRetro,
	// A tool-grant hold is answered by pre-approving its pattern.
	holdToolGrants: SettingApprovalToolGrants,
	// A growth hold's kind is persisted on its event and never emitted as
	// an ask: no stop-asking path writes amendment_growth_max_pct.
	holdAmendGrowth: SettingAmendmentGrowthMaxPct,
}

// holdAsk is one hold reason in the structured form the setting change
// reads: the kind, the item it names (a class, a path pattern, a tier,
// a tool-grant pattern, an extra repository), the task count a max_tasks hold frees, and the
// spend a budget hold frees.
type holdAsk struct {
	kind  string
	item  string
	extra *ExtraRepo
	count int
	toks  int64
	usd   float64
}

// word is the hold's phrase, as the needs-you line and the hold's stored
// reason say it.
func (a holdAsk) word() string {
	switch a.kind {
	case holdGatePlan:
		return "gate_plan is " + GateAsk
	case holdGateLand:
		return "gate_land is " + GateAsk
	case holdRestart:
		return "restarted"
	case holdTier:
		return a.item
	case holdPath:
		return protectedPathsReason([]string{a.item})
	default:
		return a.item
	}
}

// unchangedCheck is the line a released check_command hold earns: a
// hold whose setting stop-asking never changes (§6.3).
const unchangedCheck = "default_check is unchanged: one task's check never becomes every task's"

// unchangedGrowth is the line a released amendment-growth hold earns,
// as unchangedCheck is the check's: a growth hold is answered by the
// release alone, and no stop-asking path writes amendment_growth_max_pct,
// for one amendment's growth is never every plan's allowance (§6.3).
const unchangedGrowth = "amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance"

// unchangedClass is the line a released hold for a class outside the
// class table earns: the hold is released, no name is appended (§6.3).
func unchangedClass(class string) string {
	return fmt.Sprintf("class %s is not a task class: the hold is released, approval_classes is unchanged", class)
}

// stopAskingValues computes the key=value pairs that stop the given hold
// reasons from asking again: each rule moves just far enough that the
// hold it answer no longer trips. The values take the spelling
// `brigada project set` takes. unchanged has one line per released hold
// whose setting it leaves alone, saying why: a class outside the class
// table is never appended to approval_classes. The class list is the
// stored one carried verbatim, unknown names included, with only the
// appended class checked against the table.
func stopAskingValues(s approvalSettings, asks []holdAsk) (out map[string]string, unchanged []string) {
	out = map[string]string{}
	if len(asks) == 0 {
		return out, nil
	}
	classes := append([]string{}, s.Classes...)
	paths := append([]string{}, s.ProtectedPaths...)
	tiers := append([]string{}, s.ApprovalTiers...)
	grants := append([]string{}, s.ToolGrants...)
	extras := append([]ExtraRepo{}, s.ExtraRepos...)
	limit := *s.MaxTasks
	count, budget := false, false
	var toks int64
	var usd float64
	drop := func(list []string, item string) []string {
		for i, x := range list {
			if x == item {
				return append(list[:i], list[i+1:]...)
			}
		}
		return list
	}
	for _, a := range asks {
		switch a.kind {
		case holdGatePlan:
			out[SettingGatePlan] = GateAuto
		case holdGateLand:
			out[SettingGateLand] = GateAuto
		case holdRestart:
			out[SettingApprovalRestarted] = "false"
		case holdRetro:
			out[SettingApprovalRetro] = "false"
		case holdClass:
			if ValidateClass(a.item) != nil {
				if line := unchangedClass(a.item); !slices.Contains(unchanged, line) {
					unchanged = append(unchanged, line)
				}
				continue
			}
			if !slices.Contains(classes, a.item) {
				classes = append(classes, a.item)
			}
		case holdToolGrants:
			if !slices.Contains(grants, a.item) {
				grants = append(grants, a.item)
			}
		case holdPath:
			paths = drop(paths, a.item)
		case holdTier:
			tiers = drop(tiers, a.item)
		case holdExtras:
			if a.extra != nil && !extraRepoListed(extras, a.extra.Repo) {
				extras = append(extras, *a.extra)
			}
		case holdMaxTasks:
			count = true
			if a.count > limit {
				limit = a.count
			}
		case holdBudget:
			budget = true
			if a.toks > toks {
				toks = a.toks
			}
			if a.usd > usd {
				usd = a.usd
			}
		}
	}
	join := func(list []string) string { return strings.Join(list, settingListSep) }
	if !slices.Equal(classes, s.Classes) {
		out[SettingApprovalClasses] = join(classes)
	}
	if !slices.Equal(grants, s.ToolGrants) {
		out[SettingApprovalToolGrants] = join(grants)
	}
	if !slices.Equal(paths, s.ProtectedPaths) {
		if len(paths) == 0 {
			out[SettingApprovalProtectedPaths] = "" // the default: none
		} else {
			out[SettingApprovalProtectedPaths] = join(paths)
		}
	}
	if !slices.Equal(tiers, s.ApprovalTiers) {
		if len(tiers) == 0 {
			out[SettingApprovalTiers] = "" // the default: none
		} else {
			out[SettingApprovalTiers] = join(tiers)
		}
	}
	if len(extras) != len(s.ExtraRepos) {
		items := make([]string, len(extras))
		for i, x := range extras {
			items[i] = extraRepoText(x)
		}
		out[SettingExtraRepos] = join(items)
	}
	if count {
		out[SettingApprovalMaxTasks] = strconv.Itoa(limit)
	}
	if budget {
		v := ""
		switch {
		case toks > 0 && usd > 0:
			v = fmt.Sprintf("%d+$%s", toks, budgetUSD(usd))
		case toks > 0:
			v = strconv.FormatInt(toks, 10)
		case usd > 0:
			v = "$" + budgetUSD(usd)
		}
		if v != "" {
			out[SettingApprovalBudget] = v
		}
	}
	return out, unchanged
}

func extraRepoListed(list []ExtraRepo, repo string) bool {
	for _, x := range list {
		if x.Repo == repo {
			return true
		}
	}
	return false
}

// settingPairs renders applied setting changes as sorted key=value
// strings, the shape the decisions report and the history records.
func settingPairs(values map[string]string) []string {
	out := make([]string, 0, len(values))
	for k, v := range values {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// stopAskingTx applies the setting changes the hold reasons' answer
// carries (§6.3) through the same write as `brigada project set`,
// recorded in the history. It returns the rendered key=value pairs and
// the lines naming each released hold whose setting it left alone:
// checks, when the released tasks carry a check other than
// default_check, earns the check_command line, and growthHeld, when a
// released task is held for amendment growth, earns the growth line —
// no growth ask is ever in asks, so the hold's setting is never written.
// The unchanged lines come back even when no setting changes.
func (e *Engine) stopAskingTx(tx *sql.Tx, project int64, s approvalSettings, asks []holdAsk, checks []string, growthHeld bool, now time.Time) ([]string, []string, error) {
	values, unchanged := stopAskingValues(s, asks)
	if len(checks) > 0 {
		unchanged = append(unchanged, unchangedCheck)
	}
	if growthHeld {
		unchanged = append(unchanged, unchangedGrowth)
	}
	if len(values) == 0 {
		return nil, unchanged, nil
	}
	parsed := map[string]json.RawMessage{}
	for k, v := range values {
		var raw json.RawMessage
		var err error
		if k == SettingApprovalClasses {
			raw, err = carriedClassesValue(v)
		} else {
			raw, err = parseSettingValue(k, v)
		}
		if err != nil {
			return nil, nil, err
		}
		parsed[k] = raw
	}
	if err := e.applyParsedSettingsTx(tx, project, values, parsed, now); err != nil {
		return nil, nil, err
	}
	return settingPairs(values), unchanged, nil
}

// carriedClassesValue encodes the approval_classes list stop-asking
// composed: the stored names carried verbatim, unchecked and not
// dropped, plus the one class it appended, which stopAskingValues
// checked against the class table. Unlike a user's own write
// (parseSettingValue), it never refuses a stored name.
func carriedClassesValue(value string) (json.RawMessage, error) {
	items := []string{}
	for _, item := range strings.Split(value, settingListSep) {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", SettingApprovalClasses, err)
	}
	return b, nil
}

// planHoldAsksTx names the rules that hold an awaiting plan (§6.3), in
// the structured form the setting change reads: the same evaluation the
// plan gate ran, on the plan's tasks as they stand. The land rules —
// approval_tiers, approval_restarted — never hold a plan, and the plan
// budget never holds an awaiting one (it has queued nothing, so it has
// spent nothing; the budget parks tasks of a running plan instead,
// planbudget.go), so no ask for them can reach this path: landApprove's
// own asks (landHoldAsksTx) carry the tier, the restart and the paths a
// landing trips.
func planHoldAsksTx(tx *sql.Tx, project, plan int64) (approvalSettings, []holdAsk, error) {
	return holdAsksTx(tx, project, "plan_id = ?", []any{plan}, true)
}

// planHoldEvalTx is planHoldAsksTx, also returning the plan's task
// checks other than default_check (holdEvalTx).
func planHoldEvalTx(tx *sql.Tx, project, plan int64) (approvalSettings, []holdAsk, []string, error) {
	return holdEvalTx(tx, project, "plan_id = ?", []any{plan}, true)
}

// heldTaskEvalTx is planHoldEvalTx for the tasks a plan rule holds
// alone in an active plan (§6.3): it names the rules that hold them in
// the structured form the setting change reads — the per-task rules, and
// the max_tasks ask a task an amendment held for growing the plan past
// approval_max_tasks carries — the plan's post-amendment total, so
// `brigada plan approve --and-stop-asking` raises the limit to it — and
// returns the held tasks' checks other than default_check (holdEvalTx),
// and growthHeld: whether a task among them is held for amendment
// growth. gate_plan never holds a task alone, so no ask for it can
// reach this path, and no growth ask is ever appended: a growth hold's
// answer is its unchanged line alone, never a setting.
//
// growthHeld and the count ask read the hold records — the hold_kinds
// each held task's latest settling event persisted (ruleHeldKindsTx) —
// never a re-evaluation of the current settings and task rows, and never
// amend_added, which a review's verdict clears once it has judged the
// additions. The count ask follows a record's own list: a hold written
// with hold_kinds raises approval_max_tasks only when that list carries
// max_tasks, so a task held for a per-task rule alone, or for growth
// alone, never raises a limit lowered since under the plan's count. A
// record with no list — a hold written before the field existed — keeps
// the re-evaluation.
func heldTaskEvalTx(tx *sql.Tx, project, plan int64, held []int64) (approvalSettings, []holdAsk, []string, bool, error) {
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(held)), ", ")
	args := make([]any, len(held))
	for i, id := range held {
		args[i] = id
	}
	s, asks, checks, err := holdEvalTx(tx, project, "id IN ("+marks+")", args, false)
	if err != nil {
		return approvalSettings{}, nil, nil, false, err
	}
	// What the hold records say: whether the growth rule holds a task,
	// and whether the count rule does.
	growthHeld, countHeld, reevaluate := false, false, false
	for _, id := range held {
		kinds, isHeld, err := ruleHeldKindsTx(tx, id)
		if err != nil {
			return approvalSettings{}, nil, nil, false, err
		}
		if !isHeld || kinds == nil {
			// No list to read: a hold written before hold_kinds
			// existed, or none that holds the task now.
			reevaluate = true
			continue
		}
		countHeld = countHeld || slices.Contains(kinds, holdMaxTasks)
		growthHeld = growthHeld || slices.Contains(kinds, holdAmendGrowth)
	}
	// The count is the plan's, not the held tasks': a task held for the
	// task-count rule was held because the plan's total passed the limit,
	// and the hold's ask names that total (holdAsk.count naming the
	// post-amendment total), not the additions alone.
	if *s.MaxTasks > 0 && (reevaluate || countHeld) {
		count, err := planTaskCountTx(tx, plan)
		if err != nil {
			return approvalSettings{}, nil, nil, false, err
		}
		if count > *s.MaxTasks {
			asks = append(asks, holdAsk{kind: holdMaxTasks, count: count})
		}
	}
	return s, asks, checks, growthHeld, nil
}

// holdAsksTx evaluates the tasks where names against the project's
// rules and lists the asks a stop-asking approval answers; wholePlan
// adds the whole-plan triggers, gate_plan and the task count. A task
// check other than default_check is no ask: it changes no setting.
func holdAsksTx(tx *sql.Tx, project int64, where string, args []any, wholePlan bool) (approvalSettings, []holdAsk, error) {
	s, asks, _, err := holdEvalTx(tx, project, where, args, wholePlan)
	return s, asks, err
}

// holdEvalTx is holdAsksTx's evaluation, also returning the task checks
// other than default_check the same evaluation found: stop-asking names
// them in its answer, as the one hold it never answers with a setting.
func holdEvalTx(tx *sql.Tx, project int64, where string, args []any, wholePlan bool) (approvalSettings, []holdAsk, []string, error) {
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return approvalSettings{}, nil, nil, err
	}
	rows, err := tx.Query("SELECT spec, COALESCE(check_cmd, ''), COALESCE(class, ''), COALESCE(extra_repos, ''), tool_grants, retro FROM tasks WHERE "+where, args...)
	if err != nil {
		return approvalSettings{}, nil, nil, fmt.Errorf("read the held tasks: %w", err)
	}
	defer rows.Close()
	var tasks []PlanTask
	for rows.Next() {
		var spec, check, class, extra, grants string
		var retro bool
		if err := rows.Scan(&spec, &check, &class, &extra, &grants, &retro); err != nil {
			return approvalSettings{}, nil, nil, fmt.Errorf("read the held tasks: %w", err)
		}
		t := PlanTask{Spec: spec, Check: check, Class: class, ToolGrants: parseTaskToolGrants(grants), Retro: retro}
		if spec2 := parseExtraReposRecord(extra); spec2 != nil {
			t.ExtraRepos = spec2.Repos
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return approvalSettings{}, nil, nil, fmt.Errorf("read the held tasks: %w", err)
	}
	v := s.evaluate(tasks)
	var asks []holdAsk
	if wholePlan && v.Gate {
		asks = append(asks, holdAsk{kind: holdGatePlan})
	}
	if wholePlan && v.Limit > 0 && v.Tasks > v.Limit {
		asks = append(asks, holdAsk{kind: holdMaxTasks, count: v.Tasks})
	}
	// approval_retro holds a whole plan, never one task alone.
	if wholePlan && v.Retro {
		asks = append(asks, holdAsk{kind: holdRetro})
	}
	for _, c := range v.Classes {
		asks = append(asks, holdAsk{kind: holdClass, item: c})
	}
	for _, p := range v.Paths {
		asks = append(asks, holdAsk{kind: holdPath, item: p})
	}
	// One ask per granted pattern, as a land hold names one per tier.
	for _, g := range v.Grants {
		asks = append(asks, holdAsk{kind: holdToolGrants, item: g})
	}
	// The extra repositories, as entries the setting takes: the same
	// comparison the evaluation makes, kept by repository.
	inDefault := map[string]bool{}
	for _, x := range s.ExtraRepos {
		inDefault[x.Repo] = true
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		for _, x := range t.ExtraRepos {
			if inDefault[x.Repo] || seen[x.Repo] {
				continue
			}
			seen[x.Repo] = true
			y := x
			asks = append(asks, holdAsk{kind: holdExtras, extra: &y})
		}
	}
	return s, asks, v.Checks, nil
}
