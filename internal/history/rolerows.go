package history

import (
	"encoding/json"
	"strconv"
	"strings"
)

// roleRowWhat is the short word of each role event kind in the bare view's
// what column, for the kinds the view shows.
var roleRowWhat = map[string]string{
	"role_added":               "added",
	"role_changed":             "changed",
	"role_removed":             "removed",
	"role_instruction_set":     "instructions",
	"role_user_message":        "user message",
	"role_message":             "message",
	"role_message_dismissed":   "dismissed",
	"role_request_withdrawn":   "withdrawn",
	"role_delivery_request":    "delivery request",
	"role_delivery_update":     "delivery update",
	"role_message_out_failed":  "send failed",
	"role_message_dropped":     "dropped",
	"role_budget_spent":        "budget spent",
	"role_limited":             "limited",
	"role_wake_stalled":        "stalled",
	"role_conversation_capped": "capped",
	"role_request_overdue":     "overdue",
	"role_reply_failed":        "reply failed",
	"role_record_saved":        "record saved",
	"role_turn_unfinished":     "unfinished",
	"role_record_refused":      "record refused",
	"role_session_rotated":     "session rotated",
	"role_attached":            "attached",
	"role_detached":            "detached",
	"role_issue_write_started": "issue write",
	"role_issue_written":       "issue written",
	"role_issue_write_failed":  "issue failed",

	"role_definition_unreadable": "definition",
}

// roleEventText is the one line of a role event of the bare and readable
// views, reusing the summaries of Render where a kind has one, and the
// handback text of a kind that carries one. It says false for any other
// kind. A message body, a dropped message's above all, is never in it
// beyond what roleMessageSummary shows.
func roleEventText(kind string, payload []byte) (line, handback string, ok bool) {
	if _, known := roleRowWhat[kind]; !known {
		return "", "", false
	}
	var p struct {
		Role       string `json:"role"`
		Path       string `json:"path"`
		Performer  string `json:"performer"`
		Harness    string `json:"harness"`
		Model      string `json:"model"`
		Job        int64  `json:"job"`
		Source     string `json:"source"`
		Message    int64  `json:"message"`
		Adapter    string `json:"adapter"`
		Identity   string `json:"identity"`
		To         string `json:"to"`
		Reason     string `json:"reason"`
		Budget     string `json:"budget"`
		Threshold  int64  `json:"threshold"`
		Count      int64  `json:"count"`
		Tokens     int64  `json:"tokens"`
		Handback   string `json:"handback"`
		Until      string `json:"until"`
		Gen        int64  `json:"gen"`
		Hold       int64  `json:"hold"`
		Status     string `json:"status"`
		From       string `json:"from"`
		Conv       int64  `json:"conversation"`
		Ask        string `json:"ask"`
		Deadline   string `json:"deadline"`
		Plan       int64  `json:"plan"`
		Title      string `json:"title"`
		Change     string `json:"change"`
		AcceptedBy string `json:"accepted_by"`
		PlanTasks  []struct {
			Commit string `json:"commit"`
		} `json:"plan_tasks"`
	}
	_ = json.Unmarshal(payload, &p)
	handback = p.Handback
	switch kind {
	case "role_instruction_set":
		if r := strings.Join(strings.Fields(p.Reason), " "); r != "" {
			return "role " + r, "", true
		}
	case "role_message":
		return roleMessageSummary(payload), "", true
	case "role_record_saved", "role_turn_unfinished", "role_record_refused":
		if l, ok := roleRecordSummary(kind, payload); ok {
			return l, handback, true
		}
	case "role_conversation_capped", "role_request_overdue":
		if l, ok := roleLimitSummary(kind, payload); ok {
			return l, handback, true
		}
	case "role_message_dismissed":
		if l, ok := roleDismissedSummary(kind, payload); ok {
			return l, "", true
		}
	case "role_request_withdrawn":
		if l, ok := roleWithdrawnSummary(kind, payload); ok {
			return l, "", true
		}
	case "role_reply_failed":
		if l, ok := roleReplyFailedSummary(kind, payload); ok {
			return l, "", true
		}
	case "role_issue_write_started", "role_issue_written", "role_issue_write_failed":
		if l, ok := roleIssueSummary(kind, payload); ok {
			return l, "", true
		}
	}
	var parts []string
	add := func(k, v string) {
		if v = strings.Join(strings.Fields(v), " "); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	num := func(k string, v int64) {
		if v != 0 {
			parts = append(parts, k+"="+strconv.FormatInt(v, 10))
		}
	}
	head := "role " + p.Role
	switch kind {
	case "role_added", "role_changed":
		add("performer", p.Performer)
		if p.Harness != "" || p.Model != "" {
			add("agent", p.Harness+"/"+p.Model)
		}
		add("path", p.Path)
	case "role_removed":
		num("job", p.Job)
	case "role_user_message":
		add("source", p.Source)
	case "role_message_out_failed":
		head = "message " + strconv.FormatInt(p.Message, 10)
		add("adapter", p.Adapter)
		add("reason", p.Reason)
	case "role_message_dropped":
		head = "adapter " + p.Adapter
		add("from", p.Identity)
		add("to", p.To)
		add("reason", p.Reason)
	case "role_delivery_request":
		// The request's ask and deadline, never its body.
		head = "request from " + p.From + " to the foreman"
		num("conversation", p.Conv)
		num("message", p.Message)
		add("ask", p.Ask)
		add("deadline", p.Deadline)
	case "role_delivery_update":
		num("request", p.Message)
		num("plan", p.Plan)
		change := p.Change
		if p.AcceptedBy != "" {
			change += " by the " + p.AcceptedBy
		}
		add("change", change)
		if len(p.PlanTasks) > 0 {
			var landed int64
			for _, t := range p.PlanTasks {
				if t.Commit != "" {
					landed++
				}
			}
			num("tasks", int64(len(p.PlanTasks)))
			parts = append(parts, "landed="+strconv.FormatInt(landed, 10))
		}
		add("title", p.Title)
	case "role_session_rotated":
		num("tokens", p.Tokens)
		num("limit", p.Threshold)
		num("gen", p.Gen)
	case "role_attached":
		num("hold", p.Hold)
		num("cancelled", p.Job)
	case "role_detached":
		num("hold", p.Hold)
		add("ended", p.Status)
	case "role_budget_spent":
		add("budget", p.Budget)
		num("limit", p.Threshold)
		num("tokens", p.Tokens)
		num("job", p.Job)
	case "role_limited":
		add("reason", p.Reason)
		if p.Harness != "" || p.Model != "" {
			add("agent", p.Harness+"/"+p.Model)
		}
		num("job", p.Job)
		add("until", p.Until)
	case "role_wake_stalled":
		num("failures", p.Count)
		if p.Harness != "" || p.Model != "" {
			add("agent", p.Harness+"/"+p.Model)
		}
		num("job", p.Job)
		add("reason", p.Reason)
	case "role_definition_unreadable":
		add("path", p.Path)
		add("reason", p.Reason)
	}
	// The budget, limit, stall and definition stops carry their handback;
	// no other kind that reaches here has one.
	return strings.Join(append([]string{head}, parts...), " "), handback, true
}
