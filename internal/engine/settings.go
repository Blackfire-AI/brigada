package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// The project settings the user can edit (§6.3 "Configurable per
// project"). One read/write path serves the CLI and the approval limit:
// SetProjectSettings validates a value with the parser below and stores
// it in the shape approvalSettings reads, so a value the CLI accepts is
// one the limit understands.
const (
	SettingApprovalMaxTasks       = "approval_max_tasks"
	SettingApprovalBudget         = "approval_budget"
	SettingApprovalClasses        = "approval_classes"
	SettingApprovalProtectedPaths = "approval_protected_paths"
	// The tool grants a task may carry without approval (§6.3): a
	// subset of ToolGrantAllowlist; a task granting a pattern outside it
	// holds at the plan gate. Absent = none: every grant asks.
	SettingApprovalToolGrants = "approval_tool_grants"
	// The amendment-growth allowance (§6.3): the percent an amendment of
	// an active plan may grow the approved plan by. A positive integer;
	// unset and a stored 0 are off, the default. A shared schema-1 key of
	// approval_max_tasks' class, but its parser takes positive integers
	// alone: a new write of 0, a negative or a non-integer is refused.
	SettingAmendmentGrowthMaxPct = "amendment_growth_max_pct"
	// Legacy requester_approval_rules stays accepted on import and visible
	// for stored values, but company roles no longer read it. Absent = none.
	SettingRequesterApprovalRules = "requester_approval_rules"
	// The gates and land rules (§6.3). gate_plan is enforced today: ask
	// holds every plan at the plan-approval gate. The land rules and
	// gates are read by the land job (§7.1).
	SettingGatePlan = "gate_plan"
	SettingGateLand = "gate_land"
	SettingGatePush = "gate_push"
	// The plan review (§6.2): plan_review turns it on and off
	// (default on), plan_review.tier and plan_review.effort set the
	// reviewer's tier (default standard) and effort (default medium).
	// Local only — the shared project.yaml's keys cannot carry a dot.
	SettingPlanReview        = "plan_review"
	SettingPlanReviewTier    = "plan_review.tier"
	SettingPlanReviewEffort  = "plan_review.effort"
	SettingApprovalTiers     = "approval_tiers"
	SettingApprovalRestarted = "approval_restarted"
	// The retro rule (§6.3, §14.3): true holds a plan with a retro task
	// at the plan gate. Absent = false.
	SettingApprovalRetro = "approval_retro"
	SettingLandTarget    = "land_target"
	SettingAfterLand     = "after_land"
	SettingLandReady     = "land_ready"
	SettingDefaultCheck  = "default_check"
	SettingWorkerTools   = "worker_tools"
	// The environment step (§5.7): the command, the repo-relative files
	// whose contents key its cache, and its time bound in minutes. Schema
	// 1 of the shared file is flat, so the three are sibling keys.
	SettingSetup              = "setup"
	SettingSetupCacheKeyFiles = "setup_cache_key_files"
	SettingSetupTimeout       = "setup_timeout_minutes"
	// The time bound, in minutes, on one check the runner runs: the
	// worker check, the land check, land_ready and after_land.
	SettingCheckTimeout = "check_timeout_minutes"
	// How many of the project's checks — the worker check and the land
	// check — may run at once on one runner. It has no built-in value:
	// unset means no cap of the project's own.
	SettingCheckMaxParallel = "check_max_parallel"
	// The project's daily foreman wake budget (§4.3): headless foreman
	// turns per UTC day. Local only — the shared project.yaml refuses
	// it — and set through `brigada budget --wakes N`, which also
	// re-evaluates the waiting wake.
	SettingForemanWakesPerDay = "foreman_wakes_per_day"
	// The foreman session's rotation threshold (§4.2): when the last
	// completed turn of the current session generation read more input
	// tokens (input plus cached) than this, the next turn or attach starts
	// a fresh session. 0 never rotates.
	SettingForemanRotateTokens = "foreman_rotate_tokens"
	// The project's instruction text for every worker and reviewer
	// (§5.9). Stored as the text itself: the client reads the file named
	// by project.yaml's instructions_file and sends the content.
	SettingInstructions = "instructions"
	// The plan-file mirror (§6.4): on (default) pushes each plan's file to
	// the repo's remote; off writes and pushes nothing.
	SettingPlanFiles = "plan_files"
	// The branch the plan-file mirror pushes to (§6.4): brigada/plans by
	// default; the literal main, or the repo's default branch name,
	// commits to the default branch instead.
	SettingPlanFileBranch = "plan_file_branch"
	// The branch-retention window (§13.2): whole days a cancelled or
	// retired task's branches are kept after it settled, before the
	// reconcile sweep deletes them; 0 deletes them at once.
	SettingBranchRetentionDays = "branch_retention_days"
	// The batch bound (§6.3, §7.1): at most this many landings in one land
	// job; 1 lands one task per job.
	SettingLandBatchMax = "land_batch_max"
	// The retro offer's threshold (§6.3, §14.1): the count of flagged
	// tasks no retro has taken at which a closing plan makes the foreman
	// a retro offer. 0, the default, is off, as any negative value is.
	SettingRetroMinTasks = "retro_min_tasks"
	// The issue requirement (§6.1): with true, a new implement task names
	// an open issue of the project's tracker. A shared key like
	// approval_retro, false by default; only the user's client or admin
	// token sets it.
	SettingRequireIssue = "require_issue"
	// The release job's settings (07-review.md, "The release job"). The
	// first three are local-only, as the shared project.yaml refuses
	// them: gate_release (auto, ask or never, default never), the runner
	// label of the after_release job (default git) and the legacy
	// release_notify key, whose stored values are ignored. The other three are shared:
	// after_release (a repo-relative command), the minutes a release
	// waits for green CI (default 60) and the status contexts that must
	// be present and successful. Both lists are written with the
	// settingListSep a list takes, so a context such as
	// "ci / build (push)" is one item.
	SettingGateRelease          = "gate_release"
	SettingAfterReleaseLabel    = "after_release_label"
	SettingReleaseNotify        = "release_notify"
	SettingAfterRelease         = "after_release"
	SettingReleaseCITimeout     = "release_ci_timeout_minutes"
	SettingReleaseRequiredCheck = "release_required_checks"
)

