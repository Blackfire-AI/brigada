package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A stacked task whose dependency has landed and whose conflict round
// merged the land target into its branch (§7.1 "The diff's base"): the
// dependency's landing is in the branch's own history, and the squash's
// diff starts at the commit it lands on, whose merge-base with the branch
// is the target commit the merge took in. The tests build that shape on a
// local remote with no engine.

// commitOnMain pushes one commit on the remote's main as another
// engineer's landing would: files written, del removed.
func commitOnMain(t *testing.T, remote string, files map[string]string, del ...string) string {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(scratch, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range del {
		if err := os.Remove(filepath.Join(scratch, name)); err != nil {
			t.Fatal(err)
		}
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "another landing")
	git(t, scratch, "push", "-q", "origin", "main")
	return remoteBranchCommit(t, remote, "main")
}

// landTrailered lands a squash of task id on main whose Brigada-Branch
// trailer is trailer ("branch@head"), keeping the task's branch on the
// remote unless prune is set.
func landTrailered(t *testing.T, remote string, id int64, trailer string, files map[string]string, prune bool, branch string) {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(scratch, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=land", "-c", "user.email=land@brigada.invalid", "commit", "-qm",
		fmt.Sprintf("task %d\n\nBrigada-Task: %d\nBrigada-Branch: %s", id, id, trailer))
	args := []string{"push", "-q", "origin", "main"}
	if prune {
		args = append(args, ":refs/heads/"+branch)
	}
	git(t, scratch, args...)
}

// mergeMainInto merges the remote's main into m's branch with a real
// two-parent merge, pushes it and moves the member's approved head.
func mergeMainInto(t *testing.T, remote string, m *engine.LandMember) {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", m.Branch, remote, scratch)
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "merge", "-q", "--no-ff", "-m", "merge main", "origin/main")
	if parents := strings.Fields(git(t, scratch, "rev-list", "--parents", "-n1", "HEAD")); len(parents) != 3 {
		t.Fatalf("the conflict round's merge has %d parents, want 2", len(parents)-1)
	}
	git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+m.Branch)
	m.ApprovedHead = strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
}

type mergedShape struct {
	later   string // "elsewhere" (it rewrites the merged line 8 and adds a file), "revert" or "conflict"
	prune   bool   // the dependency's branch is gone from the remote
	trailer func(a engine.LandMember) string
}

// mergedScenario builds the shape: task 1 rewrites line 2 and lands as a
// squash; another landing moves line 8 and adds gone.txt; task 2, stacked
// on task 1's branch, merges main; then the last landing moves main on.
// It lands task 2 and returns its settled outcome, main's head before it
// and the bare repository's path.
func mergedScenario(t *testing.T, s mergedShape) (out landMemberJSON, before, bare string) {
	t.Helper()
	remote := newRemote(t)
	pushToMain(t, remote, "shared.txt", lines(nil))
	aFiles := map[string]string{"shared.txt": lines(map[int]string{2: "task one"})}
	a := batchMember(t, remote, 1, "main", nil, aFiles)
	bFiles := map[string]string{"b.txt": "b\n"}
	if s.later != "revert" {
		bFiles = map[string]string{"shared.txt": lines(map[int]string{2: "task one", 4: "task two"})}
	}
	b := batchMember(t, remote, 2, a.Branch, []int64{1}, bFiles)
	trailer := a.Branch + "@" + a.ApprovedHead
	if s.trailer != nil {
		trailer = s.trailer(a)
	}
	landTrailered(t, remote, 1, trailer, aFiles, s.prune, a.Branch)
	commitOnMain(t, remote, map[string]string{
		"shared.txt": lines(map[int]string{2: "task one", 8: "m1 eight"}),
		"gone.txt":   "gone\n",
	})
	mergeMainInto(t, remote, &b)
	switch s.later {
	case "elsewhere":
		before = commitOnMain(t, remote, map[string]string{
			"shared.txt": lines(map[int]string{2: "task one", 8: "m2 eight"}),
			"other.txt":  "another task landed\n",
		})
	case "revert":
		before = commitOnMain(t, remote, map[string]string{"shared.txt": lines(map[int]string{2: "task one"})}, "gone.txt")
	case "conflict":
		before = commitOnMain(t, remote, map[string]string{"shared.txt": lines(map[int]string{2: "task one", 4: "later four", 8: "m1 eight"})})
	}
	r, dir := batchRun(t, remote, engine.GateAuto, "", b)
	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the landing stopped: %s", errMsg)
	}
	return settled[2], before, strings.TrimPrefix(remote, "file://")
}

