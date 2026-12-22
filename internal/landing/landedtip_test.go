package landing

import (
	"context"
	"strings"
	"testing"
)

// TestLandedTip: the recorded tip a branch continues from is the newest
// landing on onto's history, not on the branch's, whose Brigada-Branch
// trailer names a head the branch descends from (§7.1); a branch that
// descends from none reads "".
func TestLandedTip(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	aTip := taskBranch(t, dir, "brigada/task-1", "main", "a\n", nil)
	// B continues A's branch; C is a branch of its own.
	git(t, dir, "checkout", "-q", "-b", "brigada/task-2", "brigada/task-1")
	write(t, dir, "b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task two")
	git(t, dir, "checkout", "-q", "main")
	taskBranch(t, dir, "brigada/task-3", "main", "", map[string]string{"c.txt": "c\n"})

	// A lands on main as a squash, then a landing whose trailer names a
	// head B never held.
	write(t, dir, "README.md", "a\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task one\n\nBrigada-Task: 1\nBrigada-Branch: brigada/task-1@"+aTip[:8])
	write(t, dir, "d.txt", "d\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task four\n\nBrigada-Task: 4\nBrigada-Branch: brigada/task-4@0123456789abcdef0123456789abcdef01234567")

	got, err := LandedTip(ctx, dir, "main", "brigada/task-2")
	if err != nil {
		t.Fatal(err)
	}
	if got != aTip {
		t.Errorf("LandedTip(main, task-2) = %q, want A's recorded tip %s", got, aTip)
	}
	if got, err := LandedTip(ctx, dir, "main", "brigada/task-3"); err != nil || got != "" {
		t.Errorf("LandedTip(main, task-3) = %q, %v; want none for a branch off no landed tip", got, err)
	}
}

// TestLandedInHistory: the landing of a dependency is found when its
// commit is on both the branch's and onto's history, naming the
// dependency's branch and a head the branch descends from (§7.1); a
// commit with the number alone, one naming another branch or a head off
// the branch, and a landing only the branch holds are not it.
func TestLandedInHistory(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	aTip := taskBranch(t, dir, "brigada/task-1", "main", "a\n", nil)
	git(t, dir, "checkout", "-q", "-b", "brigada/task-2", "brigada/task-1")
	write(t, dir, "b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task two")
	git(t, dir, "checkout", "-q", "main")
	otherTip := taskBranch(t, dir, "brigada/task-3", "main", "", map[string]string{"c.txt": "c\n"})
	git(t, dir, "checkout", "-q", "main")

	land := func(file, message string) string {
		content := message
		if file == "README.md" {
			content = "a\n" // what task one's branch holds, so the merge is clean
		}
		write(t, dir, file, content)
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", message)
		return strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	}
	landed := land("README.md", "task one\n\nBrigada-Task: 1\nBrigada-Branch: brigada/task-1@"+aTip)

	find := func(name string) string {
		t.Helper()
		got, err := LandedInHistory(ctx, dir, 1, name, "brigada/task-2", "main")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := find("brigada/task-1"); got != "" {
		t.Errorf("before the merge = %q, want none: the branch does not hold the landing", got)
	}
	git(t, dir, "checkout", "-q", "brigada/task-2")
	git(t, dir, "merge", "-q", "--no-ff", "-m", "merge main", "main")
	git(t, dir, "checkout", "-q", "main")
	land("later.txt", "a later landing")
	if got := find("brigada/task-1"); got != landed {
		t.Errorf("after the merge = %q, want the landing %s", got, landed)
	}
	if got := find("brigada/task-9"); got != "" {
		t.Errorf("another branch name = %q, want none", got)
	}

	// A rebuilt store reused number 1: the newest commit with it names
	// another branch and a head off task-2; the older one is still found.
	land("d.txt", "reused\n\nBrigada-Task: 1\nBrigada-Branch: brigada/task-1@"+otherTip)
	if got := find("brigada/task-1"); got != landed {
		t.Errorf("with a newer reuse of the number = %q, want %s", got, landed)
	}

	// A landing the branch holds through a ref of its own, never on main.
	git(t, dir, "checkout", "-q", "-b", "waiting", "main~2")
	own := land("w.txt", "task five\n\nBrigada-Task: 5\nBrigada-Branch: brigada/task-5@"+aTip)
	git(t, dir, "checkout", "-q", "brigada/task-2")
	git(t, dir, "merge", "-q", "--no-ff", "-m", "merge waiting", "waiting")
	git(t, dir, "checkout", "-q", "main")
	if got, err := LandedInHistory(ctx, dir, 5, "brigada/task-5", "brigada/task-2", "main"); err != nil || got != "" {
		t.Errorf("a landing off onto's history = %q, %v (commit %s); want none", got, err, own)
	}
}