// The release settings' defaults.
const (
	defaultAfterReleaseLabel    = "git"
	defaultReleaseCITimeoutMins = 60
)

// releaseLabelRe is the form of a runner label after_release_label takes.
var releaseLabelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// The land_batch_max bounds and default (§6.3).
const (
	defaultLandBatchMax = 5
	maxLandBatchMax     = 20
)

// defaultBranchRetentionDays is branch_retention_days' default (§13.2):
// the window the design note records.
const defaultBranchRetentionDays = 7

// The values plan_files takes.
const (
	PlanFilesOn  = "on"
	PlanFilesOff = "off"
)

// MaxForemanWakesPerDay bounds a set wake budget (§4.3): a sane ceiling
// on the day's foreman turns, so a typo cannot buy a thousand-turn day.
const MaxForemanWakesPerDay = 1000

// The values a gate takes (§6.3): auto runs on, ask waits for the user;
// the push gate may also be never, which lands locally.
const (
	GateAuto  = "auto"
	GateAsk   = "ask"
	GateNever = "never"
)

// SettingKeys are the settings shown by project show, in display order.
// Legacy company-role keys stay listed for compatibility but refuse a new set.
var SettingKeys = []string{SettingApprovalMaxTasks, SettingApprovalBudget, SettingApprovalClasses, SettingApprovalProtectedPaths,
	SettingApprovalToolGrants, SettingRequesterApprovalRules, SettingGatePlan, SettingGateLand, SettingGatePush, SettingPlanReview, SettingPlanReviewTier, SettingPlanReviewEffort,
	SettingApprovalTiers, SettingApprovalRestarted, SettingApprovalRetro, SettingRequireIssue, SettingLandTarget, SettingAfterLand, SettingLandReady, SettingLandBatchMax, SettingGateRelease, SettingAfterReleaseLabel, SettingReleaseNotify, SettingAfterRelease, SettingReleaseCITimeout, SettingReleaseRequiredCheck,
	SettingRetroMinTasks, SettingDefaultCheck, SettingWorkerTools, SettingSetup, SettingSetupCacheKeyFiles, SettingSetupTimeout, SettingCheckTimeout, SettingCheckMaxParallel,
	SettingExtraRepos, SettingForemanRotateTokens, SettingForemanWakesPerDay, SettingPlanFiles, SettingPlanFileBranch,
	SettingBranchRetentionDays, SettingTracker, SettingTrackerURL, SettingTrackerPublic, SettingInstructions,
	SettingAmendmentGrowthMaxPct}

var legacySettingKeys = []string{SettingRequesterApprovalRules, SettingReleaseNotify}

// legacySettingWarning is the one notice an imported or stored company-role
// setting earns. The key remains in SettingKeys for the compatibility view.
func legacySettingWarning(key string) string {
	return fmt.Sprintf("%s is accepted for compatibility and ignored: company roles were removed", key)
}

func removedSettingError(key string) error {
	return fmt.Errorf("%w: %s can no longer be set: company roles were removed; existing stored or imported values are ignored", ErrInvalidSetting, key)
}

// ValidateSettingSet applies the direct-write restrictions that the shared
// import parser deliberately does not have.
func ValidateSettingSet(key string) error {
	if slicesContains(legacySettingKeys, key) {
		return removedSettingError(key)
	}
	return nil
}

// requesterRuleNames are the names requester_approval_rules takes, and
// neverReleasableRules those that stay the user's (§6.3).
var (
	requesterRuleNames   = []string{"classes", "protected_paths", "check_command", "tool_grants", "extra_repos", "task_count", "retro"}
	neverReleasableRules = []string{"gate_plan", "approval_budget", "tiers", "restarted", "gate_land"}
)

// MaxInstructionsBytes bounds the project instruction text (§5.9): a
// starting value, open in §16 item 11. Above it a set or an import is
// refused, never truncated.
const MaxInstructionsBytes = 8192

