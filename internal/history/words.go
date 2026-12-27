package history

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// wordsPayload is the part of an event's payload the plain words use.
type wordsPayload struct {
	Plan int64 `json:"plan"`
	// By and Request name the requester role that decided a plan and its
	// delivery request; absent on the user's decision.
	By           string  `json:"by"`
	Request      int64   `json:"request"`
	Version      int64   `json:"version"`
	Status       string  `json:"status"`
	Branch       string  `json:"branch"`
	FromBranch   string  `json:"from_branch"`
	Pushed       string  `json:"pushed"`
	Harness      string  `json:"harness"`
	Model        string  `json:"model"`
	FromHarness  string  `json:"from_harness"`
	FromModel    string  `json:"from_model"`
	Account      string  `json:"account"`
	QuotaScope   string  `json:"quota_scope"`
	CoolingModel string  `json:"cooling_model"`
	Until        string  `json:"until"`
	Files        int64   `json:"files_changed"`
	Added        int64   `json:"lines_added"`
	Removed      int64   `json:"lines_removed"`
	ErrorKind    string  `json:"error_kind"`
	Reason       string  `json:"reason"`
	Commit       string  `json:"commit"`
	CheckReused  int64   `json:"check_reused_job"`
	Tasks        []int64 `json:"tasks"`
	RetroTexts   []struct {
		Key string `json:"key"`
	} `json:"retro_texts"`
	// A retro_outside's findings, the entries the engine dropped (Count)
	// and its marks (§14.2).
	Outside     []outsideFinding `json:"outside"`
	Count       int64            `json:"count"`
	NotReviewed bool             `json:"not_reviewed"`
	Withdrawn   bool             `json:"withdrawn"`
	// An issue_check_refused's caller and task label (§6.1).
	Caller    string `json:"caller"`
	TaskLabel string `json:"task_label"`
	// A release_requested's release, commit, issues and, for a role's
	// request, the role's address (§7.1).
	Release        int64   `json:"release"`
	SHA            string  `json:"sha"`
	From           string  `json:"from"`
	IssueNumbers   []int64 `json:"issue_numbers"`
	CIURL          string  `json:"ci_url"` // a release_ci's status page
	AfterRelease   string  `json:"after_release"`
	DefaultBranch  string  `json:"default_branch"`
	OldDefaultHead string  `json:"old_default_head"`
	PushUnclear    bool    `json:"push_unclear"`
	// A schedule firing's role, entry, due time, missed count, outcome
	// and job.
	Role   string `json:"role"`
	Entry  string `json:"entry"`
	DueAt  string `json:"due_at"`
	Missed int64  `json:"missed"`
	// ScheduleMessage is, on role_schedule_delivered, the id of the
	// role_schedule_message event delivered.
	ScheduleMessage int64  `json:"schedule_message"`
	Outcome         string `json:"outcome"`
	Job             int64  `json:"job"`
}

// outsideFinding is one outside finding of a retro_outside payload.
type outsideFinding struct {
	About string  `json:"about"`
	Tasks []int64 `json:"tasks"`
	Text  string  `json:"text"`
}

// outsideText is a retro's outside findings on one line, `agent #12:
// text; project #12, #14: text`.
func outsideText(findings []outsideFinding) string {
	parts := make([]string, len(findings))
	for i, f := range findings {
		parts[i] = joinWords(f.About, taskIDs(f.Tasks)) + ": " + oneLineReason(f.Text)
	}
	return strings.Join(parts, "; ")
}

// outsideColumns words a retro_outside (§14.5): the findings, marked when
// no reviewer read them, the count of dropped entries, or the withdrawal
// of the findings before it.
func outsideColumns(task int64, p wordsPayload) EventCols {
	cols := EventCols{Kind: "retro", Number: task, What: "outside"}
	if p.Withdrawn {
		cols.What = "outside withdrawn"
		return cols
	}
	if p.NotReviewed {
		cols.What = "outside, not reviewed"
	}
	cols.Subject = outsideText(p.Outside)
	if p.Count > 0 {
		dropped := strconv.FormatInt(p.Count, 10) + " dropped"
		if cols.Subject != "" {
			dropped = "; " + dropped
		}
		cols.Subject += dropped
	}
	return cols
}

