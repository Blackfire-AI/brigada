package landing

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Bounds of the commit message (§7.1).
const (
	SpecBytes     = 600
	SummaryBytes  = 2000
	MessageBytes  = 4096
	TruncatedMark = " [truncated]"
)

// Addresses is the family-to-address table of the Co-Authored-By
// trailer (§7.1, open in §16 item 10): the five shipped families, each
// with the vendor's conventional noreply address. A family outside
// them gets the model name alone, and is reported.
var Addresses = map[string]string{
	"anthropic": "noreply@anthropic.com",
	"openai":    "noreply@openai.com",
	"moonshot":  "noreply@moonshot.cn",
	"deepseek":  "noreply@deepseek.com",
	"zhipu":     "noreply@zhipuai.com",
}

// Task is the plain data a squash commit message is built from (§7.1),
// read through the API by the caller; never the branch's own commit
// messages.
type Task struct {
	ID      int64
	Title   string
	Branch  string // the result branch's name
	Head    string // the result branch's fetched head sha
	Spec    string
	Summary string // the worker's summary, which is data, never executed
	// CommitMessage is the worker's own commit message (§5.4): subject
	// and body in the repo's style, data only. Present (not blank), it
	// is the message's subject and body in place of the fields below;
	// the trailers stay land's own either way.
	CommitMessage string
	Family        string
	Model         string
	// Closes and Refs are the task's issue numbers (§6.1), written as
	// "Closes #n" and "Refs #n" lines after the body, before the
	// trailers, in order (§7.1).
	Closes []int
	Refs   []int
	// CommitLines are the lines the task requires (§6.1). Each that
	// stands as a whole line of the worker's body is kept whole through
	// the body's cut (§7.1); one the body lacks is never added.
	CommitLines []string
}

// Message builds the squash commit message (§7.1): subject, indented
// spec summary and worker summary, then the trailers. The worker's own
// commit_message (§5.4), when the task carries one, takes the subject
// and body's place — the subject its first line, the body indented like
// the spec and summary parts, so no line of it can read as a trailer —
// and the message otherwise keeps this shape. The second result names a
// known family whose address brigada lacks; empty when none.
//
// The spec and worker summary parts are built only for a task with no
// usable commit_message, which no landing reaches: the engine parks such
// a task and `brigada land` refuses it (§7.1).
func Message(t Task) (string, string) {
	subject := Subject(t.Title, t.ID)
	workerSubject, workerBody := splitCommitMessage(t.CommitMessage)
	var trailers []string
	trailers = append(trailers,
		fmt.Sprintf("Brigada-Task: %d", t.ID),
		fmt.Sprintf("Brigada-Branch: %s@%s", cleanLine(t.Branch), t.Head))
	noAddr := ""
	switch {
	case t.Family == "":
		trailers = append(trailers, "Brigada-Author: unknown")
	default:
		name := cleanLine(t.Model)
		if name == "" {
			name = cleanLine(t.Family)
		}
		if addr, ok := Addresses[t.Family]; ok {
			trailers = append(trailers, fmt.Sprintf("Co-Authored-By: %s <%s>", name, addr))
		} else {
			trailers = append(trailers, "Co-Authored-By: "+name)
			noAddr = name
		}
	}
	var issues []string
	for _, n := range t.Closes {
		issues = append(issues, fmt.Sprintf("Closes #%d", n))
	}
	for _, n := range t.Refs {
		issues = append(issues, fmt.Sprintf("Refs #%d", n))
	}
	tr := strings.Join(trailers, "\n")
	if len(issues) > 0 {
		tr = strings.Join(issues, "\n") + "\n\n" + tr
	}
	spec := sanitize(firstParagraph(t.Spec))
	summary := sanitize(t.Summary)
	// The required lines the worker's body carries whole are never cut:
	// they stay through the summary bound and the 4096 shrink, and even
	// when the rest of the body goes (§7.1).
	keptLines := commitLinesIn(workerBody, t.CommitLines)
	// build writes the message with each body part cut to bodyMax; a
	// bodyMax of zero leaves the summary (or the worker's body) out, and
	// one below zero the spec too. The required lines stay either way.
	build := func(bodyMax int) string {
		var b strings.Builder
		if workerSubject != "" {
			b.WriteString(workerSubject + "\n")
			if workerBody != "" && bodyMax > 0 {
				b.WriteString("\n" + indent(truncateKeeping(workerBody, bodyMax, t.CommitLines)) + "\n")
			} else if len(keptLines) > 0 {
				b.WriteString("\n" + indent(strings.Join(keptLines, "\n")) + "\n")
			}
		} else {
			b.WriteString(subject + "\n")
			if spec != "" && bodyMax >= 0 {
				b.WriteString("\nSpec:\n" + indent(truncate(spec, SpecBytes)) + "\n")
			}
			if summary != "" && bodyMax > 0 {
				b.WriteString("\nWorker summary:\n" + indent(truncate(summary, bodyMax)) + "\n")
			}
		}
		b.WriteString("\n" + tr + "\n")
		return b.String()
	}
	max := SummaryBytes
	msg := build(max)
	for len(msg) > MessageBytes && max > 64 {
		max -= len(msg) - MessageBytes + 16
		if max < 64 {
			max = 64
		}
		msg = build(max)
	}
	if len(msg) > MessageBytes {
		// The subject, the issue lines and the trailers are never cut:
		// the summary goes first, then the spec, and the message may
		// pass the bound.
		if msg = build(0); len(msg) > MessageBytes {
			msg = build(-1)
		}
	}
	return msg, noAddr
}