// ValidateInstructions checks an instruction text the way the engine does:
// valid UTF-8, no NUL, at most MaxInstructionsBytes. The refusal names
// the size and the limit.
func ValidateInstructions(text string) error {
	if len(text) > MaxInstructionsBytes {
		return fmt.Errorf("%w: %s is %d bytes, over the %d byte limit; shorten it (nothing is truncated)",
			ErrInvalidSetting, SettingInstructions, len(text), MaxInstructionsBytes)
	}
	if !utf8.ValidString(text) {
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidSetting, SettingInstructions)
	}
	if strings.ContainsRune(text, 0) {
		return fmt.Errorf("%w: %s holds a NUL byte", ErrInvalidSetting, SettingInstructions)
	}
	return nil
}

// instructionsDigest is the SHA-256 of an instruction text, hex.
func instructionsDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// instructionsSummary is how the settings view and the foreman's status
// name a stored text: its size and a short digest, never the text.
func instructionsSummary(text string) string {
	if text == "" {
		return "none"
	}
	return fmt.Sprintf("%d bytes, sha256 %s", len(text), instructionsDigest(text)[:12])
}

// settingListSep separates the items of a list value on the command line.
const settingListSep = "+"

// validBranchName reports whether name is a branch name git takes, by
// check-ref-format's rules spelled in Go, so validating a setting runs no
// git on the engine's host. A branch additionally cannot begin with a
// dash, which git reads as an option.
func validBranchName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.Contains(name, "//") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

// ErrInvalidSetting marks a refusal the caller caused: an unknown key or
// a value the key does not take. The API turns it into a 400.
var ErrInvalidSetting = errors.New("invalid project setting")

// Where a setting's value comes from (§13.1 precedence): a local override
// the user set, the last imported project.yaml, or the built-in default.
const (
	SourceDefault  = "default"
	SourceLocal    = "local"
	SourceImported = "imported"
)

// SettingValue is one key's effective value: Value is the +-separated
// (or integer) rendering, Default says no override or import sets it.
// Source is its provenance; Hash is the hash of the imported file the
// value came from, set only for an imported value.
type SettingValue struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Default bool   `json:"default"`
	Source  string `json:"source"`
	Hash    string `json:"hash,omitempty"`
}

// ProjectSettings is a project's editable settings, every key with its
// effective value.
type ProjectSettings struct {
	ProjectID int64          `json:"project_id"`
	RepoURL   string         `json:"repo_url"`
	Settings  []SettingValue `json:"settings"`
	// ImportHash is the hash of the project.yaml content last imported;
	// empty when none was.
	ImportHash string `json:"import_hash,omitempty"`
	// Warning is what a set or import that was applied has to tell the
	// user: that require_issue is on with no tracker to read (§6.1), or
	// that the tracker cannot report the required release checks. Empty on a read.
	Warning string `json:"warning,omitempty"`
}

// parseSettingValue validates one value and returns the JSON the
// settings row stores for it. An empty value returns nil: the key is
// removed and the default applies again.
// Every refusal names the valid keys.
func parseSettingValue(key, value string) (json.RawMessage, error) {
	switch key {
	case SettingApprovalMaxTasks, SettingApprovalBudget, SettingApprovalClasses, SettingApprovalProtectedPaths, SettingApprovalToolGrants, SettingRequesterApprovalRules,
		SettingGatePlan, SettingGateLand, SettingGatePush, SettingPlanReview, SettingPlanReviewTier, SettingPlanReviewEffort,
		SettingApprovalTiers, SettingApprovalRestarted, SettingApprovalRetro, SettingRequireIssue, SettingLandTarget, SettingAfterLand, SettingLandReady, SettingLandBatchMax, SettingGateRelease, SettingAfterReleaseLabel, SettingReleaseNotify, SettingAfterRelease, SettingReleaseCITimeout, SettingReleaseRequiredCheck,
		SettingRetroMinTasks, SettingDefaultCheck, SettingWorkerTools,
		SettingSetup, SettingSetupCacheKeyFiles, SettingSetupTimeout, SettingCheckTimeout, SettingCheckMaxParallel, SettingExtraRepos, SettingForemanRotateTokens, SettingForemanWakesPerDay, SettingPlanFiles, SettingPlanFileBranch,
		SettingBranchRetentionDays, SettingTracker, SettingTrackerURL, SettingTrackerPublic, SettingInstructions, SettingAmendmentGrowthMaxPct:
	default:
		return nil, fmt.Errorf("%w: unknown key %q; valid keys: %s", ErrInvalidSetting, key, strings.Join(SettingKeys, ", "))
	}
	raw, err := parseKnownValue(key, value)
	if err != nil {
		return nil, fmt.Errorf("%w; valid keys: %s", err, strings.Join(SettingKeys, ", "))
	}
	return raw, nil
}