// checkEnvKind is the error kind on the task_failed of a run that finished
// its work but whose check could not run (§5.5).
const checkEnvKind = "check_env"

// StoppedWork names the pushed work on a task_failed event: a stopped run's
// (§5.6), or the finished work of a run whose check could not run (§5.5).
// It gives the branch and, when known, its size against the base. It is
// the one wording history, top and status share; the needs-you line adds
// its restart hint after it.
func StoppedWork(branch string, files, added, removed int64) string {
	text := "branch " + branch
	if files != 0 || added != 0 || removed != 0 {
		text += fmt.Sprintf(" (%d files changed, +%d/-%d against the base)", files, added, removed)
	}
	return text
}

// CheckReused words a landing whose check was skipped on an identical
// tree (§7.1): the job whose passing check it reused, so a skip never
// reads as a missing check. The history's words, columns and key=value
// summary all say it this way.
func CheckReused(job int64) string {
	return "check skipped on an identical tree, reusing job " + strconv.FormatInt(job, 10) + "'s"
}

// decidedWords words a plan decision, approved or rejected: the verb
// alone for the user's, and for a requester role's the role
// and its delivery request, with a rejection's reason. A plan_rejected
// with no role has no words, as before requesters decided.
func decidedWords(verb string, p wordsPayload) string {
	if p.By == "" {
		return verb
	}
	words := fmt.Sprintf("%s by %s, requester of delivery request %d", verb, p.By, p.Request)
	if reason := oneLineReason(p.Reason); verb == "rejected" && reason != "" {
		words += ": " + reason
	}
	return words
}

// PathCount is a number of changed paths in words: `1 path`, else `N
// paths`.
func PathCount(n int64) string {
	if n == 1 {
		return "1 path"
	}
	return strconv.FormatInt(n, 10) + " paths"
}

// changedNeverLandsWords is what a task_changed_never_lands says of its
// task.
func changedNeverLandsWords(paths int64) string {
	return "changed " + PathCount(paths) + ", never lands"
}

// heavyRetryColumns words a task_heavy_retry (§8), the ladder's one extra
// attempt a task got on another heavy agent: the chosen agent's pair, the
// failed agent's pair and the reason on one line. The key=value line
// (summaryOf) names the ids and the pick beside them.
func heavyRetryColumns(task int64, p wordsPayload) EventCols {
	subject := p.Harness + "/" + p.Model + " after " + p.FromHarness + "/" + p.FromModel + " failed"
	if reason := oneLineReason(p.Reason); reason != "" {
		subject += ": " + reason
	}
	return EventCols{Kind: "task", Number: task, What: "heavy retry", Subject: subject}
}

