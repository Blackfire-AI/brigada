package notify

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// The event kinds the engine's log can carry that wake the user (§10).
// The set is the notification vocabulary: a plan finishing, the
// foreman's report after a headless turn, the foreman's limit and its
// budget out (§4.4, §4.3), its stop after a stall, an outage or a prompt
// too big, when the event is marked announced, and the reasons a task parks at
// needs_foreman — the same kinds the "needs you" queue reads in
// `brigada status`. Everything else in the log never notifies.
const (
	KindPlanDone               = "plan_done"                 // the plan's last open task finished (§6.2)
	KindTaskCheckFailed        = "task_check_failed"         // the check failed; the task waits for the foreman (§3)
	KindTaskNeedsHelp          = "task_needs_help"           // the worker asked its question (§3)
	KindTaskFailed             = "task_failed"               // the run failed; the foreman decides (§3)
	KindReviewChanges          = "review_changes"            // the reviewer wants changes (§7)
	KindReviewNoVerdict        = "review_no_verdict"         // the review ended without a usable verdict (§7)
	KindTaskOutOfRounds        = "task_out_of_rounds"        // the task spent its rounds; arrives with the rounds work
	KindForemanReport          = "foreman_report"            // a done foreman turn's final message, its report to the user (§3, §10)
	KindForemanLimited         = "foreman_limited"           // the foreman's CLI hit its subscription limit (§4.4, §10)
	KindForemanWakeBudgetSpent = "foreman_wake_budget_spent" // the day's foreman wake budget is spent (§4.3, §10)
	KindForemanWakeStalled     = "foreman_wake_stalled"      // failing turns stopped the foreman; notifies when announced (§10)
	KindForemanOutageSpent     = "foreman_outage_spent"      // an outage outlasted the foreman's retry window; notifies when announced (§10)
	KindForemanPromptTooBig    = "foreman_prompt_too_big"    // the foreman's prompt was too big for its CLI; notifies when announced (§10)
	KindAgentBroken            = "agent_broken"              // an agent was marked broken (§8 "Health", §10)
	KindPlanUnattended         = "plan_unattended"           // a parked plan the foreman does not hold (§10)
	KindTaskUnattended         = "task_unattended"           // a task parked at needs_foreman that the foreman does not hold (§10)
	// KindReviewUnservable: a task's queued review can never be taken —
	// no agent of another family offers review (§7, §10).
	KindReviewUnservable = "review_unservable"
	// KindPlanAwaitingApproval: a plan is over the approval limit and
	// waits for the user's yes (§6.3, §10).
	KindPlanAwaitingApproval = "plan_awaiting_approval"
	// KindDrainAbandoned: the engine's own drain pause stood with nothing
	// running, its stop gone (§8.3, §10). Once per pause.
	KindDrainAbandoned = "drain_abandoned"
	// KindReleaseSettled: a release ended (§7.1, §10). Only the user's own
	// request wakes the user; a role's is answered in its inbox.
	KindReleaseSettled = "release_settled"
	// KindReleaseHeld: a release waits for the user's approve or reject
	// (§7.1, §10). Every hold notifies, whoever asked; under ask the
	// user's own request is never held and writes no event.
	KindReleaseHeld = "release_held"
)

// title is the notification's bold line: the one name every banner
// carries, whatever happened, so a glance attributes it to brigada.
const title = "brigada"

// foremanTitle is the report's bold line: the banner that speaks with
// the foreman's own voice, so a one-line report reads as the foreman's
// word and not another of the engine's alerts.
const foremanTitle = "brigada foreman"

// reportPointer is what a cut view of a foreman report ends with: the
// command that shows the whole text (§9). Mirrored by the engine's
// status view, so every short view points the same way.
func reportPointer(jobID int64) string {
	return fmt.Sprintf("… (full: brigada history --job %d)", jobID)
}

// bodyLimit bounds a notification's body line: a check's tail or a
// review's findings can be long; a banner is not the place for them.
const bodyLimit = 200

// resetCommands begin the end of a broken reason that names its own reset
// command, as the engine words a refused setting's, a refused harness's
// or an outdated CLI's.
var resetCommands = []string{"; fix it, then `brigada agents reset ", "; update it, then `brigada agents reset ", "; once one exists, bring it back with `brigada agents reset "}