// parseKnownValue validates the value of a key already known to be valid.
func parseKnownValue(key, value string) (json.RawMessage, error) {
	if value == "" {
		return nil, nil
	}
	if key == SettingDefaultCheck || key == SettingSetup || key == SettingAfterLand || key == SettingAfterRelease {
		return json.Marshal(strings.TrimSpace(value))
	}
	if key == SettingLandReady {
		v := strings.TrimSpace(value)
		if v == "" {
			return nil, nil
		}
		if filepath.IsAbs(v) || strings.HasPrefix(v, "/") || strings.ContainsAny(v, `\`) || strings.HasPrefix(v, "~") || !filepath.IsLocal(v) {
			return nil, fmt.Errorf("%w: %s takes a repo-relative command path inside the repository, got %q", ErrInvalidSetting, key, value)
		}
		return json.Marshal(v)
	}
	if key == SettingGatePlan || key == SettingGateLand {
		v := strings.TrimSpace(value)
		if v != GateAuto && v != GateAsk {
			return nil, fmt.Errorf("%w: %s takes %s or %s, got %q", ErrInvalidSetting, key, GateAuto, GateAsk, value)
		}
		return json.Marshal(v)
	}
	if key == SettingGateRelease {
		v := strings.TrimSpace(value)
		if v != GateAuto && v != GateAsk && v != GateNever {
			return nil, fmt.Errorf("%w: %s takes %s, %s or %s, got %q", ErrInvalidSetting, key, GateAuto, GateAsk, GateNever, value)
		}
		return json.Marshal(v)
	}
	if key == SettingAfterReleaseLabel {
		v := strings.TrimSpace(value)
		if !releaseLabelRe.MatchString(v) {
			return nil, fmt.Errorf("%w: %s takes one runner label (letters, digits, dot, dash, underscore), got %q", ErrInvalidSetting, key, value)
		}
		return json.Marshal(v)
	}
	if key == SettingGatePush {
		v := strings.TrimSpace(value)
		if v != GateAuto && v != GateAsk && v != GateNever {
			return nil, fmt.Errorf("%w: %s takes %s, %s or %s, got %q", ErrInvalidSetting, key, GateAuto, GateAsk, GateNever, value)
		}
		return json.Marshal(v)
	}
	if key == SettingApprovalRestarted || key == SettingApprovalRetro || key == SettingRequireIssue || key == SettingTrackerPublic {
		v := strings.TrimSpace(value)
		if v != "true" && v != "false" {
			return nil, fmt.Errorf("%w: %s takes true or false, got %q", ErrInvalidSetting, key, value)
		}
		return json.Marshal(v == "true")
	}
	if key == SettingPlanReview {
		v := strings.TrimSpace(value)
		if v != "true" && v != "false" {
			return nil, fmt.Errorf("%w: %s takes true or false, got %q", ErrInvalidSetting, key, value)
		}
		return json.Marshal(v == "true")
	}
	if key == SettingPlanFiles {
		v := strings.TrimSpace(value)
		if v != PlanFilesOn && v != PlanFilesOff {
			return nil, fmt.Errorf("%w: %s takes %s or %s, got %q", ErrInvalidSetting, key, PlanFilesOn, PlanFilesOff, value)
		}
		return json.Marshal(v)
	}
	if key == SettingPlanReviewTier {
		v := strings.TrimSpace(value)
		if err := adapter.ValidateTier(v); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSetting, key, err)
		}
		return json.Marshal(v)
	}
	if key == SettingPlanReviewEffort {
		v := strings.TrimSpace(value)
		if err := adapter.ValidateTaskEffort(v); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSetting, key, err)
		}
		return json.Marshal(v)
	}
	if key == SettingLandTarget || key == SettingPlanFileBranch {
		v := strings.TrimSpace(value)
		if !validBranchName(v) {
			return nil, fmt.Errorf("%w: %s takes a branch name, got %q", ErrInvalidSetting, key, value)
		}
		return json.Marshal(v)
	}
	if key == SettingTracker || key == SettingTrackerURL {
		if strings.TrimSpace(value) == "" {
			return nil, nil
		}
		parse := parseTracker
		if key == SettingTrackerURL {
			parse = parseTrackerURL
		}
		v, err := parse(value)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}
	if key == SettingInstructions {
		if strings.TrimSpace(value) == "" {
			return nil, nil // an empty text is an unset value
		}
		if err := ValidateInstructions(value); err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
	if key == SettingWorkerTools {
		tools, err := adapter.ParseToolScope(value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSetting, key, err)
		}
		return json.Marshal(toolScopeText(tools))
	}
	if key == SettingApprovalMaxTasks {
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s takes an integer (0 = off, the default; negative = off too; the other rules still apply), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingAmendmentGrowthMaxPct {
		// Positive integers alone (§6.3): 0, a negative, a non-integer and
		// a signed +N are all refused — unlike approval_max_tasks, whose
		// 0 and negatives switch the rule off.
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 || strings.HasPrefix(value, "+") {
			return nil, fmt.Errorf("%w: %s takes a positive integer (the percent an amendment of an active plan may grow the approved plan by; 0 = off, the default), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingApprovalBudget {
		norm, _, _, err := parseBudgetValue(key, strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		return json.Marshal(norm)
	}
	if key == SettingSetupTimeout || key == SettingCheckTimeout || key == SettingReleaseCITimeout {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%w: %s takes a positive whole number of minutes, got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingCheckMaxParallel {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%w: %s takes a positive whole number (how many of the project's checks may run at once), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingForemanRotateTokens {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%w: %s takes a whole number of input tokens (0 = never rotate), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingBranchRetentionDays {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%w: %s takes a whole number of days (0 = delete at once), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingLandBatchMax {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 1 || n > maxLandBatchMax {
			return nil, fmt.Errorf("%w: %s takes a whole number from 1 to %d, got %q",
				ErrInvalidSetting, key, maxLandBatchMax, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingRetroMinTasks {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("%w: %s takes a whole number of flagged tasks (0 = off, the default; negative = off too), got %q",
				ErrInvalidSetting, key, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	if key == SettingForemanWakesPerDay {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > MaxForemanWakesPerDay {
			return nil, fmt.Errorf("%w: %s takes a positive whole number of foreman wakes per day, at most %d, got %q",
				ErrInvalidSetting, key, MaxForemanWakesPerDay, value)
		}
		return json.RawMessage(strconv.Itoa(n)), nil
	}
	var items []string
	var entries []ExtraRepo
	for _, item := range strings.Split(value, settingListSep) {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%w: %s is a %s-separated list with no empty items, got %q",
				ErrInvalidSetting, key, settingListSep, value)
		}
		// A user's approval_classes write states the whole list, so every
		// name is checked against the class table (class.go). Stop-asking
		// composes its value itself and never comes here for the class
		// list (approval_stop.go, carriedClassesValue).
		if key == SettingApprovalClasses && ValidateClass(item) != nil {
			return nil, fmt.Errorf("%w: %s item: %s", ErrInvalidSetting, key, ClassRefusal(item))
		}
		if key == SettingApprovalToolGrants && !slicesContains(ToolGrantAllowlist, NarrowToolGrant(item)) {
			return nil, fmt.Errorf("%w: %s item %q is not in the tool-grant allowlist (%s)",
				ErrInvalidSetting, key, item, strings.Join(ToolGrantAllowlist, ", "))
		}
		if key == SettingRequesterApprovalRules {
			if slices.Contains(neverReleasableRules, item) {
				return nil, fmt.Errorf("%w: %s item %q is never a role's to release; a requester may release %s",
					ErrInvalidSetting, key, item, strings.Join(requesterRuleNames, ", "))
			}
			if !slices.Contains(requesterRuleNames, item) {
				return nil, fmt.Errorf("%w: %s item %q is not a rule name (%s)",
					ErrInvalidSetting, key, item, strings.Join(requesterRuleNames, ", "))
			}
		}
		if key == SettingReleaseNotify && strings.IndexFunc(item, unicode.IsSpace) >= 0 {
			return nil, fmt.Errorf("%w: %s item %q is not a role name (no spaces)", ErrInvalidSetting, key, item)
		}
		if key == SettingReleaseRequiredCheck && strings.ContainsFunc(item, unicode.IsControl) {
			return nil, fmt.Errorf("%w: %s item %q holds a control character", ErrInvalidSetting, key, item)
		}
		if key == SettingApprovalTiers && item != "light" && item != "standard" && item != "heavy" {
			return nil, fmt.Errorf("%w: %s item %q is not a tier (light, standard, heavy)",
				ErrInvalidSetting, key, item)
		}
		if key == SettingSetupCacheKeyFiles {
			if err := validateCacheKeyFile(item); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrInvalidSetting, err)
			}
		}
		if key == SettingExtraRepos {
			x, err := parseExtraRepoItem(item)
			if err != nil {
				return nil, err
			}
			entries = append(entries, x)
			continue
		}
		if key == SettingApprovalProtectedPaths {
			if _, err := filepath.Match(item, "x"); err != nil {
				return nil, fmt.Errorf("%w: %s item %q is not a valid glob: %v", ErrInvalidSetting, key, item, err)
			}
		}
		items = append(items, item)
	}
	if key == SettingExtraRepos {
		// Resolved here, once, so the stored default is canonical and
		// carries the URL the runner fetches from (§5.8).
		resolved, err := resolveExtraRepos(entries)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resolved)
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", key, err)
	}
	return b, nil
}

// ValidateSettingValue reports whether the key and value would be
// accepted, so the CLI can refuse before it contacts the engine.
func ValidateSettingValue(key, value string) error {
	_, err := parseSettingValue(key, value)
	return err
}

// settingsViewTx renders the project's settings row: each key's
// effective value and whether the row overrides it. wakeBudgetDefault
// is the engine-wide wake budget (§4.3) the foreman_wakes_per_day key
// falls back to.
func settingsViewTx(tx *sql.Tx, project int64, repo string, wakeBudgetDefault int) (ProjectSettings, error) {
	var raw, rawProv string
	if err := tx.QueryRow("SELECT settings, settings_prov FROM projects WHERE id = ?", project).Scan(&raw, &rawProv); err != nil {
		return ProjectSettings{}, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	prov, err := parseProv(rawProv)
	if err != nil {
		return ProjectSettings{}, fmt.Errorf("parse the provenance of project %d: %w", project, err)
	}
	present := map[string]json.RawMessage{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &present); err != nil {
			return ProjectSettings{}, fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
	}
	eff, err := projectApprovalTx(tx, project)
	if err != nil {
		return ProjectSettings{}, err
	}
	// land_target's default is the project's default branch (§6.3).
	var defaultBranch string
	if err := tx.QueryRow("SELECT COALESCE(NULLIF(default_branch, ''), ?) FROM projects WHERE id = ?", setupDefaultBranch, project).Scan(&defaultBranch); err != nil {
		return ProjectSettings{}, fmt.Errorf("read the default branch of project %d: %w", project, err)
	}
	list := func(l []string) string {
		if len(l) == 0 {
			return "none"
		}
		return strings.Join(l, settingListSep)
	}
	out := ProjectSettings{ProjectID: project, RepoURL: repo, ImportHash: prov.Hash}
	for _, k := range append(append([]string{}, SettingKeys...), configKeyInstructionsBase, configKeySkillsDir) {
		sv := SettingValue{Key: k, Source: SourceDefault}
		cur, has := present[k]
		sv.Default = !has
		if has {
			sv.Source = SourceLocal
			if prov.isImported(k, cur) {
				sv.Source, sv.Hash = SourceImported, prov.Hash
			}
		}
		switch k {
		case SettingApprovalMaxTasks:
			sv.Value = strconv.Itoa(*eff.MaxTasks)
		case SettingAmendmentGrowthMaxPct:
			// Unset, and a stored 0, are off and show 0, as
			// approval_max_tasks does.
			sv.Value = "0"
			if n, ok := rawInt(cur); has && ok && n > 0 {
				sv.Value = strconv.Itoa(n)
			}
		case SettingApprovalBudget:
			sv.Value = "none"
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingApprovalClasses:
			sv.Value = list(eff.Classes)
		case SettingApprovalProtectedPaths:
			sv.Value = list(eff.ProtectedPaths)
		case SettingApprovalToolGrants:
			sv.Value = list(eff.ToolGrants)
		case SettingGatePlan:
			sv.Value = GateAuto
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingGateLand:
			sv.Value = GateAuto
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingGatePush:
			sv.Value = GateAuto
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingPlanReview:
			sv.Value = "true"
			if has {
				if b, err := strconv.ParseBool(string(cur)); err == nil {
					sv.Value = strconv.FormatBool(b)
				}
			}
		case configKeyInstructionsBase:
			sv.Value = instructionsBaseText(cur)
		case configKeySkillsDir:
			sv.Value = DefaultSkillsDir
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingPlanFiles:
			sv.Value = PlanFilesOn
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingPlanFileBranch:
			sv.Value = defaultPlanFileBranch
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingPlanReviewTier:
			sv.Value = adapter.TierStandard
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingPlanReviewEffort:
			sv.Value = defaultTaskEffort
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingApprovalTiers:
			sv.Value = list(eff.ApprovalTiers)
		case SettingApprovalRestarted:
			sv.Value = strconv.FormatBool(eff.ApprovalRestarted)
		case SettingApprovalRetro:
			sv.Value = strconv.FormatBool(eff.ApprovalRetro)
		case SettingRequireIssue:
			sv.Value = strconv.FormatBool(eff.RequireIssue)
		case SettingLandTarget:
			sv.Value = defaultBranch
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingGateRelease:
			sv.Value = GateNever
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingAfterReleaseLabel:
			sv.Value = defaultAfterReleaseLabel
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingRequesterApprovalRules, SettingReleaseNotify, SettingReleaseRequiredCheck:
			sv.Value = "none"
			if has {
				var l stringList
				if json.Unmarshal(cur, &l) == nil && len(l) > 0 {
					sv.Value = list(l)
				}
			}
		case SettingReleaseCITimeout:
			sv.Value = strconv.Itoa(defaultReleaseCITimeoutMins)
			if n, ok := rawInt(cur); has && ok && n > 0 {
				sv.Value = strconv.Itoa(n)
			}
		case SettingAfterLand, SettingAfterRelease, SettingLandReady:
			sv.Value = "none"
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingDefaultCheck:
			sv.Value = eff.DefaultCheck
			if sv.Value == "" {
				sv.Value = "none"
			}
		case SettingWorkerTools:
			sv.Value = "agent default"
			if s, ok := rawString(cur); ok {
				sv.Value = s
			}
		case SettingSetup:
			sv.Value = "none"
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingSetupCacheKeyFiles:
			sv.Value = "none"
			if has {
				var l stringList
				if json.Unmarshal(cur, &l) == nil && len(l) > 0 {
					sv.Value = list(l)
				}
			}
		case SettingCheckTimeout:
			sv.Value = strconv.Itoa(defaultCheckTimeoutMinutes)
			var n int
			if has && json.Unmarshal(cur, &n) == nil && n > 0 {
				sv.Value = strconv.Itoa(n)
			}
		case SettingCheckMaxParallel:
			// No built-in value: unset, or not a positive integer in the row,
			// is no cap of the project's own.
			sv.Value = "none"
			if n, ok := rawInt(cur); has && ok && n > 0 {
				sv.Value = strconv.Itoa(n)
			}
		case SettingSetupTimeout:
			sv.Value = strconv.Itoa(defaultSetupTimeoutMinutes)
			var n int
			if has && json.Unmarshal(cur, &n) == nil && n > 0 {
				sv.Value = strconv.Itoa(n)
			}
		case SettingExtraRepos:
			sv.Value = "none"
			if has {
				sv.Value = renderSettingRaw(k, cur)
			}
		case SettingForemanRotateTokens:
			// 0 is a value of its own (never rotate), not the default.
			sv.Value = strconv.Itoa(defaultForemanRotateTokens)
			if n, ok := rawInt(cur); has && ok {
				sv.Value = strconv.Itoa(n)
			}
		case SettingLandBatchMax:
			sv.Value = strconv.Itoa(defaultLandBatchMax)
			if n, ok := rawInt(cur); has && ok {
				sv.Value = strconv.Itoa(n)
			}
		case SettingRetroMinTasks:
			sv.Value = "0"
			if n, ok := rawInt(cur); has && ok {
				sv.Value = strconv.Itoa(n)
			}
		case SettingBranchRetentionDays:
			// 0 is a value of its own (delete at once), not the default.
			sv.Value = strconv.Itoa(defaultBranchRetentionDays)
			if n, ok := rawInt(cur); has && ok {
				sv.Value = strconv.Itoa(n)
			}
		case SettingTracker:
			sv.Value = trackerUnsetShown
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingTrackerURL:
			sv.Value = "none"
			if s, ok := rawString(cur); ok && s != "" {
				sv.Value = s
			}
		case SettingTrackerPublic:
			sv.Value = "false"
			if has {
				sv.Value = string(cur)
			}
		case SettingForemanWakesPerDay:
			budget := wakeBudgetDefault
			if n, ok := rawInt(cur); ok && n > 0 {
				budget = n
			}
			sv.Value = strconv.Itoa(budget)
		case SettingInstructions:
			text, _ := rawString(cur)
			sv.Value = instructionsSummary(text)
		}
		out.Settings = append(out.Settings, sv)
	}
	return out, nil
}

// ProjectSettings reads the project's settings; nil when the repo has
// no project.
func (e *Engine) ProjectSettings(ctx context.Context, repoURL string) (*ProjectSettings, error) {
	if repoURL == "" {
		return nil, fmt.Errorf("repo URL is required (product §5 rule 4: repos are addressed by URL)")
	}
	var out *ProjectSettings
	err := e.sweptView(ctx, func(tx *sql.Tx) error {
		var project int64
		var canon string
		err := lookupProjectTx(tx, repoURL, "id, repo_url", &project, &canon)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
		}
		v, err := settingsViewTx(tx, project, canon, e.cfg.ForemanWakeBudget)
		if err != nil {
			return err
		}
		out = &v
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the settings of the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	return out, nil
}

// LegacySettingWarnings returns one startup notice per legacy company-role
// value present in a project's stored settings. The values stay stored and
// visible for compatibility, but no engine behavior reads them.
func (e *Engine) LegacySettingWarnings(ctx context.Context) ([]string, error) {
	var warnings []string
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id, settings FROM projects ORDER BY id")
		if err != nil {
			return fmt.Errorf("list project settings for legacy warnings: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var project int64
			var raw string
			if err := rows.Scan(&project, &raw); err != nil {
				return fmt.Errorf("read project settings for legacy warnings: %w", err)
			}
			present := map[string]json.RawMessage{}
			if raw != "" {
				if err := json.Unmarshal([]byte(raw), &present); err != nil {
					return fmt.Errorf("parse the settings of project %d: %w", project, err)
				}
			}
			for _, key := range legacySettingKeys {
				if _, stored := present[key]; stored {
					warnings = append(warnings, fmt.Sprintf("project %d: %s", project, legacySettingWarning(key)))
				}
			}
		}
		return rows.Err()
	})
	return warnings, err
}

// SetProjectSettings applies key=value pairs to the repo's project, all
// or nothing: every pair is validated first. An empty value resets an
// ordinary key to its default; either legacy company-role key is refused,
// empty or not. Keys the settings row holds that this call does
// not name are kept. A repo with no project gets one, born by setup like
// the foreman choice's. Returns the settings as they now stand.
func (e *Engine) SetProjectSettings(ctx context.Context, repoURL string, values map[string]string) (ProjectSettings, error) {
	if repoURL == "" {
		return ProjectSettings{}, fmt.Errorf("%w: repo URL is required (product §5 rule 4: repos are addressed by URL)", ErrInvalidSetting)
	}
	if len(values) == 0 {
		return ProjectSettings{}, fmt.Errorf("%w: no key=value given; valid keys: %s", ErrInvalidSetting, strings.Join(SettingKeys, ", "))
	}
	for _, key := range legacySettingKeys {
		if _, set := values[key]; set {
			return ProjectSettings{}, removedSettingError(key)
		}
	}
	canon, cerr := Canonicalize(repoURL)
	if cerr != nil {
		return ProjectSettings{}, fmt.Errorf("%w: %v", ErrInvalidSetting, cerr)
	}
	branch, berr := createBranch(ctx, ErrInvalidSetting)
	if berr != nil {
		return ProjectSettings{}, berr
	}
	var out ProjectSettings
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var project int64
		var shownRepo string
		err := lookupProjectTx(tx, repoURL, "id, repo_url", &project, &shownRepo)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			project, err = createProjectTx(tx, repoURL, branch, "", "", now)
			if err != nil {
				return err
			}
			shownRepo = canon
		case err != nil:
			return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
		}
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		if err := e.applySettingsTx(tx, project, values, now); err != nil {
			return err
		}
		if err := releaseGateRefusalTx(tx, project, values); err != nil {
			return err
		}
		out, err = settingsViewTx(tx, project, shownRepo, e.cfg.ForemanWakeBudget)
		if err != nil {
			return err
		}
		_, issue := values[SettingRequireIssue]
		_, kind := values[SettingTracker]
		_, forge := values[SettingTrackerURL]
		if kind || forge {
			warn, err := releaseCIWarningTx(tx, project)
			if err != nil {
				return err
			}
			out.Warning = joinWarnings(out.Warning, warn)
		}
		if !issue && !kind {
			return nil
		}
		warn, err := requireIssueWarningTx(tx, project)
		out.Warning = joinWarnings(out.Warning, warn)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrInvalidSetting) {
			return ProjectSettings{}, err
		}
		return ProjectSettings{}, fmt.Errorf("set the settings of the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	return out, nil
}

// joinWarnings joins the warnings one call earned, skipping empty ones.
func joinWarnings(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

// applySettingsTx validates key=value pairs and applies them to the
// project's settings row (§6.3): the one write path every setting change
// takes — `brigada project set` and an approve that stops asking — with
// the change recorded in the history. An empty value resets the key to
// its default.
func (e *Engine) applySettingsTx(tx *sql.Tx, project int64, values map[string]string, now time.Time) error {
	parsed := map[string]json.RawMessage{}
	for k, v := range values {
		raw, err := parseSettingValue(k, v)
		if err != nil {
			return err
		}
		parsed[k] = raw
	}
	return e.applyParsedSettingsTx(tx, project, values, parsed, now)
}

// applyParsedSettingsTx writes values already parsed into the project's
// settings row and records the change in the history: applySettingsTx's
// write, shared with stop-asking, which parses its class list itself.
func (e *Engine) applyParsedSettingsTx(tx *sql.Tx, project int64, values map[string]string, parsed map[string]json.RawMessage, now time.Time) error {
	var rawSettings, rawProv string
	if err := tx.QueryRow("SELECT settings, settings_prov FROM projects WHERE id = ?", project).Scan(&rawSettings, &rawProv); err != nil {
		return fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	if err := applySettingsRowTx(tx, project, rawSettings, rawProv, parsed, now); err != nil {
		return err
	}
	_, err := appendEventTx(tx, evProjectSettingSet, project, 0, 0,
		eventPayload{Reason: strings.Join(settingPairs(values), "; ")}, now)
	return err
}

// applySettingsRowTx merges parsed values into the project's settings
// row, keeping the keys the call does not name and clearing the
// provenance of the ones it sets: a key set here is a local override
// from now on.
func applySettingsRowTx(tx *sql.Tx, project int64, rawSettings, rawProv string, parsed map[string]json.RawMessage, now time.Time) error {
	row := map[string]json.RawMessage{}
	if rawSettings != "" {
		if err := json.Unmarshal([]byte(rawSettings), &row); err != nil {
			return fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
	}
	prov, err := parseProv(rawProv)
	if err != nil {
		return fmt.Errorf("parse the provenance of project %d: %w", project, err)
	}
	for k, raw := range parsed {
		// A key set here is a local override from now on, even when it
		// holds the value the import set; a reset returns it to the
		// default, which no import owns either.
		delete(prov.Imported, k)
		if raw == nil {
			delete(row, k)
		} else {
			row[k] = raw
		}
	}
	if err := checkTrackerRow(row); err != nil {
		return err
	}
	b, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("encode the settings of project %d: %w", project, err)
	}
	pb, err := prov.encode()
	if err != nil {
		return fmt.Errorf("encode the provenance of project %d: %w", project, err)
	}
	if _, err := tx.Exec("UPDATE projects SET settings = ?, settings_prov = ?, updated_at = ? WHERE id = ?", string(b), pb, fmtTime(now), project); err != nil {
		return fmt.Errorf("store the settings of project %d: %w", project, err)
	}
	if raw, touched := parsed[SettingInstructions]; touched {
		// The instructions setting is the worker role's text (§5.9):
		// every change of it here mirrors into the role row, so the
		// setting's readers and the role's see one text. A set here is
		// a local override from now on; a reset returns the role to
		// not configured, where the embedded default applies.
		if raw == nil {
			if _, err := tx.Exec("DELETE FROM role_instructions WHERE project_id = ? AND role = ?", project, RoleWorker); err != nil {
				return fmt.Errorf("clear the worker instructions of project %d: %w", project, err)
			}
		} else if text, ok := rawString(raw); ok && text != "" {
			if err := upsertRoleInstructionTx(tx, project, RoleWorker, text, SourceLocal, "", now); err != nil {
				return err
			}
		}
	}
	return nil
}
