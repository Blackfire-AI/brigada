package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A task that continues another task's branch (§7.1): its branch
// descends from the other task's tip while its recorded base is the land
// target. Once the other task lands as a squash carrying its
// Brigada-Branch trailer, the continuing task's landing diffs from the
// recorded tip, and its conflict round merges from it, so both carry the
// task's own lines alone and never the landed task's again.

// lines is a ten-line file with the named lines replaced: the shape a
// hunk-by-hunk merge needs, every change far from the others.
func lines(set map[int]string) string {
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		if v, ok := set[i]; ok {
			b.WriteString(v + "\n")
		} else {
			fmt.Fprintf(&b, "line %d\n", i)
		}
	}
	return b.String()
}

// landSquashByHand lands m on the remote's main as its squash would: one
// commit holding files, carrying m's Brigada-Task trailer and the
// Brigada-Branch trailer that names its tip, and then prunes its branch
// (§13.2). It returns main's new head.
func landSquashByHand(t *testing.T, remote string, m engine.LandMember, files map[string]string) string {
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
		fmt.Sprintf("task %d\n\nBrigada-Task: %d\nBrigada-Branch: %s@%s", m.TaskID, m.TaskID, m.Branch, m.ApprovedHead))
	git(t, scratch, "push", "-q", "origin", "main", ":refs/heads/"+m.Branch)
	return remoteBranchCommit(t, remote, "main")
}

// continuedMembers makes the 888/889 shape on a fresh remote: task 1
// rewrites line 2 of shared.txt and lands as a squash; task 2's branch
// continues task 1's, rewrites line 2 again, and records main as its
// base. moveMain, when set, runs between the two landings.
func continuedMembers(t *testing.T, moveMain func(remote string)) (remote string, b engine.LandMember) {
	t.Helper()
	remote = newRemote(t)
	pushToMain(t, remote, "shared.txt", lines(nil))
	aFiles := map[string]string{"shared.txt": lines(map[int]string{2: "task one"})}
	a := batchMember(t, remote, 1, "main", nil, aFiles)
	b = batchMember(t, remote, 2, a.Branch, nil, map[string]string{"shared.txt": lines(map[int]string{2: "task two"})})
	b.BaseRef = "main"
	landSquashByHand(t, remote, a, aFiles)
	if moveMain != nil {
		moveMain(remote)
	}
	return remote, b
}

// landOne lands m alone on the remote's main and returns its squash.
func landOne(t *testing.T, remote string, m engine.LandMember) string {
	t.Helper()
	r, dir := batchRun(t, remote, engine.GateAuto, "", m)
	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the landing stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, []engine.LandMember{m}, fmt.Sprintf("%d:landed", m.TaskID))
	return settled[m.TaskID].Record.Commit
}

// TestLandContinuedBranchDiffsFromTheLandedTip: task 2's branch descends
// from task 1's recorded tip while its base_ref is the land target, both
// touching the same line. The three-dot diff from the target re-carries
// task 1's change and conflicts with its squash; diffed from the tip,
// task 2 lands clean with its own change alone.
func TestLandContinuedBranchDiffsFromTheLandedTip(t *testing.T) {
	remote, b := continuedMembers(t, nil)
	aLanded := remoteBranchCommit(t, remote, "main")

	commit := landOne(t, remote, b)
	bare := strings.TrimPrefix(remote, "file://")
	if got := parentOf(t, remote, commit); got != aLanded {
		t.Errorf("task 2's squash sits on %s, want task 1's landing %s", got, aLanded)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:shared.txt"); got != lines(map[int]string{2: "task two"}) {
		t.Errorf("main's shared.txt = %q, want task 2's line", got)
	}
	diff := git(t, "", "--git-dir", bare, "diff", "-U0", aLanded, commit)
	if !strings.Contains(diff, "-task one\n+task two\n") || strings.Count(diff, "\n+") != 2 {
		t.Errorf("task 2's squash = %s, want task 1's line rewritten to task 2's alone", diff)
	}
}