// TestLandMergedBranchLandsItsOwnChangeAlone: the dependency has landed,
// the branch merged the target, and another task landed since. The patch
// starts at the commit the squash lands on, so the task lands with no
// conflict and its squash holds its own line alone — with the dependency's
// branch on the remote and with it pruned.
func TestLandMergedBranchLandsItsOwnChangeAlone(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("pruned=%v", prune), func(t *testing.T) {
			out, before, bare := mergedScenario(t, mergedShape{later: "elsewhere", prune: prune})
			if out.Outcome != landMemberLanded {
				t.Fatalf("outcome = %s (conflict in %v), want landed", out.Outcome, out.Record)
			}
			commit := out.Record.Commit
			if got := parentOf(t, "file://"+bare, commit); got != before {
				t.Errorf("the squash sits on %s, want %s", got, before)
			}
			diff := git(t, "", "--git-dir", bare, "diff", "-U0", before, commit)
			if !strings.Contains(diff, "-line 4\n+task two\n") || strings.Count(diff, "\n+") != 2 || strings.Count(diff, "\n-") != 2 {
				t.Errorf("the squash = %s, want line 4 rewritten alone", diff)
			}
		})
	}
}

// TestLandMergedBranchKeepsALaterRemoval: the landing after the merge
// deletes a file and reverts a line the merge brought in. The task's own
// change is in a file of its own; both removals stay.
func TestLandMergedBranchKeepsALaterRemoval(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("pruned=%v", prune), func(t *testing.T) {
			out, before, bare := mergedScenario(t, mergedShape{later: "revert", prune: prune})
			if out.Outcome != landMemberLanded {
				t.Fatalf("outcome = %s, want landed", out.Outcome)
			}
			commit := out.Record.Commit
			if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, []string{"b.txt"}) {
				t.Errorf("the squash changes %v, want b.txt alone", files)
			}
			if got := git(t, "", "--git-dir", bare, "ls-tree", "--name-only", "main"); strings.Contains(got, "gone.txt") {
				t.Errorf("gone.txt is back on main:\n%s", got)
			}
			if got := git(t, "", "--git-dir", bare, "show", "main:shared.txt"); got != lines(map[int]string{2: "task one"}) {
				t.Errorf("main's shared.txt = %q, want the reverted line to stay reverted", got)
			}
		})
	}
}

// TestLandMergedBranchStillConflictsReally: a later landing that changes
// the very line the task changed is a real conflict, reported with its
// file.
func TestLandMergedBranchStillConflictsReally(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("pruned=%v", prune), func(t *testing.T) {
			out, _, _ := mergedScenario(t, mergedShape{later: "conflict", prune: prune})
			if out.Outcome != landMemberConflict {
				t.Fatalf("outcome = %s, want conflict", out.Outcome)
			}
			if files := out.Record.ConflictFiles; !slices.Equal(files, []string{"shared.txt"}) {
				t.Errorf("conflict files = %v, want shared.txt", files)
			}
		})
	}
}

// TestLandMergedBranchIgnoresAForeignTrailer: a commit in the branch's
// history with the dependency's task number but another branch name, or a
// head the branch does not descend from, is not the dependency's landing:
// the branch keeps the base it had, the three-dot diff from the
// dependency's branch, which carries the merge's content and conflicts.
func TestLandMergedBranchIgnoresAForeignTrailer(t *testing.T) {
	foreign := map[string]func(a engine.LandMember) string{
		"another branch name": func(a engine.LandMember) string { return "brigada/task-77@" + a.ApprovedHead },
		"a head off the branch": func(a engine.LandMember) string {
			return a.Branch + "@" + strings.Repeat("1", 40)
		},
	}
	for name, trailer := range foreign {
		t.Run(name, func(t *testing.T) {
			out, _, _ := mergedScenario(t, mergedShape{later: "elsewhere", trailer: trailer})
			if out.Outcome != landMemberConflict {
				t.Fatalf("outcome = %s, want the old base's conflict", out.Outcome)
			}
		})
	}
}