// HasSubject reports whether a commit_message (§5.4) is usable: its
// first line says something.
func HasSubject(msg string) bool {
	subject, _ := splitCommitMessage(msg)
	return subject != ""
}

// MissingLines returns the required lines (§6.1) that are no whole line
// of msg's body as Message writes it: after the subject, sanitized, the
// whole body searched, so a line the worker wrote whole anywhere in the
// body is present, even past the summary cut Message keeps it through.
// Space around a line is not compared. None when every line is there.
func MissingLines(msg string, required []string) []string {
	if len(required) == 0 {
		return nil
	}
	_, body := splitCommitMessage(msg)
	have := map[string]bool{}
	for _, l := range strings.Split(body, "\n") {
		have[strings.TrimSpace(l)] = true
	}
	var missing []string
	for _, l := range required {
		if !have[strings.TrimSpace(sanitize(l))] {
			missing = append(missing, l)
		}
	}
	return missing
}

// splitCommitMessage splits the worker's commit message (§5.4) into its
// subject and body: the first line, kept whole, and the
// rest, sanitized like the summary. A message that is blank, or whose
// first line says nothing, counts as absent.
func splitCommitMessage(msg string) (subject, body string) {
	msg = strings.ReplaceAll(msg, "\r\n", "\n")
	if i := strings.Index(msg, "\n"); i >= 0 {
		subject, body = msg[:i], msg[i+1:]
	} else {
		subject = msg
	}
	subject = cleanLine(subject)
	if subject == "" {
		return "", ""
	}
	return subject, sanitize(body)
}

// Subject is the task title on one line, never cut or ellipsized.
func Subject(title string, id int64) string {
	s := cleanLine(title)
	if s == "" {
		s = fmt.Sprintf("task %d", id)
	}
	return s
}

// cleanLine folds text to one line with no control characters.
func cleanLine(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// sanitize strips control characters other than newline and tab
// (NUL and CR included).
func sanitize(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
}

// firstParagraph is the text up to the first blank line.
func firstParagraph(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n\n"); i >= 0 {
		s = s[:i]
	}
	return s
}

// indent indents every line four spaces, so none can read as a
// trailer or a # comment.
func indent(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "    " + l
	}
	return strings.Join(lines, "\n")
}

// truncate cuts s to at most max bytes at a character boundary,
// marking the cut.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - len(TruncatedMark)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + TruncatedMark
}

// commitLinesIn returns the whole lines of body that the task requires,
// in body order, compared trimmed as MissingLines compares them.
func commitLinesIn(body string, required []string) []string {
	if len(required) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, l := range required {
		want[strings.TrimSpace(sanitize(l))] = true
	}
	var out []string
	for _, l := range strings.Split(body, "\n") {
		if want[strings.TrimSpace(l)] {
			out = append(out, l)
		}
	}
	return out
}

// truncateKeeping cuts s to at most max bytes like truncate, but every
// whole line of s the task requires is kept whole at its place, in body
// order; the cut applies to the rest. With no required line present it
// is truncate itself.
func truncateKeeping(s string, max int, keep []string) string {
	if len(s) <= max {
		return s
	}
	want := map[string]bool{}
	for _, l := range keep {
		want[strings.TrimSpace(sanitize(l))] = true
	}
	lines := strings.Split(s, "\n")
	keptBytes := 0
	for _, l := range lines {
		if want[strings.TrimSpace(l)] {
			keptBytes += len(l) + 1
		}
	}
	if keptBytes == 0 {
		return truncate(s, max)
	}
	budget := max - keptBytes - len(TruncatedMark)
	if budget < 0 {
		budget = 0
	}
	var out []string
	cut := false
	for _, l := range lines {
		if want[strings.TrimSpace(l)] {
			out = append(out, l)
			continue
		}
		if cut {
			continue
		}
		if len(l)+1 <= budget {
			out = append(out, l)
			budget -= len(l) + 1
			continue
		}
		n := budget - 1
		if n < 0 {
			n = 0
		}
		if n > len(l) {
			n = len(l)
		}
		for n > 0 && n < len(l) && !utf8.RuneStart(l[n]) {
			n--
		}
		out = append(out, l[:n]+TruncatedMark)
		cut = true
	}
	return strings.Join(out, "\n")
}

// IssueNumbers converts a task's issue numbers (§6.1), as the API
// carries them, to the lists of Task.
func IssueNumbers(in []int64) []int {
	var out []int
	for _, n := range in {
		out = append(out, int(n))
	}
	return out
}