// TestLandContinuedBranchKeepsALaterLanding: another landing reaches the
// target between task 1's and task 2's. Task 2's tree lacks it, so the
// tree diff would carry its reverse: the three-dot diff from the
// recorded tip lands task 2's change alone, the later landing intact.
func TestLandContinuedBranchKeepsALaterLanding(t *testing.T) {
	var moved string
	remote, b := continuedMembers(t, func(remote string) {
		moved = pushToMain(t, remote, "other.txt", "another task landed\n")
	})

	commit := landOne(t, remote, b)
	bare := strings.TrimPrefix(remote, "file://")
	if got := parentOf(t, remote, commit); got != moved {
		t.Errorf("task 2's squash sits on %s, want the later landing %s", got, moved)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:other.txt"); got != "another task landed\n" {
		t.Errorf("main's other.txt = %q, want the later landing intact", got)
	}
	if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", moved, commit)); !slices.Equal(files, []string{"shared.txt"}) {
		t.Errorf("task 2's squash changes %v, want shared.txt alone", files)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:shared.txt"); got != lines(map[int]string{2: "task two"}) {
		t.Errorf("main's shared.txt = %q, want task 2's line", got)
	}
}

// continuedConflictMembers: task 1 rewrites lines 2 and 8 and lands; task
// 2 continues its branch with bFiles; a later landing rewrites task 1's
// lines 2 and 8 again. Merged from the target's own merge-base, line 2 —
// a line task 2 never touched — conflicts too.
func continuedConflictMembers(t *testing.T, bFiles map[string]string) (remote string, b engine.LandMember) {
	t.Helper()
	remote = newRemote(t)
	pushToMain(t, remote, "shared.txt", lines(nil))
	aFiles := map[string]string{"shared.txt": lines(map[int]string{2: "task one 2", 8: "task one 8"})}
	a := batchMember(t, remote, 1, "main", nil, aFiles)
	b = batchMember(t, remote, 2, a.Branch, nil, bFiles)
	b.BaseRef = "main"
	landSquashByHand(t, remote, a, aFiles)
	pushToMain(t, remote, "shared.txt", lines(map[int]string{2: "later 2", 8: "later 8"}))
	return remote, b
}

