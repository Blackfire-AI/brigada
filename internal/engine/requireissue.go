package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The issue requirement (§6.1 "Requiring an issue"): with the project
// setting require_issue on, a new implement task names at least one open
// issue of the project's tracker, through refs or closes, or through a
// commit line `Refs <owner>/<repo>#<n>` or `Closes <owner>/<repo>#<n>`
// for the project's own repository. The pieces here are the collect, the
// check and the refusal texts; the callers decide when they run.

// The bounds of one call's check (§6.1): the most distinct numbers a call
// may name, refused before any read, and the time the whole check may
// take, every read sequential under the one deadline.
const (
	maxIssueCheckNumbers = 20
	issueCheckTimeout    = 30 * time.Second
)

// requireIssueNoTrackerWarning is the warning a set or import earns that
// leaves require_issue on with no tracker the check can read (§6.1).
const requireIssueNoTrackerWarning = "every new implement task will be refused until a tracker is set"

// ErrIssueRequired marks every refusal of the issue requirement (§6.1).
// It never wraps ErrIssueRead, even for an unreadable tracker: the plan
// routes and the debug submit answer it as the caller's refusal, 400,
// never 503, which the MCP bridge retries.
var ErrIssueRequired = errors.New("require_issue refuses the task")

// IssueRefusal is one refusal of the issue requirement: its text, which
// names the task, is the whole message, and errors.Is matches
// ErrIssueRequired alone. Label and Numbers are what its
// issue_check_refused event records: the task the text names ("" when
// it names none) and the numbers the refusal is about.
type IssueRefusal struct {
	Text    string
	Label   string
	Numbers []int
}

// reason is the refusal's text without its task label, as the
// issue_check_refused event records it beside the label.
func (r *IssueRefusal) reason() string {
	if r.Label == "" {
		return r.Text
	}
	return strings.TrimPrefix(r.Text, r.Label+": ")
}

func (r *IssueRefusal) Error() string { return r.Text }

// Unwrap makes the refusal ErrIssueRequired, and nothing else.
func (r *IssueRefusal) Unwrap() error { return ErrIssueRequired }

// issueTaskLabel is the label a refusal opens with: `task 2 "name"`.
func issueTaskLabel(n int, name string) string {
	return fmt.Sprintf("task %d %q", n, name)
}

// issueNumbersNamed returns the distinct issue numbers a task names
// (§6.1), in the order they first appear: its refs, its closes, and each
// commit line that is exactly `Refs <owner>/<repo>#<n>` or
// `Closes <owner>/<repo>#<n>` for the project's repository. A repository
// URL that names no owner/repository makes no line name a number.
func issueNumbersNamed(refs, closes []int, lines []string, repoURL string) []int {
	return collectIssueNumbers(refs, closes, lines, repoURL, "Refs", "Closes")
}

// retroIssueNumbersNamed is issueNumbersNamed for a retro task (§6.1, §14.1):
// only refs and the qualified Refs lines name an issue; closes and a
// Closes line do not count.
func retroIssueNumbersNamed(refs []int, lines []string, repoURL string) []int {
	return collectIssueNumbers(refs, nil, lines, repoURL, "Refs")
}

