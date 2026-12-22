package landing

import (
	"strings"
	"testing"
)

// commitLineTask is a task whose worker wrote a commit message, for the
// required-line cut tests (§7.1).
func commitLineTask(body string, lines []string) Task {
	tk := issueTask()
	tk.CommitMessage = "feat: x\n\n" + body
	tk.CommitLines = lines
	return tk
}

// TestMessageKeepsRequiredLinePastCut: a required line the worker wrote
// past the summary cut is kept whole in the written body, and
// MissingLines finds it.
func TestMessageKeepsRequiredLinePastCut(t *testing.T) {
	const line = "Refs org/private#6"
	tk := commitLineTask(strings.Repeat("x", SummaryBytes)+"\n"+line, []string{line})
	msg, _ := Message(tk)
	if !strings.Contains(msg, "\n    "+line+"\n") {
		t.Errorf("the required line past the cut must stand whole in the body:\n%s", msg)
	}
	if !strings.Contains(msg, TruncatedMark) {
		t.Errorf("the rest of the body is still cut:\n%s", msg)
	}
	if missing := MissingLines(tk.CommitMessage, tk.CommitLines); missing != nil {
		t.Errorf("MissingLines = %v, want none", missing)
	}
}

// TestMessageKeepsRequiredLinesInBodyOrder: two or three required lines
// past the cut are kept whole, in the order the body had them.
func TestMessageKeepsRequiredLinesInBodyOrder(t *testing.T) {
	lines := []string{"Refs org/a#1", "Refs org/b#2", "Refs org/c#3"}
	tk := commitLineTask(strings.Repeat("x", SummaryBytes)+"\n"+strings.Join(lines, "\n"), lines)
	msg, _ := Message(tk)
	prev := -1
	for _, l := range lines {
		i := strings.Index(msg, "\n    "+l+"\n")
		if i < 0 {
			t.Fatalf("the required line %q must stand whole in the body:\n%s", l, msg)
		}
		if i <= prev {
			t.Errorf("the required lines must keep the body's order:\n%s", msg)
		}
		prev = i
	}
	if missing := MissingLines(tk.CommitMessage, tk.CommitLines); missing != nil {
		t.Errorf("MissingLines = %v, want none", missing)
	}
}

// TestMessageKeepsMidBodyRequiredLinePastCut: a required line standing
// mid-body, past the cut, is kept whole.
func TestMessageKeepsMidBodyRequiredLinePastCut(t *testing.T) {
	const line = "Refs org/mid#7"
	body := strings.Repeat("x", SummaryBytes) + "\n" + line + "\n" + strings.Repeat("y", 500)
	tk := commitLineTask(body, []string{line})
	msg, _ := Message(tk)
	if !strings.Contains(msg, "\n    "+line+"\n") {
		t.Errorf("the mid-body required line past the cut must stand whole:\n%s", msg)
	}
	if missing := MissingLines(tk.CommitMessage, tk.CommitLines); missing != nil {
		t.Errorf("MissingLines = %v, want none", missing)
	}
}

// TestMessageExactSummaryBytesUnchanged: a body of exactly SummaryBytes
// bytes is written byte for byte, with no cut mark.
func TestMessageExactSummaryBytesUnchanged(t *testing.T) {
	body := strings.Repeat("x", SummaryBytes)
	tk := commitLineTask(body, []string{"Refs org/absent#1"})
	msg, _ := Message(tk)
	if strings.Contains(msg, TruncatedMark) {
		t.Errorf("a body within the budget must not be cut:\n%s", msg)
	}
	if !strings.Contains(msg, indent(body)) {
		t.Errorf("the body must be written byte for byte:\n%s", msg)
	}
	if strings.Contains(msg, "Refs org/absent#1") {
		t.Errorf("a required line the body lacks is never added:\n%s", msg)
	}
}

// TestMessageNoRequiredLinesTruncatesAsBefore: with no required lines a
// body over the budget is cut byte for byte as before, same cut and mark.
func TestMessageNoRequiredLinesTruncatesAsBefore(t *testing.T) {
	body := strings.Repeat("x", SummaryBytes+500)
	tk := commitLineTask(body, nil)
	msg, _ := Message(tk)
	if want := indent(truncate(body, SummaryBytes)); !strings.Contains(msg, want) {
		t.Errorf("the cut must be byte for byte the old one:\nwant %q\n%s", want, msg)
	}
}

// TestMessageShrinkKeepsRequiredIssueTrailerLines: the 4096 shrink with a
// long summary keeps the required lines, the issue lines and the trailers.
func TestMessageShrinkKeepsRequiredIssueTrailerLines(t *testing.T) {
	const line = "Refs org/shrink#9"
	tk := issueTask()
	tk.CommitMessage = strings.Repeat("s", 2500) + "\n\n" + strings.Repeat("x", 3000) + "\n" + line
	tk.CommitLines = []string{line}
	msg, _ := Message(tk)
	if len(msg) > MessageBytes {
		t.Errorf("message is %d bytes, over %d", len(msg), MessageBytes)
	}
	for _, want := range []string{"    " + line, "Closes #12", "Closes #3", "Refs #9", "Refs #5", "Brigada-Task: 7", "Co-Authored-By:"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the shrink must keep %q:\n%s", want, msg)
		}
	}
	if missing := MissingLines(tk.CommitMessage, tk.CommitLines); missing != nil {
		t.Errorf("MissingLines = %v, want none", missing)
	}
}