// EventWords is an event in plain words, or false when its kind is not on
// the allowlist below: only the allowlist has words, and a message never
// does. clock turns a stored stamp into the clock time the words show for
// an agent_cooling's deadline; the caller picks the zone and the form.
// `brigada top` and `brigada history` word an event through this one
// function.
func EventWords(it Item, clock func(stamp string) string) (string, bool) {
	if it.Type != TypeEvent {
		return "", false
	}
	var p wordsPayload
	if len(it.Payload) > 0 {
		_ = json.Unmarshal(it.Payload, &p) // an unreadable payload words as an empty one
	}
	task := "task"
	if it.TaskID != 0 {
		task = "#" + strconv.FormatInt(it.TaskID, 10)
	}
	plan := "plan"
	if p.Plan != 0 {
		plan = "plan #" + strconv.FormatInt(p.Plan, 10)
	}
	agent := p.Harness + "/" + p.Model
	switch it.Kind {
	case "plan_done":
		return plan + " done", true
	case "plan_approved":
		return plan + " " + decidedWords("approved", p), true
	case "plan_rejected":
		if p.By == "" {
			return "", false
		}
		return plan + " " + decidedWords("rejected", p), true
	case "plan_reviewed":
		return plan + " " + reviewedWords(p), true
	case "plan_awaiting_approval":
		return plan + " awaiting approval", true
	case "task_done":
		return task + " done", true
	case "task_landed":
		words := task + " landed"
		if p.Pushed == "waiting" || p.Pushed == "local" {
			words += ", push waits"
		}
		if p.CheckReused != 0 {
			words += "; " + CheckReused(p.CheckReused)
		}
		return words, true
	case "task_pushed":
		return task + " pushed", true
	case "task_failed":
		if p.Branch != "" && p.ErrorKind == checkEnvKind {
			return task + " failed; the finished work, not checked, is on " + StoppedWork(p.Branch, p.Files, p.Added, p.Removed), true
		}
		if p.Branch != "" {
			return task + " failed; the stopped run's work is on " + StoppedWork(p.Branch, p.Files, p.Added, p.Removed), true
		}
		return task + " failed", true
	case "task_land_failed":
		return task + " land failed", true
	case "task_commit_message_set":
		return task + " commit message set", true
	case "task_changed_never_lands":
		return joinWords(task+" "+changedNeverLandsWords(p.Count), p.Branch), true
	case "task_heavy_retry":
		cols := heavyRetryColumns(it.TaskID, p)
		return task + " " + cols.What + " on " + cols.Subject, true
	case "review_verdict":
		verdict := "review no verdict"
		switch p.Status {
		case "approve":
			verdict = "review approve"
		case "changes":
			verdict = "review changes"
		}
		if p.Branch != "" {
			verdict += " " + p.Branch
		}
		return verdict, true
	case "agent_broken":
		return agent + " broken", true
	case "agent_recovered":
		return agent + " recovered", true
	case "agent_cooling":
		words := coolingName(p) + " cooling"
		if p.Until != "" {
			words += " until " + clock(p.Until)
		}
		return words, true
	case "foreman_report":
		return "report #" + strconv.FormatInt(it.JobID, 10), true
	case "foreman_turn_moved":
		return "foreman turn #" + strconv.FormatInt(it.JobID, 10) + " moved " +
			p.FromHarness + "/" + p.FromModel + " to " + p.Harness + "/" + p.Model, true
	case "retro_marked":
		words := "retro marked " + task
		if reason := oneLineReason(p.Reason); reason != "" {
			words += ": " + reason
		}
		return words, true
	case "retro_outside":
		cols := outsideColumns(it.TaskID, p)
		words := "retro " + cols.What + " " + task
		if cols.Subject != "" {
			words += ": " + cols.Subject
		}
		return words, true
	case "retro_offered", "retro_lapsed", "retro_declined", "retro_applied", "retro_apply_failed":
		cols, _ := retroColumns(it.Kind, p)
		return joinWords("retro "+cols.What, cols.Subject), true
	case "role_schedule_message", "role_scheduled":
		cols, detail := scheduleColumns(it.Kind, p)
		return joinWords("role", p.Role, cols.What, detail), true
	case "role_schedule_delivered":
		cols, detail := scheduleDeliveredColumns(p)
		return joinWords("role", p.Role, cols.What, detail), true
	case "issue_check_refused":
		cols := issueCheckColumns(p)
		words := "issue check refused"
		if cols.Number != 0 {
			words += " on " + plan
		}
		return words + ": " + cols.Subject, true
	case "default_branch_corrected":
		return "project default branch corrected " + correctedBranchText(p), true
	case "drain_abandoned":
		words := "engine drain abandoned"
		if reason := oneLineReason(p.Reason); reason != "" {
			words += ": " + reason
		}
		return words, true
	case "sync_landed":
		cols := syncLandedColumns(p)
		return joinWords("sync", cols.What+":", cols.Subject), true
	case "release_requested":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "requested:", releaseRequestedText(p)), true
	case "release_approved", "release_rejected":
		return joinWords("release", strconv.FormatInt(p.Release, 10), strings.TrimPrefix(it.Kind, "release_")+":", releaseDecidedText(p)), true
	case "release_merge_made":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "candidate made:", releaseMergeText(p)), true
	case "release_merged":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "merged:", releaseMergedText(p)), true
	case "release_ci":
		return joinWords("release", strconv.FormatInt(p.Release, 10), releaseCIWhat(p)+":", releaseCIText(p)), true
	case "release_held":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "held:", releaseHeldText(p)), true
	case "release_after":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "after_release:", releaseAfterText(p)), true
	case "release_settled":
		return joinWords("release", strconv.FormatInt(p.Release, 10), "settled:", releaseSettledText(p)), true
	}
	return "", false
}

