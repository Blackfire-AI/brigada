package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// putBackForms are the three places the land job starts a stacked task's
// diff from the dependency's tip (§7.1): the dependency's branch kept,
// pruned, and continued by a task whose base is the land target.
var putBackForms = []struct {
	name          string
	prune, onMain bool
}{{"base kept", false, false}, {"base pruned", true, false}, {"continued, kept", false, true}, {"continued, pruned", true, true}}

// TestLandStackedKeepsALaterPutBack: task 2 is stacked on task 1's
// branch, task 1 lands, and a later landing takes all or part of task 1's
// change out again, changing nothing task 2's branch lacks. Landing task 2
// must not bring the change back.
func TestLandStackedKeepsALaterPutBack(t *testing.T) {
	base, aLine := lines(nil), lines(map[int]string{2: "task one"})
	cases := []struct {
		name       string
		bFiles     map[string]string // task 2's own change, on task 1's tip
		bDel       []string          // and what it deletes
		later      map[string]string // the later landing writes these
		del        []string          // and deletes these
		parked     bool              // the diff no longer applies, no file named
		wantFiles  string            // the files task 2's squash changes
		wantA      bool              // a.txt on main afterwards
		wantShared string
	}{
		{name: "a file deleted and line put back", bFiles: map[string]string{"b.txt": "b\n"},
			later: map[string]string{"shared.txt": base}, del: []string{"a.txt"},
			wantFiles: "b.txt", wantShared: base},
		{name: "b file deleted alone", bFiles: map[string]string{"b.txt": "b\n"},
			del: []string{"a.txt"}, wantFiles: "b.txt", wantShared: aLine},
		{name: "c line put back in a file both changed",
			bFiles: map[string]string{"b.txt": "b\n", "shared.txt": lines(map[int]string{2: "task one", 8: "b eight"})},
			later:  map[string]string{"shared.txt": base}, wantFiles: "b.txt shared.txt", wantA: true,
			wantShared: lines(map[int]string{8: "b eight"})},
		{name: "e task changed the deleted file", bFiles: map[string]string{"b.txt": "b\n", "a.txt": "a by b\n"},
			del: []string{"a.txt"}, parked: true, wantShared: aLine},
		{name: "g task took the change out itself", bFiles: map[string]string{"b.txt": "b\n", "shared.txt": base},
			bDel: []string{"a.txt"}, later: map[string]string{"shared.txt": base}, del: []string{"a.txt"},
			wantFiles: "b.txt", wantShared: base},
	}
	for _, c := range cases {
		for _, f := range putBackForms {
			t.Run(c.name+"/"+f.name, func(t *testing.T) {
				remote := newRemote(t)
				bare := strings.TrimPrefix(remote, "file://")
				pushToMain(t, remote, "shared.txt", base)
				aFiles := map[string]string{"shared.txt": aLine, "a.txt": "a\n"}
				a := batchMember(t, remote, 1, "main", nil, aFiles)
				b := batchMember(t, remote, 2, a.Branch, []int64{1}, c.bFiles)
				if len(c.bDel) > 0 {
					deleteOnBranch(t, remote, &b, c.bDel...)
				}
				if f.onMain {
					b.BaseRef, b.Deps = "main", nil
				}
				landTrailered(t, remote, 1, a.Branch+"@"+a.ApprovedHead, aFiles, f.prune, a.Branch)
				before := commitOnMain(t, remote, c.later, c.del...)
				r, dir := batchRun(t, remote, engine.GateAuto, "", b)
				settled, errMsg, _ := batchLoop(r, dir)
				if errMsg != "" {
					t.Fatalf("the landing stopped: %s", errMsg)
				}
				out := settled[2]
				if c.parked {
					if out.Outcome != landMemberParked || !strings.Contains(out.Reason, "no longer applies") {
						t.Errorf("outcome = %s (%s), want parked with git's words", out.Outcome, out.Reason)
					}
					if got := remoteBranchCommit(t, remote, "main"); got != before {
						t.Errorf("main moved to %s, want %s", got, before)
					}
				} else if out.Outcome != landMemberLanded {
					t.Fatalf("outcome = %s (%s), want landed", out.Outcome, out.Reason)
				} else if files := strings.Join(strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, out.Record.Commit)), " "); files != c.wantFiles {
					t.Errorf("the squash changes [%s], want [%s]", files, c.wantFiles)
				}
				if hasA := strings.Contains(git(t, "", "--git-dir", bare, "ls-tree", "--name-only", "main"), "a.txt"); hasA != c.wantA {
					t.Errorf("a.txt on main = %v, want %v", hasA, c.wantA)
				}
				if shared := git(t, "", "--git-dir", bare, "show", "main:shared.txt"); shared != c.wantShared {
					t.Errorf("main's shared.txt = %q, want %q", shared, c.wantShared)
				}
			})
		}
	}
}

