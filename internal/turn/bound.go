package turn

import (
	"fmt"
	"time"
	"unicode/utf8"
)

// InboxBound is the most bytes of rendered inbox text — the event
// blocks, the waiting line and the user-message section together — that
// one turn's prompt carries, on every harness and on an attach (§4.2
// item 2).
const InboxBound = 48000

// InboxItem is one pending inbox row as its prompt renders it: an event
// line or one user message, with what names the read that shows it
// whole when the item alone is over the bound.
type InboxItem struct {
	EventID   int64
	CreatedAt string
	JobID     int64
	TaskID    int64
	Kind      string
	IsUser    bool
	Source    string
	Text      string
}

// InboxSelection is the bounded part of a pending inbox a turn carries,
// and the event ids it marks delivered. Waiting is the one line naming
// what did not fit, empty when the whole inbox fit.
type InboxSelection struct {
	Events   []string
	Messages []UserMessage
	EventIDs []int64
	Waiting  string
}

// SelectInbox bounds the rendered inbox text to InboxBound bytes. The
// user's messages claim the budget first, then the events, each oldest
// first; whole items that fit are carried, and only a first item larger
// than the bound is cut, naming the read that shows it whole. intro is
// the caller's user-message framing and neutralize its tag defuser, so
// the measurement is of the exact bytes the prompt will carry.
func SelectInbox(items []InboxItem, intro, checkTool string, neutralize func(string) string) InboxSelection {
	return SelectInboxLimit(items, InboxBound, intro, checkTool, neutralize)
}

// SelectInboxLimit is SelectInbox with an explicit byte bound, for
// boundary tests of the same rule.
func SelectInboxLimit(items []InboxItem, limit int, intro, checkTool string, neutralize func(string) string) InboxSelection {
	if len(items) == 0 {
		return InboxSelection{}
	}
	if neutralize == nil {
		neutralize = Neutralize
	}
	var msgs, evs []InboxItem
	for _, it := range items {
		if it.IsUser {
			msgs = append(msgs, it)
		} else {
			evs = append(evs, it)
		}
	}
	all := make([]InboxItem, 0, len(items))
	all = append(all, msgs...)
	all = append(all, evs...)

	mTaken, eTaken := 0, 0
	waiting := ""
	cutFirst := false
	if renderedLen(all, intro, neutralize) <= limit {
		mTaken, eTaken = len(msgs), len(evs)
	} else {
		used := 0
		for i, it := range all {
			cost := itemOverhead(it, mTaken, intro, neutralize) + len(neutralize(it.Text))
			line := WaitingLine(all[i+1:], checkTool)
			if used+cost+len(line) <= limit {
				used += cost
				if it.IsUser {
					mTaken++
				} else {
					eTaken++
				}
				waiting = line
				continue
			}
			if i == 0 {
				cutFirst = true
				waiting = line
			}
			break
		}
	}

	sel := InboxSelection{Waiting: waiting}
	for _, it := range msgs[:mTaken] {
		sel.Messages = append(sel.Messages, UserMessage{Source: it.Source, Text: it.Text})
		sel.EventIDs = append(sel.EventIDs, it.EventID)
	}
	for _, it := range evs[:eTaken] {
		sel.Events = append(sel.Events, it.Text)
		sel.EventIDs = append(sel.EventIDs, it.EventID)
	}
	if cutFirst {
		it := all[0]
		note := cutSuffix(it, checkTool)
		avail := limit - len(waiting) - len(note) - itemOverhead(it, 0, intro, neutralize)
		text := cutRunes(neutralize(it.Text), max(avail, 0)) + note
		if it.IsUser {
			sel.Messages = []UserMessage{{Source: it.Source, Text: text}}
		} else {
			sel.Events = []string{text}
		}
		sel.EventIDs = []int64{it.EventID}
	}
	return sel
}

// WaitingLine renders the one line naming how many events (and user
// messages) did not fit and from when the oldest waiting one is.
func WaitingLine(left []InboxItem, checkTool string) string {
	var evCount, msgCount int
	var oldest string
	for _, it := range left {
		if it.IsUser {
			msgCount++
		} else {
			if evCount == 0 {
				oldest = it.CreatedAt
			}
			evCount++
		}
	}
	if evCount == 0 && msgCount == 0 {
		return ""
	}
	verb := "wait"
	if evCount+msgCount == 1 {
		verb = "waits"
	}
	var what string
	switch {
	case evCount > 0 && msgCount > 0:
		what = fmt.Sprintf("%s and %s (oldest event from %s)", plural(msgCount, "user message"), plural(evCount, "event"), shortTime(oldest))
	case evCount > 0:
		what = fmt.Sprintf("%s %s (%s %s)", plural(evCount, "event"), verb, olderWord(evCount), shortTime(oldest))
	default:
		what = fmt.Sprintf("%s %s (%s %s)", plural(msgCount, "user message"), verb, olderWord(msgCount), shortTime(left[0].CreatedAt))
	}
	return fmt.Sprintf("\n%s; check %s before acting, because a later event may have settled an earlier one.\n", what, checkTool)
}

func olderWord(n int) string {
	if n == 1 {
		return "from"
	}
	return "oldest from"
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func shortTime(s string) string {
	if t, err := time.Parse("2006-01-02T15:04:05.000000000Z07:00", s); err == nil {
		return t.UTC().Format("2006-01-02 15:04 UTC")
	}
	return s
}

func sourceOf(it InboxItem) string {
	if it.Source == "" {
		return "the user"
	}
	return it.Source
}

func itemOverhead(it InboxItem, msgIndex int, intro string, neutralize func(string) string) int {
	if it.IsUser {
		n := len(fmt.Sprintf("%d. from %s:\n", msgIndex+1, Neutralize(oneLine(sourceOf(it))))) + 1
		if msgIndex > 0 {
			n++
		} else {
			n += len("\n") + len(intro) + len("\n<user-message>\n") + len("</user-message>\n")
		}
		return n
	}
	return len("\n<event>\n") + len("\n</event>\n")
}

func renderedLen(items []InboxItem, intro string, neutralize func(string) string) int {
	used, msgs := 0, 0
	for _, it := range items {
		used += itemOverhead(it, msgs, intro, neutralize) + len(neutralize(it.Text))
		if it.IsUser {
			msgs++
		}
	}
	return used
}

func cutSuffix(it InboxItem, checkTool string) string {
	read := "history"
	if checkTool == "status" && it.JobID > 0 {
		switch it.Kind {
		case "task_check_failed", "task_out_of_rounds", "task_land_check_failed", "land_env_failed":
			read = fmt.Sprintf("check_log(job=%d)", it.JobID)
		default:
			read = fmt.Sprintf("result_read(job=%d)", it.JobID)
		}
		if it.TaskID > 0 {
			read += fmt.Sprintf(" or history(task=%d)", it.TaskID)
		}
	} else if it.TaskID > 0 {
		read = fmt.Sprintf("history(task=%d)", it.TaskID)
	}
	return fmt.Sprintf("\n[cut to fit the %d-byte inbox bound; read it whole with %s]", InboxBound, read)
}

func cutRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