// Event is one log row in the shape the mapper needs: the delivery
// loop resolves the event's references (the task's plan, the title)
// and its payload's reason before mapping, so Message stays pure.
type Event struct {
	ID        int64
	Kind      string
	TaskID    int64 // 0 when the event names no task
	PlanID    int64 // 0 when the event names no plan
	PlanTitle string
	// JobID is the foreman job a foreman_report names (§9): the id the
	// pointer to the whole text names. 0 when the event names no job.
	JobID int64
	// Project is the event's project repo URL — the log's own project
	// reference first, else the plan its task or payload names. Empty
	// when no referent survives; the webhook carries it as-is.
	Project string
	// At is the log's created_at stamp: the time the webhook reports.
	At string
	// Reason is the payload's words for why the user is woken — the
	// check's tail, the worker's question, the review's findings —
	// already picked for the kind and flattened to one line, except a
	// report's, whose own lines the mapper cuts to the first.
	Reason string
	// Parked is true when the event parked its task (its payload names
	// needs_foreman or needs_user as the task's state); ParkedAtUser is
	// true when that state is needs_user. A needs-you kind wakes the user
	// only for a park at needs_user: a park at needs_foreman is the
	// foreman's, and task_unattended speaks when nobody handles it.
	Parked       bool
	ParkedAtUser bool
	// ParkKind is the kind of the parking event a task_unattended names;
	// the webhook's text reads it to keep a check's output off the relay.
	ParkKind string
	// Harness and Model name the agent an agent_broken event broke, so
	// the fallback banner's reset command names the real pair.
	Harness string
	Model   string
	// Retro is true on a retro plan's plan_done, and RetroChanged names
	// the paths of the texts its retro changed (§14.5, §10).
	Retro        bool
	RetroChanged []string
	// RetroOutside counts the outside findings a retro plan's plan_done
	// carries (§14.5).
	RetroOutside int
}

// needsForemanKinds are the event kinds whose body is "task #N needs
// you: <reason>" when they park a task at needs_user (§3, §7): the ways
// a task parks. A park at needs_foreman raises no banner of its own —
// the foreman handles it, and task_unattended raises the banner when it
// will not. task_check_failed and review_changes also land without
// parking, before a fix round; Message skips an event that did not park
// at needs_user (Event.ParkedAtUser).
var needsForemanKinds = map[string]bool{
	KindTaskCheckFailed: true,
	KindTaskNeedsHelp:   true,
	KindTaskFailed:      true,
	KindReviewChanges:   true,
	KindReviewNoVerdict: true,
	KindTaskOutOfRounds: true,
}

