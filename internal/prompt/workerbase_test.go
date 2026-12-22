package prompt

import (
	"strings"
	"testing"
)

func TestWithWorkerBase(t *testing.T) {
	got := WithWorkerBase("the prompt\n", "brigada/landed", "abc123", "/state/worktrees/task-1-author-s0")
	want := "the prompt\n\nBase note: your worktree was built on \"brigada/landed\" at commit abc123. If your task is a wait_landed verification task, name in your result summary the head commit you verified. This job's directory is \"/state/worktrees/task-1-author-s0\". Do the work there: changes to the project's files in any other directory are not published, also if this session worked in another directory before.\n"
	if got != want {
		t.Errorf("WithWorkerBase = %q, want %q", got, want)
	}
}

func TestWithWorkerBaseAnswerEdits(t *testing.T) {
	for _, tc := range []struct {
		state WorkerEdits
		want  string
	}{
		{WorkerEditsPresent, "Your earlier edits are in the worktree, committed on top of the start."},
		{WorkerEditsMissing, "Your earlier edits are gone because the branch that held them is missing on the remote."},
		{WorkerEditsMoved, "their salvage branch does not contain its current head"},
		{WorkerEditsMergeAborted, "its conflict resolutions are gone and no merge is in progress"},
	} {
		got := WithWorkerBase("prompt", "seed", "abc", "/work", tc.state)
		if !strings.Contains(got, tc.want) {
			t.Errorf("state %v prompt = %q, want it to contain %q", tc.state, got, tc.want)
		}
	}
}

func TestComposeAnswerPromptSalvageFailed(t *testing.T) {
	got := ComposeAnswerPrompt("spec", "", "continue", WithAnswerSalvageFailed())
	if !strings.Contains(got, "Your newest edits could not be saved and are gone.") || strings.Contains(got, "The earlier work this answer starts from is still there.") {
		t.Errorf("save-failed answer prompt = %q", got)
	}
}