// syncLandedColumns words a land-target sync that waits at the push gate
// (§7.1): whether the default head itself waits or a merge, the target and
// the waiting commit cut to 12 digits.
func syncLandedColumns(p wordsPayload) EventCols {
	cols := EventCols{Kind: "sync", What: "merge waits", Subject: p.Branch + "@" + sha12(p.Commit)}
	if p.Outcome == "fast_forwarded" {
		cols.What = "fast-forward waits"
	}
	return cols
}

// releaseDecidedText words the user's decision on a held release (§7.1):
// the commit as asked, cut to 12 digits.
func releaseDecidedText(p wordsPayload) string {
	return joinWords(sha12(p.SHA), "by the user")
}

// releaseMergeText words a release's candidate (§7.1): the commit made, its
// branch and the commit it releases, the ids cut to 12 digits.
func releaseMergeText(p wordsPayload) string {
	return joinWords(sha12(p.Commit), "on", p.Branch, "for", sha12(p.SHA))
}

// releaseMergedText words the default branch's move and its old head.
func releaseMergedText(p wordsPayload) string {
	return joinWords(sha12(p.Commit), "to", p.DefaultBranch, "from", sha12(p.OldDefaultHead))
}

// releaseCIWhat words the CI answer a release_ci records (§7.1).
func releaseCIWhat(p wordsPayload) string {
	switch p.Outcome {
	case "error":
		return "CI unreadable"
	case "ci_timeout":
		return "CI timeout"
	}
	return joinWords("CI", p.Outcome)
}

// releaseCIText words a release_ci's rest: the candidate commit cut to 12
// digits and the reason on one line, or the status page when the answer
// has no reason.
func releaseCIText(p wordsPayload) string {
	text := sha12(p.Commit)
	if reason := oneLineReason(p.Reason); reason != "" {
		return text + ": " + reason
	}
	return joinWords(text, p.CIURL)
}

// releaseHeldText words a release held for the user (§7.1): the commit cut
// to 12 digits, the default branch it waits to reach and why it is held.
func releaseHeldText(p wordsPayload) string {
	text := joinWords(sha12(p.SHA), "to", p.DefaultBranch)
	if reason := oneLineReason(p.Reason); reason != "" {
		text += ": " + reason
	}
	return text
}

// releaseAfterText words the after_release command's result (§7.1) on one
// line, behind the commit it ran at, cut to 12 digits.
func releaseAfterText(p wordsPayload) string {
	return sha12(p.Commit) + ": " + oneLineReason(p.AfterRelease)
}

// releaseSettledText words how a release ended (§7.1): the outcome, the
// commit cut to 12 digits and the outcome's words on one line. After a push
// with no clear answer it says first that the default branch may hold the
// candidate, but for push_refused: that branch is gone, and the outcome's
// own words say where the candidate may have gone.
func releaseSettledText(p wordsPayload) string {
	text := joinWords(strings.ReplaceAll(p.Outcome, "_", " "), sha12(p.SHA))
	if p.PushUnclear && p.Outcome != "push_refused" {
		text += ": " + p.DefaultBranch + " may already hold " + sha12(p.Commit)
	}
	if reason := oneLineReason(p.Reason); reason != "" {
		text += ": " + reason
	}
	return text
}

// sha12 is a commit id cut to 12 digits.
func sha12(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// releaseRequestedText words a release request (§7.1): the commit as
// asked, cut to 12 digits, who asked and the issues it names.
func releaseRequestedText(p wordsPayload) string {
	by := p.From
	if by == "" {
		by = "the user"
	}
	text := joinWords(sha12(p.SHA), "by", by)
	if len(p.IssueNumbers) > 0 {
		text += ", issues " + joinNumbers(p.IssueNumbers, ", ")
	}
	return text
}

// joinNumbers is nums in decimal, sep between them.
func joinNumbers(nums []int64, sep string) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(parts, sep)
}

