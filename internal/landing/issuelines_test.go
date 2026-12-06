package landing

import (
	"strings"
	"testing"
)

func issueTask() Task {
	return Task{ID: 7, Title: "do it", Branch: "b", Head: "abc", Spec: "the spec", Summary: "the summary",
		Family: "anthropic", Model: "m", Closes: []int{12, 3}, Refs: []int{9, 5}}
}

func TestMessageIssueLinesOrderAndPlacement(t *testing.T) {
	msg, _ := Message(issueTask())
	want := "    the summary\n\nCloses #12\nCloses #3\nRefs #9\nRefs #5\n\nBrigada-Task: 7\n"
	if !strings.Contains(msg, want) {
		t.Errorf("issue lines misplaced or misordered:\n%s", msg)
	}
	for _, l := range strings.Split(msg, "\n") {
		if strings.Contains(l, "#") && strings.HasPrefix(l, " ") {
			t.Errorf("issue line indented: %q", l)
		}
	}
}

func TestMessageIssueLinesAfterWorkerBody(t *testing.T) {
	tk := issueTask()
	tk.CommitMessage = "feat: x\n\nthe body"
	msg, _ := Message(tk)
	if want := "    the body\n\nCloses #12\nCloses #3\nRefs #9\nRefs #5\n\nBrigada-Task: 7\n"; !strings.Contains(msg, want) {
		t.Errorf("issue lines must follow the worker's body:\n%s", msg)
	}
	tk.CommitMessage = "feat: x"
	msg, _ = Message(tk)
	if want := "feat: x\n\nCloses #12\n"; !strings.HasPrefix(msg, want) {
		t.Errorf("issue lines after a subject-only message:\n%s", msg)
	}
}

func TestMessageNoIssueLinesWhenEmpty(t *testing.T) {
	tk := issueTask()
	tk.Closes, tk.Refs = nil, []int{}
	msg, _ := Message(tk)
	if strings.Contains(msg, "Closes #") || strings.Contains(msg, "Refs #") {
		t.Errorf("no lines expected:\n%s", msg)
	}
	tk.Closes, tk.Refs = nil, []int{4}
	msg, _ = Message(tk)
	if strings.Contains(msg, "Closes #") || !strings.Contains(msg, "\nRefs #4\n") {
		t.Errorf("refs alone:\n%s", msg)
	}
}

func TestMessageIssueLinesBodyCutFirst(t *testing.T) {
	tk := issueTask()
	tk.Summary = strings.Repeat("x", 5000)
	msg, _ := Message(tk)
	if len(msg) > MessageBytes {
		t.Errorf("message is %d bytes, over %d", len(msg), MessageBytes)
	}
	for _, want := range []string{"Closes #12\nCloses #3\nRefs #9\nRefs #5\n", "Brigada-Task: 7", "[truncated]", "do it\n"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
}

func TestMessageIssueLinesOverBoundKeepsEverything(t *testing.T) {
	tk := issueTask()
	tk.Title = strings.Repeat("t", 4200)
	tk.Summary = "the summary"
	msg, _ := Message(tk)
	for _, want := range []string{tk.Title + "\n", "Closes #12\n", "Refs #5\n", "Brigada-Task: 7", "Co-Authored-By:"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q", want)
		}
	}
	if strings.Contains(msg, "the summary") || strings.Contains(msg, "Spec:") {
		t.Errorf("the body must go whole before anything else is cut:\n%.200s", msg)
	}
}
