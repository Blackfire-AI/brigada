// Package turn composes a session turn's prompt (§4.2 item 2, §1.4):
// a caller's fixed, versioned template, then the verbatim data the
// turn reads — a digest, events, the user's messages — each wrapped in
// its own data delimiters with the delimiter tags inside it defused.
// The framing is the caller's; the discipline is the same for every
// caller, so what reaches a session as data can never pose as
// instructions about how to run.
package turn

import (
	"fmt"
	"regexp"
	"strings"
)

// Template is a caller's fixed turn text (§4.2 item 2): the part every
// turn's prompt opens with and the framing of each section after it.
// A change to any field is a change to the caller's versioned template.
type Template struct {
	// Text opens every turn's prompt: why the session woke and where
	// the verbatim data begins and ends.
	Text string
	// NoEvents is the whole event section of a turn with no events and
	// no user messages.
	NoEvents string
	// DigestIntro frames the digest a fresh session starts from (§4.2).
	DigestIntro string
	// UserMessagesIntro frames the user's messages (§4.2 item 3).
	UserMessagesIntro string
}

// UserMessage is one user message as a session reads it (§4.2 item 3):
// the label of the client token that sent it, and the words.
type UserMessage struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// delimiterTags are the tags brigada's prompts wrap verbatim data in
// (§1.4); Neutralize defuses them inside the data, so no data can close
// its own section and open another — an event posing as the user's
// words above all.
// Any spelling counts — upper or mixed case, inner spaces — since a
// model reads tags loosely.
var delimiterTags = regexp.MustCompile(`(?i)<\s*(/?)\s*(event|user-message|digest|worker-instructions|reviewer-instructions|foreman-instructions|plan-review-instructions|worker-default|reviewer-default|foreman-default|plan-review-default|skill|task-spec|diff|check-log)(\s+[^\s<>][^<>]*?)?\s*>`)

// Neutralize defuses the delimiter tags inside verbatim data (§1.4).
func Neutralize(data string) string {
	return delimiterTags.ReplaceAllString(data, "&lt;$1$2$3&gt;")
}

// EventBlocks renders events the way every turn's prompt carries them
// (§4.2): each in its own data delimiters, verbatim, one blank line
// between blocks.
func EventBlocks(events []string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("\n<event>\n")
		b.WriteString(Neutralize(ev))
		b.WriteString("\n</event>\n")
	}
	return b.String()
}

// UserMessageBlocks renders the user's messages (§4.2 item 3): the
// intro, then exactly one <user-message> section holding them as an
// ordered list, each naming the token label it came from, the words
// verbatim with the delimiter tags defused. Empty when there are none.
func UserMessageBlocks(intro string, messages []UserMessage) string {
	if len(messages) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(intro)
	b.WriteString("\n<user-message>\n")
	for i, m := range messages {
		if i > 0 {
			b.WriteString("\n")
		}
		source := m.Source
		if source == "" {
			source = "the user"
		}
		fmt.Fprintf(&b, "%d. from %s:\n%s\n", i+1, Neutralize(oneLine(source)), Neutralize(m.Text))
	}
	b.WriteString("</user-message>\n")
	return b.String()
}

// oneLine keeps a label on one line.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// DigestBlock renders an engine-written digest after its intro, in its
// data delimiters (§4.2, §1.4); empty for an empty digest.
func DigestBlock(intro, digest string) string {
	if digest == "" {
		return ""
	}
	return "\n" + intro + "\n<digest>\n" + Neutralize(strings.TrimRight(digest, "\n")) + "\n</digest>\n"
}

// Compose builds a turn's prompt (§4.2 item 2): the template's text,
// the digest when there is one, then the events and the user's
// messages after them — or, with neither, the template's no-events
// line. A turn with messages and no events is no idle turn: the
// messages are what it is for.
func Compose(t Template, digest string, events []string, messages []UserMessage) string {
	return ComposeWaiting(t, digest, events, messages, "")
}

// ComposeWaiting is Compose with the engine's one waiting-inbox line
// (§4.2 item 2) after the event blocks and before the user's messages.
// An empty waiting line composes exactly what Compose does.
func ComposeWaiting(t Template, digest string, events []string, messages []UserMessage, waiting string) string {
	var b strings.Builder
	b.WriteString(t.Text)
	b.WriteString(DigestBlock(t.DigestIntro, digest))
	if len(events) == 0 && len(messages) == 0 {
		b.WriteString("\n")
		b.WriteString(t.NoEvents)
		return b.String()
	}
	b.WriteString(EventBlocks(events))
	b.WriteString(waiting)
	b.WriteString(UserMessageBlocks(t.UserMessagesIntro, messages))
	return b.String()
}