// EventCols is an event in the columns `brigada top` reads as a table.
type EventCols struct {
	// Kind is the one-word class: plan, task, review, agent, engine, release, sync or, for any
	// other allowlisted kind, its own word.
	Kind string
	// Number is the plan's, task's or release's number, 0 when the event has none.
	Number int64
	// What is what happened, in a few words.
	What string
	// Subject is what the event is about beyond a number: a review's
	// branch, an agent's name; empty when it has none.
	Subject string
}

// EventColumns is EventWords as columns, from the same allowlist: it says
// false for exactly the items EventWords does. clock is as in EventWords.
func EventColumns(it Item, clock func(stamp string) string) (EventCols, bool) {
	if it.Type != TypeEvent {
		return EventCols{}, false
	}
	var p wordsPayload
	if len(it.Payload) > 0 {
		_ = json.Unmarshal(it.Payload, &p) // an unreadable payload words as an empty one
	}
	task := func(what string) (EventCols, bool) {
		return EventCols{Kind: "task", Number: it.TaskID, What: what}, true
	}
	// plan_done carries the last task's id in TaskID, so a plan's number
	// is the payload's alone.
	plan := func(what string) (EventCols, bool) {
		return EventCols{Kind: "plan", Number: p.Plan, What: what}, true
	}
	switch it.Kind {
	case "plan_done":
		return plan("done")
	case "plan_approved":
		return plan(decidedWords("approved", p))
	case "plan_rejected":
		if p.By == "" {
			return EventCols{}, false
		}
		return plan(decidedWords("rejected", p))
	case "plan_reviewed":
		return plan(reviewedWords(p))
	case "plan_awaiting_approval":
		return plan("awaiting approval")
	case "task_done":
		return task("done")
	case "task_landed":
		cols := EventCols{Kind: "task", Number: it.TaskID, What: "landed"}
		if p.Pushed == "waiting" || p.Pushed == "local" {
			cols.What = "landed, push waits"
		}
		if p.CheckReused != 0 {
			cols.Subject = CheckReused(p.CheckReused)
		}
		return cols, true
	case "task_pushed":
		return task("pushed")
	case "task_failed":
		if p.Branch != "" {
			return EventCols{Kind: "task", Number: it.TaskID, What: "failed",
				Subject: StoppedWork(p.Branch, p.Files, p.Added, p.Removed)}, true
		}
		return task("failed")
	case "task_land_failed":
		return task("land failed")
	case "task_commit_message_set":
		return task("commit message set")
	case "task_changed_never_lands":
		return EventCols{Kind: "task", Number: it.TaskID, What: changedNeverLandsWords(p.Count), Subject: p.Branch}, true
	case "task_heavy_retry":
		return heavyRetryColumns(it.TaskID, p), true
	case "review_verdict":
		what := "no verdict"
		switch p.Status {
		case "approve":
			what = "approve"
		case "changes":
			what = "changes"
		}
		return EventCols{Kind: "review", Number: it.TaskID, What: what, Subject: p.Branch}, true
	case "agent_broken":
		return EventCols{Kind: "agent", What: "broken", Subject: p.Harness + "/" + p.Model}, true
	case "agent_recovered":
		return EventCols{Kind: "agent", What: "recovered", Subject: p.Harness + "/" + p.Model}, true
	case "agent_cooling":
		subject := coolingName(p)
		if p.Until != "" {
			subject += " until " + clock(p.Until)
		}
		return EventCols{Kind: "agent", What: "cooling", Subject: subject}, true
	case "foreman_report":
		return EventCols{Kind: "report", What: "#" + strconv.FormatInt(it.JobID, 10)}, true
	case "foreman_turn_moved":
		return EventCols{Kind: "foreman", What: "turn moved",
			Subject: p.FromHarness + "/" + p.FromModel + " to " + p.Harness + "/" + p.Model}, true
	case "retro_marked":
		return EventCols{Kind: "retro", Number: it.TaskID, What: "marked", Subject: oneLineReason(p.Reason)}, true
	case "retro_outside":
		return outsideColumns(it.TaskID, p), true
	case "retro_offered", "retro_lapsed", "retro_declined", "retro_applied", "retro_apply_failed":
		return retroColumns(it.Kind, p)
	case "role_schedule_message", "role_scheduled":
		cols, _ := scheduleColumns(it.Kind, p)
		return cols, true
	case "role_schedule_delivered":
		cols, _ := scheduleDeliveredColumns(p)
		return cols, true
	case "issue_check_refused":
		return issueCheckColumns(p), true
	case "default_branch_corrected":
		return EventCols{Kind: "project", What: "default branch corrected", Subject: correctedBranchText(p)}, true
	case "drain_abandoned":
		return EventCols{Kind: "engine", What: "drain abandoned", Subject: oneLineReason(p.Reason)}, true
	case "sync_landed":
		return syncLandedColumns(p), true
	case "release_requested":
		return EventCols{Kind: "release", Number: p.Release, What: "requested", Subject: releaseRequestedText(p)}, true
	case "release_approved", "release_rejected":
		return EventCols{Kind: "release", Number: p.Release, What: strings.TrimPrefix(it.Kind, "release_"), Subject: releaseDecidedText(p)}, true
	case "release_merge_made":
		return EventCols{Kind: "release", Number: p.Release, What: "candidate made", Subject: releaseMergeText(p)}, true
	case "release_merged":
		return EventCols{Kind: "release", Number: p.Release, What: "merged", Subject: releaseMergedText(p)}, true
	case "release_ci":
		return EventCols{Kind: "release", Number: p.Release, What: releaseCIWhat(p), Subject: releaseCIText(p)}, true
	case "release_held":
		return EventCols{Kind: "release", Number: p.Release, What: "held", Subject: releaseHeldText(p)}, true
	case "release_after":
		return EventCols{Kind: "release", Number: p.Release, What: "after_release", Subject: releaseAfterText(p)}, true
	case "release_settled":
		return EventCols{Kind: "release", Number: p.Release, What: "settled", Subject: releaseSettledText(p)}, true
	}
	return EventCols{}, false
}

