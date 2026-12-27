package history

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Render writes the timeline as plain text, one item per line:
//
//	<time> <kind> <subject>: <summary>
//
// A body that runs over several lines (a task spec, a worker result)
// keeps its shape, with every continuation line indented by two spaces
// so one item stays readable as one block. This is the rendering
// `brigada history` will sit on (§9).
func Render(w io.Writer, items []Item) error {
	for _, it := range items {
		line := strings.Join([]string{it.CreatedAt, it.Kind, subject(it)}, " ") + ": " + summary(it)
		if _, err := fmt.Fprintln(w, indentBody(line)); err != nil {
			return err
		}
	}
	return nil
}

// subject is what the item is about: the narrowest reference an event
// carries — its job, else its task, else its project — and a message's
// author, a message being someone's turn rather than a change to a row.
func subject(it Item) string {
	if it.Type == TypeMessage {
		return it.Author
	}
	switch {
	case it.JobID != 0:
		return "job " + strconv.FormatInt(it.JobID, 10)
	case it.TaskID != 0:
		return "task " + strconv.FormatInt(it.TaskID, 10)
	default:
		return "project " + strconv.FormatInt(it.ProjectID, 10)
	}
}

// summary is the one-line gist of the item: a message is its content,
// an event the fields its payload carries, as key=value. Unknown fields
// stay in the payload the JSON item shows; the rendering keeps to the
// vocabulary every engine event uses. It is Render's raw key=value line,
// the one that carries a failed check's command and exit code, a cooling's
// identity and stored stamp, and a task_failed's work=.
func summary(it Item) string { return summaryOf(it, true) }