// TestConflictRoundMergesFromTheLandedTip: task 2 really conflicts with
// the later landing on line 8. The conflict round merges from task 1's
// recorded tip, so the worktree's conflict is task 2's line alone: line
// 2 takes the later landing's text, with no conflict of its own.
func TestConflictRoundMergesFromTheLandedTip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote, b := continuedConflictMembers(t, map[string]string{
		"shared.txt": lines(map[int]string{2: "task one 2", 8: "task two 8"}),
	})
	mainHead := remoteBranchCommit(t, remote, "main")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, b.Branch, "main", 2))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)

	if ws.conflictClean {
		t.Fatal("a conflicting merge read as clean")
	}
	if !slices.Equal(ws.conflictPaths, []string{"shared.txt"}) {
		t.Errorf("conflict paths = %v, want shared.txt", ws.conflictPaths)
	}
	if merging, _ := ws.merging(ctx); !merging {
		t.Error("no merge in progress after the pre-worker merge")
	}
	if got, err := ws.mergeConflictPaths(ctx); err != nil || !slices.Equal(got, []string{"shared.txt"}) {
		t.Errorf("mergeConflictPaths = %v, %v; want shared.txt", got, err)
	}
	data, err := os.ReadFile(filepath.Join(ws.dir, "shared.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if n := strings.Count(text, "<<<<<<<"); n != 1 {
		t.Errorf("shared.txt holds %d conflicts, want task 2's line alone:\n%s", n, text)
	}
	if !strings.Contains(text, "\nlater 2\n") || strings.Contains(text, "task one 2") {
		t.Errorf("line 2 did not take the later landing's text:\n%s", text)
	}
	if !strings.Contains(text, "task two 8") || !strings.Contains(text, "later 8") {
		t.Errorf("the conflict does not hold both sides of line 8:\n%s", text)
	}

	// The merge's own conflicted paths were recorded at merge time, so
	// they survive the worker staging the path: a staged path that still
	// holds its markers is refused, with no git newer than 2.38 asked.
	git(t, ws.dir, "add", "shared.txt")
	if got, err := ws.mergeConflictPaths(ctx); err != nil || !slices.Equal(got, []string{"shared.txt"}) {
		t.Errorf("mergeConflictPaths after staging = %v, %v; want shared.txt", got, err)
	}
	if why, err := ws.unfinishedMerge(ctx, true); err != nil || !strings.Contains(why, "conflict markers staged in: shared.txt") {
		t.Errorf("unfinishedMerge with the markers staged = %q, %v; want the staged markers named", why, err)
	}

	// The worker resolves it; the runner commits the two-parent merge.
	if err := os.WriteFile(filepath.Join(ws.dir, "shared.txt"), []byte(lines(map[int]string{2: "later 2", 8: "merged 8"})), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws.dir, "add", "shared.txt")
	if got, err := ws.mergeConflictPaths(ctx); err != nil || !slices.Equal(got, []string{"shared.txt"}) {
		t.Errorf("mergeConflictPaths after the resolution = %v, %v; want shared.txt", got, err)
	}
	if why, err := ws.unfinishedMerge(ctx, true); err != nil || why != "" {
		t.Errorf("unfinishedMerge after the resolution = %q, %v; want finished", why, err)
	}
	if err := ws.ensurePushed(ctx); err != nil {
		t.Fatalf("commit and push the resolved merge: %v", err)
	}
	sha := remoteBranchCommit(t, remote, b.Branch)
	bare := strings.TrimPrefix(remote, "file://")
	parents := strings.Fields(git(t, "", "--git-dir", bare, "show", "-s", "--format=%P", sha))
	if len(parents) != 2 || parents[0] != b.ApprovedHead || parents[1] != mainHead {
		t.Errorf("merge commit %s has parents %v, want the branch %s and main %s", sha, parents, b.ApprovedHead, mainHead)
	}
}

// TestConflictRoundFromTheLandedTipMergesClean: task 2 leaves shared.txt
// as task 1 wrote it, so merged from the recorded tip nothing conflicts;
// the clean merge is committed as the two-parent merge with no worker.
func TestConflictRoundFromTheLandedTipMergesClean(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Task 2's own change sits in a file of its own.
	remote, b := continuedConflictMembers(t, map[string]string{"own.txt": "task two\n"})
	branchHead := b.ApprovedHead
	mainHead := remoteBranchCommit(t, remote, "main")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, b.Branch, "main", 2))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)

	if !ws.conflictClean || len(ws.conflictPaths) != 0 {
		t.Fatalf("clean = %v, conflicts = %v; want a clean merge from the recorded tip", ws.conflictClean, ws.conflictPaths)
	}
	parents := strings.Fields(git(t, ws.dir, "show", "-s", "--format=%P", "HEAD"))
	if len(parents) != 2 || parents[0] != branchHead || parents[1] != mainHead {
		t.Errorf("HEAD's parents = %v, want the branch %s and main %s", parents, branchHead, mainHead)
	}
	if got := git(t, ws.dir, "show", "HEAD:shared.txt"); got != lines(map[int]string{2: "later 2", 8: "later 8"}) {
		t.Errorf("merged shared.txt = %q, want the later landing's lines", got)
	}
	if got := git(t, ws.dir, "show", "HEAD:own.txt"); got != "task two\n" {
		t.Errorf("merged own.txt = %q, want task 2's file", got)
	}
	if paths, ok, err := ws.recordedMergeConflicts(ctx, mainHead); err != nil || !ok || len(paths) != 0 {
		t.Errorf("recorded conflicted paths = %v, %v, %v; want a record of none", paths, ok, err)
	}
}