// correctedBranchText words a default_branch_corrected (§7.1): the old
// branch, the new one and who asked.
func correctedBranchText(p wordsPayload) string {
	text := "from " + p.FromBranch + " to " + p.Branch
	if p.Caller != "" {
		text += " by " + p.Caller
	}
	return text
}

// reviewedWords words a plan_reviewed: the verdict and, when the event
// carries one, the plan version the review read.
func reviewedWords(p wordsPayload) string {
	words := "reviewed"
	if p.Status != "" {
		words += " " + strings.ReplaceAll(p.Status, "_", " ")
	}
	if p.Version != 0 {
		words += ", version " + strconv.FormatInt(p.Version, 10)
	}
	return words
}

// coolingName is what an agent_cooling names: the quota scope when the
// event recorded one, the account for events recorded before scopes.
func coolingName(p wordsPayload) string {
	name := p.Account
	if p.QuotaScope != "" {
		name = p.QuotaScope
	}
	if p.CoolingModel != "" {
		name += " (" + p.CoolingModel + ")"
	}
	return name
}

// retroColumns words a retro event of the project's timeline (§14.5): an
// offer with its tasks and their flags, a lapse with its tasks, a decline
// with its tasks and the foreman's reason on one line, a mark (worded
// apart, as it names its task) with the reason on one line, an application
// with its commit and the texts it changed, a failed one with its commit.
// The full payload — the offer's lines, the digests, the failure's
// reason — is the readable and raw views' text.
func retroColumns(kind string, p wordsPayload) (EventCols, bool) {
	commit := p.Commit
	if r := []rune(commit); len(r) > 7 {
		commit = string(r[:7])
	}
	switch kind {
	case "retro_offered":
		return EventCols{Kind: "retro", What: "offered", Subject: offeredTasks(p)}, true
	case "retro_lapsed":
		return EventCols{Kind: "retro", What: "lapsed", Subject: taskIDs(p.Tasks)}, true
	case "retro_declined":
		subject := taskIDs(p.Tasks)
		reason := oneLineReason(p.Reason)
		if subject != "" && reason != "" {
			subject += ": "
		}
		subject += reason
		return EventCols{Kind: "retro", What: "declined", Subject: subject}, true
	case "retro_applied":
		keys := make([]string, 0, len(p.RetroTexts))
		for _, t := range p.RetroTexts {
			keys = append(keys, t.Key)
		}
		return EventCols{Kind: "retro", What: "applied", Subject: joinWords(commit, strings.Join(keys, ", "))}, true
	case "retro_apply_failed":
		return EventCols{Kind: "retro", What: "apply failed", Subject: commit}, true
	}
	return EventCols{}, false
}

