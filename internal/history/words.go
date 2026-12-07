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
	Plan        int64   `json:"plan"`
	Status      string  `json:"status"`
	Branch      string  `json:"branch"`
	Pushed      string  `json:"pushed"`
	Harness     string  `json:"harness"`
	Model       string  `json:"model"`
	FromHarness string  `json:"from_harness"`
	FromModel   string  `json:"from_model"`
	Account     string  `json:"account"`
	QuotaScope  string  `json:"quota_scope"`
	Until       string  `json:"until"`
	Files       int64   `json:"files_changed"`
	Added       int64   `json:"lines_added"`
	Removed     int64   `json:"lines_removed"`
	Reason      string  `json:"reason"`
	Commit      string  `json:"commit"`
	CheckReused int64   `json:"check_reused_job"`
	Tasks       []int64 `json:"tasks"`
	RetroTexts  []struct {
		Key string `json:"key"`
	} `json:"retro_texts"`
	// A retro_outside's findings, the entries the engine dropped (Count)
	// and its marks (§14.2).
	Outside     []outsideFinding `json:"outside"`
	Count       int64            `json:"count"`
	NotReviewed bool             `json:"not_reviewed"`
	Withdrawn   bool             `json:"withdrawn"`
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

// StoppedWork names a stopped run's pushed work on its task_failed event
// (§5.6): the branch and, when known, its size against the base. It is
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
		return plan + " approved", true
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
		if p.Branch != "" {
			return task + " failed; the stopped run's work is on " + StoppedWork(p.Branch, p.Files, p.Added, p.Removed), true
		}
		return task + " failed", true
	case "task_land_failed":
		return task + " land failed", true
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
	}
	return "", false
}

// EventCols is an event in the columns `brigada top` reads as a table.
type EventCols struct {
	// Kind is the one-word class: plan, task, review, agent or, for any
	// other allowlisted kind, its own word.
	Kind string
	// Number is the plan's or task's number, 0 when the event has none.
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
		return plan("approved")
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
	}
	return EventCols{}, false
}

// coolingName is what an agent_cooling names: the quota scope when the
// event recorded one, the account for events recorded before scopes.
func coolingName(p wordsPayload) string {
	if p.QuotaScope != "" {
		return p.QuotaScope
	}
	return p.Account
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
