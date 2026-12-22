package history

import (
	"encoding/json"
	"strconv"
	"strings"
)

// roleIssueSummary is the one line of a role's issue-write event:
// the role, the tool, the issue and the turn, then the
// comment's or new issue's URL, the state set and the labels changed on
// role_issue_written, the labels left and the scrubbed reason on
// role_issue_write_failed. A started event the history query marked
// outcome_not_recorded says so, and a written event whose later part got
// no answer names that part as of unknown outcome. The machine key the
// write used and its forge user end the line, after every other word, so
// an event recorded before they existed reads as it did. Never a body:
// the events carry none.
func roleIssueSummary(kind string, payload []byte) (string, bool) {
	var verb string
	switch kind {
	case "role_issue_write_started":
		verb = "started"
	case "role_issue_written":
		verb = "written"
	case "role_issue_write_failed":
		verb = "failed"
	default:
		return "", false
	}
	var p struct {
		Role             string   `json:"role"`
		Tool             string   `json:"tool"`
		Issue            int64    `json:"issue"`
		Job              int64    `json:"job"`
		URL              string   `json:"url"`
		Status           string   `json:"status"`
		Reason           string   `json:"reason"`
		LabelsAdded      []string `json:"labels_added"`
		LabelsRemoved    []string `json:"labels_removed"`
		LabelsNotAdded   []string `json:"labels_not_added"`
		LabelsNotRemoved []string `json:"labels_not_removed"`
		NotRecorded      bool     `json:"outcome_not_recorded"`
		Unknown          bool     `json:"outcome_unknown"`
		StateUnknown     string   `json:"state_unknown"`
		WriteKey         string   `json:"write_key"`
		ForgeUser        string   `json:"forge_user"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", false
	}
	head := "role " + p.Role + ": " + p.Tool
	if p.Issue != 0 {
		head += " on issue " + strconv.FormatInt(p.Issue, 10)
	}
	head += " " + verb
	if p.NotRecorded {
		head += ", outcome not recorded"
	}
	if p.Unknown {
		head += ", the rest of unknown outcome"
	}
	parts := []string{head}
	add := func(k, v string) {
		if v = strings.Join(strings.Fields(v), " "); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	if p.Job != 0 {
		parts = append(parts, "turn="+strconv.FormatInt(p.Job, 10))
	}
	add("url", p.URL)
	add("state", p.Status)
	add("added", strings.Join(p.LabelsAdded, ","))
	add("removed", strings.Join(p.LabelsRemoved, ","))
	notAdded, notRemoved := "not_added", "not_removed"
	if p.Unknown {
		notAdded, notRemoved = "unknown_added", "unknown_removed"
	}
	add(notAdded, strings.Join(p.LabelsNotAdded, ","))
	add(notRemoved, strings.Join(p.LabelsNotRemoved, ","))
	add("unknown_state", p.StateUnknown)
	add("reason", p.Reason)
	add("write_key", p.WriteKey)
	add("forge_user", p.ForgeUser)
	return strings.Join(parts, " "), true
}