// scheduleColumns is a schedule firing's event as columns: the kind role,
// as the table shows every role event, and the role with the entry, its
// due time, the later times the firing missed and, on role_scheduled, the
// outcome and the job. detail is the subject without the role. The
// message's text and source, and the id of a firing's message, stay in the
// payload the JSON item shows.
func scheduleColumns(kind string, p wordsPayload) (cols EventCols, detail string) {
	parts := []string{"entry=" + p.Entry, "due=" + p.DueAt}
	if p.Missed != 0 {
		parts = append(parts, "missed="+strconv.FormatInt(p.Missed, 10))
	}
	what := "schedule message"
	if kind == "role_scheduled" {
		what = "scheduled"
		parts = append(parts, "outcome="+p.Outcome)
		if p.Job != 0 {
			parts = append(parts, "job="+strconv.FormatInt(p.Job, 10))
		}
	}
	detail = strings.Join(parts, " ")
	return EventCols{Kind: "role", What: what, Subject: joinWords("role", p.Role, detail)}, detail
}

// scheduleDeliveredColumns is a role_schedule_delivered as columns: the
// kind role, and the role with the entry, the job that carries the message
// and the id of the message's role_schedule_message event. detail is the
// subject without the role.
func scheduleDeliveredColumns(p wordsPayload) (cols EventCols, detail string) {
	parts := []string{"entry=" + p.Entry}
	if p.Job != 0 {
		parts = append(parts, "job="+strconv.FormatInt(p.Job, 10))
	}
	if p.ScheduleMessage != 0 {
		parts = append(parts, "message="+strconv.FormatInt(p.ScheduleMessage, 10))
	}
	detail = strings.Join(parts, " ")
	return EventCols{Kind: "role", What: "schedule delivered", Subject: joinWords("role", p.Role, detail)}, detail
}

// issueCheckColumns is an issue_check_refused as columns (§6.1): the
// amended plan's number, and the caller, the task the refusal names and
// its reason on one line.
func issueCheckColumns(p wordsPayload) EventCols {
	subject := p.Caller
	if p.TaskLabel != "" {
		subject = joinWords(subject, p.TaskLabel)
	}
	if reason := oneLineReason(p.Reason); reason != "" {
		subject += ": " + reason
	}
	return EventCols{Kind: "issue", Number: p.Plan, What: "check refused", Subject: subject}
}

// oneLineReason is a reason on one line, its runs of space folded.
func oneLineReason(reason string) string {
	return strings.Join(strings.Fields(reason), " ")
}

// offeredLine is one task line of a retro_offered reason as the engine
// writes it: `task <id> "<title>"; skills: <skills>; flags: <flags>`.
var offeredLine = regexp.MustCompile(`^task (\d+) .*; flags: (.*)$`)

// offeredTasks names an offer's tasks with their flags, `#12 needs_help,
// discoveries; #14 fix_rounds`, read from the offer's lines; the bare ids
// when the lines name none.
func offeredTasks(p wordsPayload) string {
	var parts []string
	for _, line := range strings.Split(p.Reason, "\n") {
		if m := offeredLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			parts = append(parts, "#"+m[1]+" "+m[2])
		}
	}
	if len(parts) == 0 {
		return taskIDs(p.Tasks)
	}
	return strings.Join(parts, "; ")
}

// taskIDs is `#12, #14`.
func taskIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = "#" + strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ", ")
}

// joinWords joins the non-empty words with a space.
func joinWords(words ...string) string {
	var out []string
	for _, w := range words {
		if w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}