// Message maps one event to its notification's title and one-line
// body (§10). ok is false for every event kind that never wakes the
// user — the log's routine entries — which the delivery loop skips
// while still advancing its cursor past them.
func Message(ev Event) (t, body string, ok bool) {
	switch {
	case ev.Kind == KindPlanDone:
		body := fmt.Sprintf("plan #%d done: %s", ev.PlanID, ev.PlanTitle)
		if ev.Retro {
			body += "; " + retroChanged(ev.RetroChanged)
		}
		// The count keeps its room: a long list of paths is cut, not it.
		var outside string
		switch {
		case ev.RetroOutside == 1:
			outside = "; 1 outside finding"
		case ev.RetroOutside > 1:
			outside = fmt.Sprintf("; %d outside findings", ev.RetroOutside)
		}
		return title, oneLine(body, bodyLimit-len(outside)) + outside, true
	case ev.Kind == KindForemanReport:
		// A report is the foreman speaking, so its banner carries the
		// foreman's name; the body is the report's first line — written
		// for exactly this banner — never the lines after it (§3, §10).
		// A cut body — more lines followed, or the line itself ran past
		// the limit — ends with the pointer to the whole text in the
		// history (§9), the line cut to leave the pointer room. No
		// parked gate: a report is not a task waiting.
		body := firstLine(ev.Reason)
		flat := oneLine(body, bodyLimit)
		if cut := flat != body || strings.TrimSpace(ev.Reason[len(body):]) != ""; cut && ev.JobID > 0 {
			ptr := reportPointer(ev.JobID)
			body = oneLine(body, bodyLimit-len(ptr)) + ptr
		} else {
			body = flat
		}
		if body == "" {
			body = ev.Kind
		}
		return foremanTitle, body, true
	case ev.Kind == KindForemanLimited:
		// Reason is the reset time: the user chooses to wait, switch the
		// foreman, or go on without it. It is empty when the error named
		// none: waiting never ends such a limit, so only the switch frees
		// the work (§4.4).
		if ev.Reason == "" {
			return title, "the foreman hit its limit (reset time unknown): its work does not resume by itself; switch it with `brigada project foreman`", true
		}
		return title, oneLine("the foreman hit its limit (until "+ev.Reason+"): wait, or switch it with `brigada project foreman`", bodyLimit), true
	case ev.Kind == KindForemanWakeBudgetSpent:
		// Reason is "20/20 today, resets <time>" — the budget spent and
		// the window's end (§4.3). The user raises it, or sends a
		// message: a wake that carries one is not charged.
		when := "resets at the next UTC day"
		if ev.Reason != "" {
			when = ev.Reason
		}
		return title, oneLine("the foreman's wake budget is spent ("+when+"); raise it with `brigada budget --wakes N` or send `brigada ask`", bodyLimit), true
	case ev.Kind == KindForemanWakeStalled || ev.Kind == KindForemanOutageSpent || ev.Kind == KindForemanPromptTooBig:
		// Reason is the whole fixed text, and empty for an event that
		// is not announced.
		return title, ev.Reason, ev.Reason != ""
	case ev.Kind == KindAgentBroken:
		// A reason with its own command keeps it whole: the words before
		// it are cut, from their end, so the setting's name stays too.
		for _, cmd := range resetCommands {
			if i := strings.LastIndex(ev.Reason, cmd); i >= 0 {
				end := ev.Reason[i:]
				return title, oneLine("agent broken, "+ev.Reason[:i], max(0, bodyLimit-len(end))) + end, true
			}
		}
		// Reason is "harness/model: why": the user fixes the login or
		// the runner, then resets the agent. The command names the real
		// pair and stays whole; the reason gives way to the limit.
		end := fmt.Sprintf(": fix it, then `brigada agent reset %s/%s`", ev.Harness, ev.Model)
		return title, oneLine("agent broken, "+ev.Reason, max(0, bodyLimit-len(end))) + end, true
	case ev.Kind == KindDrainAbandoned:
		// Reason is the needs-you entry's own words, both ways out
		// included.
		reason := ev.Reason
		if reason == "" {
			reason = ev.Kind
		}
		return title, oneLine(reason, bodyLimit), true
	case ev.Kind == KindReleaseSettled:
		// Reason is the settlement's words, empty for a role's request.
		return title, ev.Reason, ev.Reason != ""
	case ev.Kind == KindReleaseHeld:
		// Reason is the hold's words: every hold notifies, whoever asked.
		return title, ev.Reason, true
	case ev.Kind == KindPlanAwaitingApproval:
		// Reason is the limit's words (task count, classes, protected
		// paths); the user answers with approve or reject. The commands
		// stay whole; the reason gives way to the limit.
		head := fmt.Sprintf("plan #%d needs your approval: ", ev.PlanID)
		cmds := fmt.Sprintf(": `brigada plan approve %d` or `brigada plan reject %d`", ev.PlanID, ev.PlanID)
		return title, head + oneLine(ev.Reason, max(0, bodyLimit-len(head)-len(cmds))) + cmds, true
	case ev.Kind == KindPlanUnattended:
		reason := ev.Reason
		if reason == "" {
			reason = ev.Kind
		}
		return title, oneLine(fmt.Sprintf("plan #%d needs you: %s", ev.PlanID, reason), bodyLimit), true
	case ev.Kind == KindReviewUnservable:
		// Reason is the needs-you entry's own words: what is missing and
		// what the user can do about it.
		return title, oneLine(fmt.Sprintf("task #%d reviewing: %s", ev.TaskID, ev.Reason), bodyLimit), true
	case ev.Kind == KindTaskUnattended || needsForemanKinds[ev.Kind] && ev.ParkedAtUser:
		// task_unattended: a task parked at needs_foreman that the
		// foreman does not hold (§10); its Reason is the queue's words.
		reason := ev.Reason
		if reason == "" {
			reason = ev.Kind
		}
		return title, oneLine(fmt.Sprintf("task #%d needs you: %s", ev.TaskID, reason), bodyLimit), true
	}
	return "", "", false
}