// TestLandStackedTakesTheTreeDiffOverAWaitingRefMadeAgain: task 2 merged a
// waiting ref holding another task's squash, which deletes a file, and
// task 1's. The target then got the first as it was and task 1's made
// again. No path of task 1's differs between task 2's branch and the
// target, so the tree diff is still taken: the three-dot diff from task
// 1's tip would delete the file again and fail to apply.
func TestLandStackedTakesTheTreeDiffOverAWaitingRefMadeAgain(t *testing.T) {
	for _, f := range putBackForms {
		t.Run(f.name, func(t *testing.T) {
			remote := newRemote(t)
			bare := strings.TrimPrefix(remote, "file://")
			pushToMain(t, remote, "shared.txt", lines(nil))
			pushToMain(t, remote, "x.txt", "x\n")
			a := batchMember(t, remote, 1, "main", nil, map[string]string{"shared.txt": lines(map[int]string{2: "task one"})})
			b := batchMember(t, remote, 2, a.Branch, []int64{1}, map[string]string{"b.txt": "b\n"})

			stack := t.TempDir()
			git(t, "", "clone", "-q", "--branch", "main", remote, stack)
			waiting := func(args ...string) {
				git(t, stack, append([]string{"-c", "user.name=wait", "-c", "user.email=wait@brigada.invalid"}, args...)...)
			}
			waiting("rm", "-q", "x.txt")
			waiting("commit", "-qm", "task 3\n\nBrigada-Task: 3\nBrigada-Branch: brigada/task-3@"+strings.Repeat("1", 40))
			if err := os.WriteFile(filepath.Join(stack, "shared.txt"), []byte(lines(map[int]string{2: "task one"})), 0o644); err != nil {
				t.Fatal(err)
			}
			waiting("commit", "-qam", "task 1\n\nBrigada-Task: 1\nBrigada-Branch: "+a.Branch+"@"+a.ApprovedHead)
			waiting("push", "-q", "origin", "HEAD:refs/brigada/land/main")

			scratch := t.TempDir()
			git(t, "", "clone", "-q", "--branch", b.Branch, remote, scratch)
			git(t, scratch, "fetch", "-q", "origin", "refs/brigada/land/main")
			git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "merge", "-q", "--no-ff", "-m", "merge the waiting ref", "FETCH_HEAD")
			git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+b.Branch)
			b.ApprovedHead = strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))

			// The first squash reaches the target as it is, task 1's as a new
			// commit of another committer.
			git(t, stack, "checkout", "-q", "-B", "again", "HEAD~1")
			git(t, stack, "-c", "user.name=land", "-c", "user.email=land@brigada.invalid", "cherry-pick", "main")
			push := []string{"push", "-q", "origin", "again:refs/heads/main"}
			if f.prune {
				push = append(push, ":refs/heads/"+a.Branch)
			}
			git(t, stack, push...)
			before := remoteBranchCommit(t, remote, "main")
			if f.onMain {
				b.BaseRef, b.Deps = "main", nil
			}

			r, dir := batchRun(t, remote, engine.GateAuto, "", b)
			settled, errMsg, _ := batchLoop(r, dir)
			if errMsg != "" {
				t.Fatalf("the landing stopped: %s", errMsg)
			}
			out := settled[2]
			if out.Outcome != landMemberLanded {
				t.Fatalf("outcome = %s (%s), want landed", out.Outcome, out.Reason)
			}
			if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, out.Record.Commit)); strings.Join(files, " ") != "b.txt" {
				t.Errorf("the squash changes %v, want b.txt alone", files)
			}
		})
	}
}

// deleteOnBranch removes files on m's branch in a commit of its own,
// pushes it and moves the member's approved head.
func deleteOnBranch(t *testing.T, remote string, m *engine.LandMember, del ...string) {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", m.Branch, remote, scratch)
	git(t, scratch, append([]string{"rm", "-q"}, del...)...)
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "delete")
	git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+m.Branch)
	m.ApprovedHead = strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
}