// summaryOf is summary; withWork says whether the line is Render's raw
// key=value line, with a failed check's command and exit code, a cooling's
// identity and stored stamp, and a task_failed's work=. RenderReadable
// passes false and gets its text, which shows none of them.
func summaryOf(it Item, withWork bool) string {
	if it.Type == TypeMessage {
		return it.Content
	}
	var p struct {
		Answer     string `json:"answer"`
		Status     string `json:"status"`
		Reason     string `json:"reason"`
		Report     string `json:"report"`
		Lease      string `json:"lease"`
		Owner      int64  `json:"owner"`
		Run        int64  `json:"run"`
		Attempt    int64  `json:"attempt"`
		Epoch      int64  `json:"epoch"`
		Path       string `json:"path"`
		Bytes      int64  `json:"bytes"`
		Branch     string `json:"branch"`
		FromBranch string `json:"from_branch"`
		Files      int64  `json:"files_changed"`
		Added      int64  `json:"lines_added"`
		Removed    int64  `json:"lines_removed"`
		Commit     string `json:"commit"`
		Pushed     string `json:"pushed"`
		PushCmd    string `json:"push_cmd"`
		AfterLand  string `json:"after_land_error"`
		CheckReuse int64  `json:"check_reused_job"`
		TierAsked  string `json:"tier_asked"`
		TierServed string `json:"tier_served"`
		EffortFrom string `json:"effort_from"`
		EffortTo   string `json:"effort_to"`
		Agent      int64  `json:"agent"`
		Placement  string `json:"placement"`
		Layer      string `json:"layer"`
		Key        string `json:"key"`
		// A task_heavy_retry's whom and pick (§8), beside Agent, the chosen
		// agent's id: the failed agent's pair, the chosen one's, the
		// agents kept out, and the score and cost weight the choice fell by.
		FromHarness   string  `json:"from_harness"`
		FromModel     string  `json:"from_model"`
		Harness       string  `json:"harness"`
		Model         string  `json:"model"`
		FailedAgent   int64   `json:"failed_agent"`
		ExcludeAgents []int64 `json:"exclude_agents"`
		Score         float64 `json:"score"`
		Weight        *int    `json:"weight"`
		Prompt        *struct {
			Template     int      `json:"template"`
			Instructions string   `json:"instructions"`
			Reviewer     string   `json:"reviewer"`
			Skills       []string `json:"skills"`
		} `json:"prompt"`
		ToolGrants []string `json:"tool_grants"`
		Cleared    bool     `json:"commit_message_cleared"`
		Note       string   `json:"note"`
		// A failed check's command and exit code; the exit code is a pointer
		// so a stored zero prints and an absent key does not. The output tail
		// is reason.
		Check    string `json:"check"`
		ExitCode *int   `json:"exit_code"`
		// A cooling's identity and deadline, as stored: the quota scope
		// when recorded, else the account, the model line when one is
		// cooling, and the stamp.
		Account      string  `json:"account"`
		QuotaScope   string  `json:"quota_scope"`
		CoolingModel string  `json:"cooling_model"`
		Until        string  `json:"until"`
		Plan         int64   `json:"plan"`
		Class        string  `json:"class"`
		Tasks        []int64 `json:"tasks"`
		Count        int64   `json:"count"`
		RetroTexts   []struct {
			Key string `json:"key"`
			Old string `json:"old"`
			New string `json:"new"`
		} `json:"retro_texts"`
		Outside     []outsideFinding `json:"outside"`
		NotReviewed bool             `json:"not_reviewed"`
		Withdrawn   bool             `json:"withdrawn"`
		// An issue_check_refused's caller, task label and numbers (§6.1).
		Caller       string  `json:"caller"`
		TaskLabel    string  `json:"task_label"`
		IssueNumbers []int64 `json:"issue_numbers"`
		// A release event's release, commit and role address, and how a
		// release_settled ended (§7.1).
		Release int64  `json:"release"`
		Outcome string `json:"outcome"`
		SHA     string `json:"sha"`
		From    string `json:"from"`
		// CIResult and CIURL are the last CI answer of a release and its page.
		CIResult       string `json:"ci_result"`
		CIURL          string `json:"ci_url"`
		DefaultBranch  string `json:"default_branch"`
		OldDefaultHead string `json:"old_default_head"`
		PushUnclear    bool   `json:"push_unclear"`
		AfterRelease   string `json:"after_release"`
		// What else a release_settled carries: the issues the released
		// commits name and the recipients of the notice that got none.
		CommitIssues struct {
			Issues []struct {
				Number  int64 `json:"number"`
				Commits []struct {
					SHA string `json:"sha"`
				} `json:"commits"`
			} `json:"issues"`
			LeftOut int64 `json:"left_out"`
		} `json:"commit_issues"`
		NoticeSkipped []struct {
			Role   string `json:"role"`
			Reason string `json:"reason"`
		} `json:"notice_skipped"`
	}
	if json.Unmarshal(it.Payload, &p) != nil {
		return string(it.Payload)
	}
	if it.Kind == "role_message" {
		return roleMessageSummary(it.Payload)
	}
	if it.Kind == "task_tier_bumped" {
		return fmt.Sprintf("task tier %s -> %s: %s", p.TierAsked, p.TierServed, p.Reason)
	}
	if it.Kind == "task_effort_bumped" {
		return fmt.Sprintf("task effort %s -> %s: %s", p.EffortFrom, p.EffortTo, p.Reason)
	}
	if it.Kind == "job_agent_picked" {
		return pickedSummary(it.Payload)
	}
	if it.Kind == "job_cap_held" {
		return capHeldSummary(p.Layer, p.Key)
	}
	// A task plan recovery restored with a class outside the class table
	// (§6.3 "Stored classes"): kept verbatim, it runs as answer.
	if it.Kind == "task_class_unknown" {
		return fmt.Sprintf("plan %d: task %d restored with unknown class %s: it runs as answer", p.Plan, it.TaskID, p.Class)
	}
	// A task of a class that never lands ended done with changed files
	// (§6.2): the needs-you line's own words.
	if it.Kind == "task_changed_never_lands" {
		return fmt.Sprintf("task %d (class %s) changed %s on branch %s; %s never lands",
			it.TaskID, p.Class, PathCount(p.Count), p.Branch, p.Class)
	}
	if line, ok := roleRecordSummary(it.Kind, it.Payload); ok {
		return line
	}
	if line, ok := roleLimitSummary(it.Kind, it.Payload); ok {
		return line
	}
	if line, ok := roleReplyFailedSummary(it.Kind, it.Payload); ok {
		return line
	}
	if line, ok := roleDismissedSummary(it.Kind, it.Payload); ok {
		return line
	}
	if line, ok := roleWithdrawnSummary(it.Kind, it.Payload); ok {
		return line
	}
	if line, ok := roleIssueSummary(it.Kind, it.Payload); ok {
		return line
	}
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	addInt := func(k string, v int64) {
		if v != 0 {
			parts = append(parts, k+"="+strconv.FormatInt(v, 10))
		}
	}
	// Only a standalone review's events name their branch: it is the one
	// job with no task row to say where it reads. A landing's events —
	// task_landed, task_pushed — name their target branch too, and what
	// the gate made of the push: the resulting commit, the push state,
	// the exact push command of gate_push never, and an after_land
	// failure, reported and never undone (§6.3, §7.1).
	if it.Kind == "job_created" || it.Kind == "review_verdict" ||
		it.Kind == "task_landed" || it.Kind == "task_pushed" {
		add("branch", p.Branch)
	}
	add("answer", p.Answer)
	add("status", p.Status)
	// A retro event of the project's timeline (§14.5): an offer's or a
	// lapse's plan and tasks, a decline's tasks, the offer's count of
	// flagged tasks, and an application's commit with each text's old and
	// new digest; the offer's reason below holds a line per task with its
	// flags.
	if strings.HasPrefix(it.Kind, "retro_") {
		addInt("plan", p.Plan)
		if len(p.Tasks) > 0 {
			ids := make([]string, len(p.Tasks))
			for i, id := range p.Tasks {
				ids[i] = strconv.FormatInt(id, 10)
			}
			add("tasks", strings.Join(ids, ","))
		}
		// A retro_outside's count is the entries the engine dropped.
		if it.Kind == "retro_outside" {
			add("outside", outsideText(p.Outside))
			addInt("dropped", p.Count)
			if p.NotReviewed {
				add("not_reviewed", "true")
			}
			if p.Withdrawn {
				add("withdrawn", "true")
			}
		} else {
			addInt("count", p.Count)
		}
		add("commit", p.Commit)
		if len(p.RetroTexts) > 0 {
			texts := make([]string, len(p.RetroTexts))
			for i, rt := range p.RetroTexts {
				old := shortDigest(rt.Old)
				if old == "" {
					old = "(new)"
				}
				texts[i] = rt.Key + ":" + old + "->" + shortDigest(rt.New)
			}
			add("texts", strings.Join(texts, ","))
		}
	}
	if it.Kind == "task_landed" || it.Kind == "task_pushed" {
		add("commit", p.Commit)
		add("pushed", p.Pushed)
		add("push_cmd", p.PushCmd)
		add("after_land_error", p.AfterLand)
		if p.CheckReuse != 0 {
			add("check", strings.TrimPrefix(CheckReused(p.CheckReuse), "check "))
		}
	}
	if it.Kind == "default_branch_corrected" {
		add("from_branch", p.FromBranch)
		add("branch", p.Branch)
		add("caller", p.Caller)
	}
	if it.Kind == "issue_check_refused" {
		add("caller", p.Caller)
		add("task", p.TaskLabel)
		if len(p.IssueNumbers) > 0 {
			add("issues", joinNumbers(p.IssueNumbers, ","))
		}
	}
	if it.Kind == "release_approved" || it.Kind == "release_rejected" {
		addInt("release", p.Release)
		add("sha", p.SHA)
		add("by", p.Caller)
	}
	if it.Kind == "release_held" || it.Kind == "release_merge_made" || it.Kind == "release_merged" || it.Kind == "release_ci" || it.Kind == "release_after" || it.Kind == "release_settled" {
		addInt("release", p.Release)
		add("outcome", p.Outcome)
		add("sha", p.SHA)
		add("commit", p.Commit)
		add("branch", p.Branch)
		add("ci", p.CIResult)
		add("ci_url", p.CIURL)
		add("by", p.Caller)
		add("from", p.From)
		add("issues", joinNumbers(p.IssueNumbers, ","))
	}
	if it.Kind == "release_after" || it.Kind == "release_settled" {
		add("after_release", p.AfterRelease)
	}
	if it.Kind == "release_settled" {
		add("default_branch", p.DefaultBranch)
		named := make([]string, len(p.CommitIssues.Issues))
		for i, is := range p.CommitIssues.Issues {
			shas := make([]string, len(is.Commits))
			for j, c := range is.Commits {
				shas[j] = c.SHA
			}
			named[i] = strconv.FormatInt(is.Number, 10) + ":" + strings.Join(shas, "+")
		}
		add("commit_issues", strings.Join(named, ","))
		addInt("commit_issues_left_out", p.CommitIssues.LeftOut)
		skipped := make([]string, len(p.NoticeSkipped))
		for i, s := range p.NoticeSkipped {
			skipped[i] = s.Role + " (" + s.Reason + ")"
		}
		add("notice_skipped", strings.Join(skipped, ", "))
	}
	if it.Kind == "release_merged" {
		add("default_branch", p.DefaultBranch)
		add("old_default_head", p.OldDefaultHead)
	}
	if (it.Kind == "release_held" || it.Kind == "release_settled") && p.PushUnclear {
		add("push_unclear", "true")
	}
	if it.Kind == "release_requested" {
		addInt("release", p.Release)
		add("sha", p.SHA)
		add("by", p.Caller)
		add("from", p.From)
		add("issues", joinNumbers(p.IssueNumbers, ","))
	}
	if withWork {
		if it.Kind == "task_check_failed" || it.Kind == "task_out_of_rounds" {
			add("check", p.Check)
			if p.ExitCode != nil {
				parts = append(parts, "exit_code="+strconv.Itoa(*p.ExitCode))
			}
		}
		if it.Kind == "agent_cooling" {
			if p.QuotaScope != "" {
				add("quota_scope", p.QuotaScope)
			} else {
				add("account", p.Account)
			}
			add("cooling_model", p.CoolingModel)
			add("until", p.Until)
		}
	}
	// A task_heavy_retry (§8) says between which agents the ladder's extra
	// attempt moved — the failed agent's pair, then the chosen one's — and
	// how the choice fell: both ids, the agents kept out, the score and the
	// cost weight, in pickedSummary's words. The trigger and the run follow
	// below, as every kind's do.
	if it.Kind == "task_heavy_retry" {
		add("from", p.FromHarness+"/"+p.FromModel)
		add("to", p.Harness+"/"+p.Model)
		addInt("agent", p.Agent)
		addInt("failed_agent", p.FailedAgent)
		if len(p.ExcludeAgents) > 0 {
			add("excluded", joinNumbers(p.ExcludeAgents, ","))
		}
		if p.Score != 0 {
			add("score", strconv.FormatFloat(p.Score, 'f', -1, 64))
		}
		if p.Weight != nil {
			add("weight", strconv.Itoa(*p.Weight))
		}
	}
	add("reason", p.Reason)
	// The task_failed of a time-capped or stalled run (§5.6), and of a run
	// whose check could not run (§5.5), names the branch its work sits on
	// and that branch's size against the task's base.
	if it.Kind == "task_failed" {
		if withWork && p.Branch != "" {
			parts = append(parts, "work="+StoppedWork(p.Branch, p.Files, p.Added, p.Removed))
		}
	}
	if it.Kind == "task_note_set" {
		if p.Note == "" {
			p.Note = "(cleared)"
		}
		add("note", p.Note)
	}
	add("report", p.Report)
	add("lease", p.Lease)
	addInt("owner", p.Owner)
	addInt("run", p.Run)
	addInt("attempt", p.Attempt)
	addInt("epoch", p.Epoch)
	add("path", p.Path)
	addInt("bytes", p.Bytes)
	if p.Cleared {
		add("commit_message", "(cleared)")
	}
	if len(p.ToolGrants) > 0 {
		add("tool_grants", strings.Join(p.ToolGrants, ","))
	}
	// A leased job's prompt names what it was composed from (§9): the
	// template version and the digests, shortened to the usual 12.
	if p.Prompt != nil {
		short := shortDigest
		addInt("template", int64(p.Prompt.Template))
		add("instructions", short(p.Prompt.Instructions))
		add("reviewer", short(p.Prompt.Reviewer))
		skills := make([]string, len(p.Prompt.Skills))
		for i, d := range p.Prompt.Skills {
			skills[i] = short(d)
		}
		add("skills", strings.Join(skills, ","))
	}
	return strings.Join(parts, " ")
}