// releaseWords is the banner of a release the user asked for from the
// command line, "" when a role asked. An after_release command's own output
// stays out of it, as a check's does. After a push with no clear answer it
// says, before any words the cut may take, that the default branch may hold
// the candidate; a push_refused with that mark is a branch that is gone.
func releaseWords(p eventPayload) string {
	if p.Caller != "user" {
		return ""
	}
	short := func(sha string) string { return sha[:min(len(sha), 12)] }
	branch := oneLine(p.DefaultBranch, 40)
	text := fmt.Sprintf("release %d: %s %s", p.Release, strings.ReplaceAll(p.Outcome, "_", " "), short(p.SHA))
	switch {
	case p.PushUnclear && p.Outcome == "push_refused":
		return oneLine(fmt.Sprintf("%s: %s is not on the remote; an earlier push may have reached it with %s", text, branch, short(p.Commit)), bodyLimit)
	case p.PushUnclear:
		text += fmt.Sprintf(": %s may already hold %s, look at that branch", branch, short(p.Commit))
	case p.Outcome == "released":
		text += " to " + branch
		result := p.AfterRelease
		for _, word := range []string{"failed", "unknown"} {
			if strings.HasPrefix(result, word) {
				result = word
			}
		}
		if result != "" {
			text += "; after_release " + result
		}
		return oneLine(text, bodyLimit)
	}
	if p.Reason != "" {
		text += ": " + p.Reason
	}
	return oneLine(text, bodyLimit)
}

// heldWords is the banner of a release the gate holds: the decision it
// waits for, with both commands whole. The branch names give way to the
// limit first, sharing the room; the changed gate's reason and an
// unclear push's words are fixed and always whole. The CI page and the
// issues stay out: the same line goes to the webhook.
func heldWords(p eventPayload) string {
	short := func(sha string) string { return sha[:min(len(sha), 12)] }
	var words string
	if p.Reason == "gate_release is now never" {
		words = "; gate_release is now never"
	}
	if p.PushUnclear {
		words += "; an earlier push may have gone through"
	}
	head := fmt.Sprintf("release %d needs your approval: ", p.Release)
	cmds := fmt.Sprintf(": `brigada release approve %d` or `brigada release reject %d`", p.Release, p.Release)
	sha := short(p.SHA)
	room := max(0, bodyLimit-len(head)-len(cmds)-len(words)-len(sha)-len("@ -> "))
	// The names share the room: each keeps up to half, and a short
	// one's slack goes to the other.
	land := oneLine(p.LandTarget, room/2)
	def := oneLine(p.DefaultBranch, room-len(land))
	if len(def) < room-len(land) {
		land = oneLine(p.LandTarget, room-len(def))
	}
	return head + land + "@" + sha + " -> " + def + cmds + words
}

// retroChanged words the texts a retro plan changed, as the engine's
// done report does (§14.5): "retro changed: <paths>", or "retro changed
// no texts".
func retroChanged(paths []string) string {
	if len(paths) == 0 {
		return "retro changed no texts"
	}
	return "retro changed: " + strings.Join(paths, ", ")
}

// hookText is the text the webhook posts for an event whose banner text
// is body: the same line, except that a failed check's own output never
// leaves the machine — the relay is a third party's, and a check's tail
// can carry whatever the command printed (§10). Every other kind, a
// task out of fix rounds with its reason included, posts the banner's
// line.
func hookText(ev Event, body string) string {
	if ev.Kind == KindTaskCheckFailed || ev.Kind == KindTaskUnattended && ev.ParkKind == KindTaskCheckFailed {
		return oneLine(fmt.Sprintf("task #%d needs you: its check failed", ev.TaskID), bodyLimit)
	}
	return body
}

// firstLine keeps s up to its first newline: the line of a report a
// banner shows, the rest left for `brigada status` and the history.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// oneLine flattens s to a single line of at most about max bytes:
// whitespace runs become one space — a reason may carry newlines — and
// the cut, when it lands inside the limit, backs off to a complete
// rune. Mirrored from the engine's status view, so a banner and the
// "needs you" queue say the same thing the same way.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 {
		_, size := utf8.DecodeLastRuneInString(s)
		if size == 1 && s[len(s)-1] >= utf8.RuneSelf {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}