func collectIssueNumbers(refs, closes []int, lines []string, repoURL string, words ...string) []int {
	var out []int
	seen := map[int]bool{}
	add := func(n int) {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range refs {
		add(n)
	}
	for _, n := range closes {
		add(n)
	}
	owner, repo, err := giteaParts(repoURL)
	if err != nil {
		return out
	}
	for _, line := range lines {
		if n, ok := issueLineNumber(line, owner+"/"+repo, words); ok {
			add(n)
		}
	}
	return out
}

// issueLineNumber reads one commit line as `<word> <owner>/<repo>#<n>`
// (§6.1): the whole line after trimming outer space, one of words
// exactly, one space, ownerRepo compared case-insensitively, n a
// positive decimal with no sign or leading zero.
func issueLineNumber(line, ownerRepo string, words []string) (int, bool) {
	word, rest, ok := strings.Cut(strings.TrimSpace(line), " ")
	if !ok || !slicesContains(words, word) {
		return 0, false
	}
	hash := strings.LastIndexByte(rest, '#')
	if hash < 0 || !strings.EqualFold(rest[:hash], ownerRepo) {
		return 0, false
	}
	digits := rest[hash+1:]
	if digits == "" || digits[0] < '1' || digits[0] > '9' {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// issueCheckTask is one task a call creates or changes, as the check
// sees it: its label, whether it is a retro (whose none-named refusal has
// its own words), Named, the numbers its resulting lists name, collected
// by issueNumbersNamed or retroIssueNumbersNamed, to which the
// at-least-one rule applies, and Read, the numbers to read from the
// forge. A new task reads all it names; a respec reads only what its
// stored lists did not name already.
type issueCheckTask struct {
	Label string
	Retro bool
	Named []int
	Read  []int
}

// issueFetch reads one number for the check; ctx carries the check's
// deadline.
type issueFetch func(ctx context.Context, number int) (*Issue, error)

// checkIssues is the issue requirement's check of one call (§6.1) with
// the shipped bound: every task names a number, the call names at most
// maxIssueCheckNumbers distinct ones, and each is an open issue on the
// project's tracker. tracker and repoURL are the project's. A tracker
// that names no forge — none, or unset on a repository off GitHub — fails
// closed with no read. The check reads with GET alone, comments never,
// and writes nothing to the store.
func (e *Engine) checkIssues(ctx context.Context, tracker trackerSetting, repoURL string, tasks []issueCheckTask) error {
	unreachable := trackerRefusal(tracker.Kind, repoOnGitHub(repoURL))
	fetch := func(ctx context.Context, n int) (*Issue, error) {
		if unreachable != nil {
			return nil, unreachable
		}
		return e.fetchIssue(ctx, tracker, repoURL, n, false)
	}
	bound := issueCheckTimeout
	if e.issueBound > 0 {
		bound = e.issueBound
	}
	return checkIssueTasks(ctx, bound, repoURL, tasks, fetch)
}

// checkIssueTasks is checkIssues over any fetch and bound. A task naming
// no number is refused first, then a call over the cap of distinct
// numbers to read, both before any read; then each distinct number to
// read is read once, in order, under one deadline of bound over the
// whole check, and the first that is not an open issue refuses the task
// that first named it. Every failure but a
// missing number is an unreachable tracker: the check fails closed.
func checkIssueTasks(ctx context.Context, bound time.Duration, repoURL string, tasks []issueCheckTask, fetch issueFetch) error {
	for _, t := range tasks {
		if len(t.Named) == 0 {
			return issueNoneNamedRefusal(t.Label, repoURL, t.Retro)
		}
	}
	type named struct {
		number int
		label  string
	}
	var order []named
	seen := map[int]bool{}
	for _, t := range tasks {
		for _, n := range t.Read {
			if seen[n] {
				continue
			}
			seen[n] = true
			order = append(order, named{n, t.Label})
		}
	}
	if len(order) > maxIssueCheckNumbers {
		ref := issueOverCapRefusal(order[maxIssueCheckNumbers].label, len(order)).(*IssueRefusal)
		for _, it := range order {
			ref.Numbers = append(ref.Numbers, it.number)
		}
		return ref
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	for _, it := range order {
		issue, err := fetch(ctx, it.number)
		var refused error
		switch {
		case ctx.Err() != nil:
			refused = issueUnreachableRefusal(it.label, fmt.Sprintf("the check took longer than %s", bound))
		case errors.Is(err, ErrIssueNotFound):
			refused = issueRefusal(it.label, "issue %d does not exist on the project's tracker", it.number)
		case err != nil:
			refused = issueUnreachableRefusal(it.label, strings.TrimPrefix(err.Error(), ErrIssueRead.Error()+": "))
		case issue == nil:
			refused = issueUnreachableRefusal(it.label, "the tracker gave no answer")
		case issue.PullRequest:
			refused = issueRefusal(it.label, "%d is a pull request, not an issue", it.number)
		case !strings.EqualFold(issue.State, "open"):
			refused = issueRefusal(it.label, "issue %d is closed: name an open issue", it.number)
		}
		if refused != nil {
			refused.(*IssueRefusal).Numbers = []int{it.number}
			return refused
		}
	}
	return nil
}

func issueRefusal(label, format string, args ...any) error {
	return &IssueRefusal{Text: label + ": " + fmt.Sprintf(format, args...), Label: label}
}

// issueUnreachableRefusal is the fail-closed refusal (§6.1): the tracker
// could not be read, for reason.
func issueUnreachableRefusal(label, reason string) error {
	return issueRefusal(label, "the tracker could not be read, so require_issue refuses the task (nothing was created): %s. Try again later. The user can turn require_issue off.",
		strings.TrimSuffix(reason, "."))
}

// issueOverCapRefusal refuses a call naming more than
// maxIssueCheckNumbers distinct numbers, before any read (§6.1): label is
// the task that named the first number over the cap, count the call's
// distinct numbers.
func issueOverCapRefusal(label string, count int) error {
	return issueRefusal(label, "require_issue reads at most %d distinct issues in one call, and this call names %d: split the plan into calls that name at most %d each. Nothing was created.",
		maxIssueCheckNumbers, count, maxIssueCheckNumbers)
}

// issueNoneNamedRefusal refuses a task that names no issue (§6.1), in
// the implement task's words or, with retro, the retro's, which never
// suggest closes. A repository URL that names no owner/repository says
// so instead of offering a commit line.
func issueNoneNamedRefusal(label, repoURL string, retro bool) error {
	owner, repo, err := giteaParts(repoURL)
	ownerRepo := owner + "/" + repo
	switch {
	case retro && err != nil:
		return issueRefusal(label, "require_issue is on for this project: a retro names its change's issue in refs; this project's repository names no owner/repository, so no commit_lines entry can name one, and a retro takes no closes. If the change has no issue, ask the user with ask_user to have one opened. Then call again.")
	case retro:
		return issueRefusal(label, "require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line \"Refs %s#n\" for this project's repository %s; a retro takes no closes, and a \"Closes ...\" line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.",
			ownerRepo, ownerRepo)
	case err != nil:
		return issueRefusal(label, "require_issue is on for this project: an implement task names its change's issue in refs (or closes); this project's repository names no owner/repository, so no commit_lines entry can name one. If the change has no issue, ask the requester, or the user with ask_user, to have one opened. Then call again.")
	}
	return issueRefusal(label, "require_issue is on for this project: an implement task names its change's issue, in refs (or closes), or in commit_lines as the exact line \"Refs %s#n\" for this project's repository %s. If the change has no issue, ask the requester, or the user with ask_user, to have one opened. Then call again.",
		ownerRepo, ownerRepo)
}

// requireIssueWarningTx is the warning a settings change earns that
// leaves require_issue on while the check would fail closed for want of
// a tracker (§6.1): tracker none, or no tracker on a repository off
// GitHub. The change is applied; empty otherwise.
func requireIssueWarningTx(tx *sql.Tx, project int64) (string, error) {
	eff, err := projectApprovalTx(tx, project)
	if err != nil || !eff.RequireIssue {
		return "", err
	}
	t, err := projectTrackerTx(tx, project)
	if err != nil {
		return "", err
	}
	var repo string
	if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", project).Scan(&repo); err != nil {
		return "", fmt.Errorf("read the repository of project %d: %w", project, err)
	}
	if trackerRefusal(t.Kind, repoOnGitHub(repo)) == nil {
		return "", nil
	}
	return requireIssueNoTrackerWarning, nil
}