// shortDigest cuts a digest to the usual 12 characters.
func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// indentBody indents every line after the first by two spaces, so a
// multi-line body never blurs into the next item. A blank line stays
// blank — indentation on it would only be trailing whitespace.
func indentBody(line string) string {
	if !strings.Contains(line, "\n") {
		return line
	}
	lines := strings.Split(strings.TrimRight(line, "\n"), "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = "  " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

// pickedPlacement is a review's job_agent_picked line (issue #126): the
// reviewer's agent and how it relates to the author, the placement kind
// the lease recorded. Only a review's pick carries one; another job's
// pick renders as before.
func pickedPlacement(agent int64, placement string) string {
	who := "reviewer agent " + strconv.FormatInt(agent, 10)
	switch placement {
	case "cross_family":
		return who + " (cross_family: another family than the author)"
	case "same_family":
		return who + " (same_family: same family as the author, review.family=prefer)"
	case "same_agent":
		return who + " (same_agent: the author's own agent, review.family=prefer)"
	case "unknown":
		return who + " (unknown: the author's family unknown)"
	}
	return who + " (placement " + placement + ")"
}

// pickedPayload is the decision a job_agent_picked event records (§8):
// why the lease took its agent.
type pickedPayload struct {
	Agent         int64   `json:"agent"`
	Score         float64 `json:"score"`
	Pick          string  `json:"pick"`
	Weight        *int    `json:"weight"`
	Draw          float64 `json:"draw"`
	TierAsked     string  `json:"tier_asked"`
	TierServed    string  `json:"tier_served"`
	Placement     string  `json:"placement"`
	FamilyPolicy  string  `json:"family_policy"`
	Fallback      string  `json:"fallback"`
	Pin           int64   `json:"pin"`
	Session       bool    `json:"session"`
	ExcludeAgents []int64 `json:"exclude_agents"`
	Removed       []struct {
		Agent  int64  `json:"agent"`
		Reason string `json:"reason"`
	} `json:"removed"`
}

// pickedSummary words a job_agent_picked event for the timeline (§8): who
// was picked, its score, cost and draw, the tier asked and served, the
// placement and any fallback, and the agents the placement dropped with
// the reason for each. It is the one rendering `brigada history` and the
// MCP bridge's history share, so the two read the same decision.
func pickedSummary(payload []byte) string {
	var p pickedPayload
	if json.Unmarshal(payload, &p) != nil {
		return ""
	}
	var parts []string
	if p.Placement != "" {
		parts = append(parts, pickedPlacement(p.Agent, p.Placement))
	} else {
		parts = append(parts, "agent "+strconv.FormatInt(p.Agent, 10))
	}
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	add("pick", p.Pick)
	if p.Score != 0 {
		add("score", strconv.FormatFloat(p.Score, 'f', -1, 64))
	}
	if p.Weight != nil {
		add("weight", strconv.Itoa(*p.Weight))
	}
	if p.Draw != 0 {
		add("draw", strconv.FormatFloat(p.Draw, 'f', -1, 64))
	}
	if p.TierAsked != "" || p.TierServed != "" {
		tier := p.TierAsked
		if p.TierServed != "" && p.TierServed != p.TierAsked {
			tier += "->" + p.TierServed
		}
		add("tier", tier)
	}
	add("family", p.FamilyPolicy)
	add("fallback", p.Fallback)
	if p.Pin != 0 {
		add("pin", strconv.FormatInt(p.Pin, 10))
	}
	if p.Session {
		parts = append(parts, "session")
	}
	if len(p.ExcludeAgents) > 0 {
		ids := make([]string, len(p.ExcludeAgents))
		for i, id := range p.ExcludeAgents {
			ids[i] = strconv.FormatInt(id, 10)
		}
		add("excluded", strings.Join(ids, ","))
	}
	if len(p.Removed) > 0 {
		rem := make([]string, len(p.Removed))
		for i, r := range p.Removed {
			rem[i] = strconv.FormatInt(r.Agent, 10) + ": " + r.Reason
		}
		add("removed", strings.Join(rem, ", "))
	}
	return strings.Join(parts, " ")
}

// capHeldSummary words a job_cap_held event for the timeline (§8.1): the
// layer that had no room and, when the layer names an instance, that
// instance — the account label, model name, plan id or runner id.
func capHeldSummary(layer, key string) string {
	if layer == "" {
		return ""
	}
	s := "held: " + layer
	if key != "" {
		s += " on " + key
	}
	return s
}

// roleRecordSummary is the one line of a role turn's record outcome
// event: what was kept, left unfinished or refused.
func roleRecordSummary(kind string, payload []byte) (string, bool) {
	switch kind {
	case "role_record_saved", "role_turn_unfinished", "role_record_refused":
	default:
		return "", false
	}
	var p struct {
		Role   string   `json:"role"`
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
		Reason string   `json:"reason"`
		Detail string   `json:"detail"`

		RefusedAtPrepare bool `json:"refused_at_prepare"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	paths := strings.Join(p.Paths, ",")
	var parts []string
	switch kind {
	case "role_record_saved":
		parts = []string{"record saved"}
	case "role_turn_unfinished":
		parts = []string{"record.md unchanged"}
	default:
		refused := "record save refused"
		if p.RefusedAtPrepare {
			refused = "turn refused before it started"
		}
		parts = []string{refused + " (" + p.Reason + ")"}
	}
	if p.Role != "" {
		parts[0] = "role " + p.Role + ": " + parts[0]
	}
	if p.Commit != "" {
		parts = append(parts, "commit="+p.Commit)
	}
	if paths != "" {
		parts = append(parts, "paths="+paths)
	}
	if d := strings.Join(strings.Fields(p.Detail), " "); d != "" {
		parts = append(parts, "detail="+d)
	}
	return strings.Join(parts, " "), true
}

// roleMessageSummary words a role_message in one line: the sender, the
// kind, the recipient, the conversation and message ids, a request's
// ask and deadline, then the body, folded to single spaces.
func roleMessageSummary(payload []byte) string {
	var p struct {
		From         string `json:"from"`
		Role         string `json:"role"`
		Kind         string `json:"kind"`
		Conversation int64  `json:"conversation"`
		Message      int64  `json:"message"`
		ReplyTo      int64  `json:"reply_to"`
		Ask          string `json:"ask"`
		Deadline     string `json:"deadline"`
		StillOwed    string `json:"still_owed"`
		Text         string `json:"text"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return string(payload)
	}
	line := fmt.Sprintf("%s from %s to %s conversation=%d message=%d", p.Kind, p.From, p.Role, p.Conversation, p.Message)
	if p.ReplyTo != 0 {
		line += fmt.Sprintf(" reply_to=%d", p.ReplyTo)
	}
	if p.StillOwed != "" {
		line += " still owed: " + oneLineReason(p.StillOwed)
	}
	if p.Ask != "" {
		line += " ask=" + oneLineReason(p.Ask)
	}
	if p.Deadline != "" {
		line += " deadline=" + p.Deadline
	}
	return line + ": " + oneLineReason(p.Text)
}

// roleReplyFailedSummary is the one line of a role_reply_failed event:
// the role whose reply to a message could not be stored,
// the message, the turn and the error.
func roleReplyFailedSummary(kind string, payload []byte) (string, bool) {
	if kind != "role_reply_failed" {
		return "", false
	}
	var p struct {
		Role      string `json:"role"`
		ToMessage int64  `json:"to_message"`
		Job       int64  `json:"job"`
		Reason    string `json:"reason"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	line := "role " + p.Role + ": reply to message " + strconv.FormatInt(p.ToMessage, 10) + " not delivered"
	if p.Job != 0 {
		line += " job=" + strconv.FormatInt(p.Job, 10)
	}
	if r := strings.Join(strings.Fields(p.Reason), " "); r != "" {
		line += " error=" + r
	}
	return line, true
}

// roleDismissedSummary is the one line of a role_message_dismissed event:
// the message, its sender and recipient, that it was dismissed unanswered
// and by whom.
func roleDismissedSummary(kind string, payload []byte) (string, bool) {
	if kind != "role_message_dismissed" {
		return "", false
	}
	var p struct {
		Role    string `json:"role"`
		From    string `json:"from"`
		Message int64  `json:"message"`
		Kind    string `json:"kind"`
		By      string `json:"by"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	line := fmt.Sprintf("%s message=%d from %s to %s dismissed unanswered", p.Kind, p.Message, p.From, p.Role)
	if by := strings.Join(strings.Fields(p.By), " "); by != "" {
		line += " by=" + by
	}
	return line, true
}

// roleWithdrawnSummary is the one line of a role_request_withdrawn event:
// the request, its sender and recipient, that the sender
// withdrew it, the message that settled it when one was named, and why.
func roleWithdrawnSummary(kind string, payload []byte) (string, bool) {
	if kind != "role_request_withdrawn" {
		return "", false
	}
	var p struct {
		From       string `json:"from"`
		To         string `json:"to"`
		Message    int64  `json:"message"`
		Kind       string `json:"kind"`
		Reason     string `json:"reason"`
		AnsweredIn int64  `json:"answered_in"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	line := fmt.Sprintf("%s message=%d from %s to %s withdrawn", p.Kind, p.Message, p.From, p.To)
	if p.AnsweredIn != 0 {
		line += fmt.Sprintf(" answered_in=%d", p.AnsweredIn)
	}
	if r := strings.Join(strings.Fields(p.Reason), " "); r != "" {
		line += " reason=" + r
	}
	return line, true
}

// roleLimitSummary is the one line of a role's messaging limit event:
// a conversation past its cap, a request past its deadline.
func roleLimitSummary(kind string, payload []byte) (string, bool) {
	if kind != "role_conversation_capped" && kind != "role_request_overdue" {
		return "", false
	}
	var p struct {
		Role         string `json:"role"`
		From         string `json:"from"`
		Conversation int64  `json:"conversation"`
		Message      int64  `json:"message"`
		Count        int64  `json:"count"`
		Threshold    int64  `json:"threshold"`
		Ask          string `json:"ask"`
		Deadline     string `json:"deadline"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	if kind == "role_conversation_capped" {
		return fmt.Sprintf("role %s: conversation %d capped at %d messages (%d), last message %d from %s",
			p.Role, p.Conversation, p.Threshold, p.Count, p.Message, p.From), true
	}
	return fmt.Sprintf("role %s: request %d from %s overdue (deadline %s): %s",
		p.Role, p.Message, p.From, p.Deadline, strings.Join(strings.Fields(p.Ask), " ")), true
}
