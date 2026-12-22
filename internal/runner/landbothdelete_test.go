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

// Stacked tasks whose branch and the land target both delete a file, on
// real bare remotes with no engine (§7.1 "The diff's base"): once the
// branch holds that deletion, the three-dot diff from the dependency's tip
// deletes the file a second time and its patch stops on git's "does not
// exist in index". The tree diff carries the branch's own change alone
// when the trivial merge resolves and the branch's tree already holds the
// target's content.

// pureDeleteMember pushes task's branch off base with one commit deleting
// del and returns its grant entry, approved at that head.
func pureDeleteMember(t *testing.T, remote string, task int64, base string, del ...string) engine.LandMember {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", base, remote, scratch)
	git(t, scratch, append([]string{"rm", "-q"}, del...)...)
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", fmt.Sprintf("task %d deletes", task))
	branch := fmt.Sprintf("brigada/task-%d", task)
	git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	return engine.LandMember{
		TaskID:       task,
		Branch:       branch,
		BaseRef:      base,
		ApprovedHead: strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD")),
		Message:      &engine.LandMessage{Title: fmt.Sprintf("task %d", task), Spec: "the spec", Summary: "done"},
	}
}

// mergeMemberBranch merges branchName from the remote into m's branch with
// a two-parent merge, pushes it and moves m's approved head.
func mergeMemberBranch(t *testing.T, remote string, m *engine.LandMember, branchName string) {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", m.Branch, remote, scratch)
	git(t, scratch, "fetch", "-q", "origin", branchName)
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "merge", "-q", "--no-ff", "-m", "merge deletion branch", "FETCH_HEAD")
	git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+m.Branch)
	m.ApprovedHead = strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
}

func mainFileContent(t *testing.T, remote, name string) (string, bool) {
	t.Helper()
	bare := strings.TrimPrefix(remote, "file://")
	out := strings.TrimSpace(git(t, "", "--git-dir", bare, "ls-tree", "main", "--", name))
	if out == "" {
		return "", false
	}
	return git(t, "", "--git-dir", bare, "show", "main:"+name), true
}

// TestLandStackedBothDeleteLandsOwnChange: B stacked on A's branch deletes
// gone.txt (itself or through a merge of a deletion branch), and the same
// deletion reaches main as a new commit before B lands. B lands with its
// own change alone, with base kept or pruned and on a continued branch,
// and neither the deletion nor the target's other lines come back.
func TestLandStackedBothDeleteLandsOwnChange(t *testing.T) {
	sharedBase := lines(nil)
	aLine := lines(map[int]string{2: "task one"})
	putBackShared := lines(map[int]string{})

	cases := []struct {
		name           string
		bFiles         map[string]string
		bDel           []string
		mergeDel       bool
		laterFiles     map[string]string
		wantShared     string
		wantExtraFiles string
	}{
		{name: "b deletes the file itself", bFiles: map[string]string{"b.txt": "b\n"}, bDel: []string{"gone.txt"},
			wantShared: aLine},
		{name: "b holds the deletion through a merge", bFiles: map[string]string{"b.txt": "b\n"}, mergeDel: true,
			wantShared: aLine},
		{name: "both delete and put a line back elsewhere", bFiles: map[string]string{"b.txt": "b\n", "shared.txt": putBackShared}, bDel: []string{"gone.txt"},
			laterFiles: map[string]string{"shared.txt": putBackShared}, wantShared: putBackShared},
		{name: "delete/delete with independent surviving edits",
			bFiles: map[string]string{"b.txt": "b\n", "other.txt": "other by b\n"}, bDel: []string{"gone.txt"},
			wantShared: aLine, wantExtraFiles: "other.txt"},
	}
	for _, c := range cases {
		for _, f := range putBackForms {
			t.Run(c.name+"/"+f.name, func(t *testing.T) {
				remote := newRemote(t)
				pushToMain(t, remote, "gone.txt", "gone\n")
				pushToMain(t, remote, "shared.txt", sharedBase)
				pushToMain(t, remote, "other.txt", "other base\n")
				aFiles := map[string]string{"shared.txt": aLine}
				a := batchMember(t, remote, 1, "main", nil, aFiles)
				b := batchMember(t, remote, 2, a.Branch, []int64{1}, c.bFiles)
				if c.mergeDel {
					delBranch := "brigada/del-3"
					scratch := t.TempDir()
					git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
					git(t, scratch, "rm", "-q", "gone.txt")
					git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "delete gone.txt")
					git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+delBranch)
					mergeMemberBranch(t, remote, &b, delBranch)
				}
				if len(c.bDel) > 0 {
					deleteOnBranch(t, remote, &b, c.bDel...)
				}
				landTrailered(t, remote, 1, a.Branch+"@"+a.ApprovedHead, aFiles, f.prune, a.Branch)
				before := commitOnMain(t, remote, c.laterFiles, "gone.txt")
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
				bare := strings.TrimPrefix(remote, "file://")
				commit := out.Record.Commit
				if got := parentOf(t, remote, commit); got != before {
					t.Errorf("B's squash sits on %s, want %s", got, before)
				}
				wantFiles := []string{"b.txt"}
				if c.wantExtraFiles != "" {
					wantFiles = append(wantFiles, strings.Fields(c.wantExtraFiles)...)
					slices.Sort(wantFiles)
				}
				if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, wantFiles) {
					t.Errorf("B's squash changes %v, want %v", files, wantFiles)
				}
				if content, ok := mainFileContent(t, remote, "gone.txt"); ok {
					t.Errorf("gone.txt is on main after B landed (%q); both deleted it", content)
				}
				if content, _ := mainFileContent(t, remote, "shared.txt"); content != c.wantShared {
					t.Errorf("main's shared.txt = %q, want %q", content, c.wantShared)
				}
			})
		}
	}
}

// TestLandStackedBothDeleteOrdering: the choice is made immediately before
// B's squash, so a deletion of gone.txt that lands between A and B — in one
// batch or in separate batches, on main or on the waiting stack — counts
// as already on the history B lands on.
func TestLandStackedBothDeleteOrdering(t *testing.T) {
	sharedBase := lines(nil)
	aLine := lines(map[int]string{2: "task one"})
	aFiles := map[string]string{"shared.txt": aLine}

	t.Run("one batch with the deletion between them", func(t *testing.T) {
		remote := newRemote(t)
		pushToMain(t, remote, "gone.txt", "gone\n")
		pushToMain(t, remote, "shared.txt", sharedBase)
		a := batchMember(t, remote, 1, "main", nil, aFiles)
		c := pureDeleteMember(t, remote, 3, "main", "gone.txt")
		b := batchMember(t, remote, 2, a.Branch, []int64{1, 3}, map[string]string{"b.txt": "b\n"})
		deleteOnBranch(t, remote, &b, "gone.txt")
		members := []engine.LandMember{a, c, b}

		r, dir := batchRun(t, remote, engine.GateAuto, "", members...)
		settled, errMsg, _ := batchLoop(r, dir)
		if errMsg != "" {
			t.Fatalf("the batch stopped: %s", errMsg)
		}
		wantOutcomes(t, settled, members, "1:landed", "3:landed", "2:landed")
		bare := strings.TrimPrefix(remote, "file://")
		commit := settled[2].Record.Commit
		if got := parentOf(t, remote, commit); got != settled[3].Record.Commit {
			t.Errorf("B sits on %s, want C's squash %s", got, settled[3].Record.Commit)
		}
		if got := parentOf(t, remote, settled[3].Record.Commit); got != settled[1].Record.Commit {
			t.Errorf("C sits on %s, want A's squash %s", got, settled[1].Record.Commit)
		}
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", settled[3].Record.Commit, commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("B's squash changes %v, want b.txt alone", files)
		}
		if _, ok := mainFileContent(t, remote, "gone.txt"); ok {
			t.Error("gone.txt came back after the batch landed")
		}
		if got, _ := mainFileContent(t, remote, "shared.txt"); got != aLine {
			t.Errorf("main's shared.txt = %q, want A's line", got)
		}
	})

	t.Run("separate batches on main", func(t *testing.T) {
		remote := newRemote(t)
		pushToMain(t, remote, "gone.txt", "gone\n")
		pushToMain(t, remote, "shared.txt", sharedBase)
		a := batchMember(t, remote, 1, "main", nil, aFiles)
		b := batchMember(t, remote, 2, a.Branch, []int64{1}, map[string]string{"b.txt": "b\n"})
		deleteOnBranch(t, remote, &b, "gone.txt")
		landOne(t, remote, a)
		c := pureDeleteMember(t, remote, 3, "main", "gone.txt")
		landOne(t, remote, c)

		before := remoteBranchCommit(t, remote, "main")
		commit := landOne(t, remote, b)
		bare := strings.TrimPrefix(remote, "file://")
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("B's squash changes %v, want b.txt alone", files)
		}
		if _, ok := mainFileContent(t, remote, "gone.txt"); ok {
			t.Error("gone.txt came back after B landed")
		}
		if got, _ := mainFileContent(t, remote, "shared.txt"); got != aLine {
			t.Errorf("main's shared.txt = %q, want A's line", got)
		}
	})

	t.Run("separate batches on the waiting stack", func(t *testing.T) {
		remote := newRemote(t)
		seed := remoteBranchCommit(t, remote, "main")
		pushToMain(t, remote, "gone.txt", "gone\n")
		pushToMain(t, remote, "shared.txt", sharedBase)
		seed = remoteBranchCommit(t, remote, "main")

		landWaiting := func(m engine.LandMember) landMemberJSON {
			t.Helper()
			r, dir := batchRun(t, remote, engine.GateAsk, "", m)
			settled, errMsg, _ := batchLoop(r, dir)
			if errMsg != "" {
				t.Fatalf("task %d's landing stopped: %s", m.TaskID, errMsg)
			}
			out := settled[m.TaskID]
			if out.Outcome != landMemberLanded {
				t.Fatalf("task %d outcome = %s (%s), want landed on the waiting stack", m.TaskID, out.Outcome, out.Reason)
			}
			return out
		}
		a := batchMember(t, remote, 1, "main", nil, aFiles)
		aOut := landWaiting(a)
		c := pureDeleteMember(t, remote, 3, a.Branch, "gone.txt")
		cOut := landWaiting(c)

		b := batchMember(t, remote, 2, a.Branch, []int64{1}, map[string]string{"b.txt": "b\n"})
		deleteOnBranch(t, remote, &b, "gone.txt")
		bOut := landWaiting(b)
		if bOut.Record.Pushed != "waiting" {
			t.Errorf("B pushed = %q, want waiting", bOut.Record.Pushed)
		}
		wait := landWaitRef("main")
		if got := remoteRefCommit(t, remote, wait); got != bOut.Record.Commit {
			t.Errorf("waiting ref = %s, want B's commit %s", got, bOut.Record.Commit)
		}
		if got := parentOf(t, remote, bOut.Record.Commit); got != cOut.Record.Commit {
			t.Errorf("B sits on %s, want C's commit %s", got, cOut.Record.Commit)
		}
		if got := parentOf(t, remote, cOut.Record.Commit); got != aOut.Record.Commit {
			t.Errorf("C sits on %s, want A's commit %s", got, aOut.Record.Commit)
		}
		if got := remoteBranchCommit(t, remote, "main"); got != seed {
			t.Errorf("main moved under gate ask: %s, want %s", got, seed)
		}
		bare := strings.TrimPrefix(remote, "file://")
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", cOut.Record.Commit, bOut.Record.Commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("B's squash on the stack changes %v, want b.txt alone", files)
		}
		if out := git(t, "", "--git-dir", bare, "ls-tree", "--name-only", "-r", bOut.Record.Commit); strings.Contains(out, "gone.txt") {
			t.Errorf("gone.txt is on the waiting stack:\n%s", out)
		}
	})
}

// TestLandStackedBothDeleteRetryAndRestart: re-running the land job after
// a lost lease or a rejected push lands B's own change once; a later lease
// recognizes the published squash instead of squashing it again; and the
// issue's workaround — restarting the task on the current land target —
// still lands the same change alone.
func TestLandStackedBothDeleteRetryAndRestart(t *testing.T) {
	sharedBase := lines(nil)
	aLine := lines(map[int]string{2: "task one"})

	setup := func(t *testing.T) (remote string, b engine.LandMember, before string) {
		remote = newRemote(t)
		pushToMain(t, remote, "gone.txt", "gone\n")
		pushToMain(t, remote, "shared.txt", sharedBase)
		aFiles := map[string]string{"shared.txt": aLine}
		a := batchMember(t, remote, 1, "main", nil, aFiles)
		b = batchMember(t, remote, 2, a.Branch, []int64{1}, map[string]string{"b.txt": "b\n"})
		deleteOnBranch(t, remote, &b, "gone.txt")
		landTrailered(t, remote, 1, a.Branch+"@"+a.ApprovedHead, aFiles, false, a.Branch)
		before = commitOnMain(t, remote, nil, "gone.txt")
		return remote, b, before
	}

	t.Run("lost lease then retry on the same branch lands once", func(t *testing.T) {
		remote, b, before := setup(t)
		r, dir := batchRun(t, remote, engine.GateAuto, "", b)
		git(t, dir, "config", "remote.origin.pushurl", filepath.Join(t.TempDir(), "gone.git"))
		batchLoop(r, dir)
		if got := remoteBranchCommit(t, remote, "main"); got != before {
			t.Fatalf("main moved on the lost lease: %s, want %s", got, before)
		}

		r2, dir2 := batchRun(t, remote, engine.GateAuto, "", b)
		settled, errMsg, _ := batchLoop(r2, dir2)
		if errMsg != "" {
			t.Fatalf("the retry stopped: %s", errMsg)
		}
		wantOutcomes(t, settled, []engine.LandMember{b}, "2:landed")
		commit := settled[2].Record.Commit
		if got := parentOf(t, remote, commit); got != before {
			t.Errorf("retried squash sits on %s, want %s", got, before)
		}
		bare := strings.TrimPrefix(remote, "file://")
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("the retry's squash changes %v, want b.txt alone", files)
		}

		// A lease after publication reconciles from main's trailers and
		// leaves main at the same commit with no second squash.
		r3, dir3 := batchRun(t, remote, engine.GateAuto, "", b)
		again, errMsg, _ := batchLoop(r3, dir3)
		if errMsg != "" {
			t.Fatalf("the recovering lease stopped: %s", errMsg)
		}
		if got := again[2].Record.Commit; got != commit {
			t.Errorf("recovery recorded %s, want %s", got, commit)
		}
		if got := remoteBranchCommit(t, remote, "main"); got != commit {
			t.Errorf("main moved on recovery: %s, want %s", got, commit)
		}
		if _, ok := mainFileContent(t, remote, "gone.txt"); ok {
			t.Error("gone.txt came back on the retry")
		}
	})

	t.Run("rejected push retries and lands once", func(t *testing.T) {
		remote, b, before := setup(t)
		markers := t.TempDir()
		hook := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
		script := `#!/bin/sh
while read old new r; do
	if [ "$r" = "refs/heads/main" ]; then
		f="` + filepath.Join(markers, "pushes") + `"
		n=$(($(cat "$f" 2>/dev/null || echo 0)+1))
		echo $n >"$f"
		if [ "$n" -le 1 ]; then exit 1; fi
	fi
done
exit 0
`
		if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		r, dir := batchRun(t, remote, engine.GateAuto, "", b)
		settled, errMsg, _ := batchLoop(r, dir)
		if errMsg != "" {
			t.Fatalf("the batch stopped: %s", errMsg)
		}
		wantOutcomes(t, settled, []engine.LandMember{b}, "2:landed")
		commit := settled[2].Record.Commit
		if got := parentOf(t, remote, commit); got != before {
			t.Errorf("the retried squash sits on %s, want %s", got, before)
		}
		bare := strings.TrimPrefix(remote, "file://")
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("the retried squash changes %v, want b.txt alone", files)
		}
		if _, ok := mainFileContent(t, remote, "gone.txt"); ok {
			t.Error("gone.txt came back on the retried landing")
		}
		if n := strings.TrimSpace(readFile(t, filepath.Join(markers, "pushes"))); n != "2" {
			t.Errorf("push attempts = %s, want 2 (one rejected push and one retry)", n)
		}
	})

	t.Run("restart on the current land target still lands its own change", func(t *testing.T) {
		remote, b, before := setup(t)
		scratch := t.TempDir()
		git(t, "", "clone", "-q", "--branch", b.Branch, remote, scratch)
		git(t, scratch, "checkout", "-q", "-B", b.Branch, "origin/main")
		if err := os.WriteFile(filepath.Join(scratch, "b.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, scratch, "add", "-A")
		git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "task 2 rebuilt on target")
		git(t, scratch, "push", "-qf", "origin", "HEAD:refs/heads/"+b.Branch)
		b.ApprovedHead = strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
		b.BaseRef, b.Deps = "main", nil

		commit := landOne(t, remote, b)
		bare := strings.TrimPrefix(remote, "file://")
		if got := parentOf(t, remote, commit); got != before {
			t.Errorf("the restarted task's squash sits on %s, want %s", got, before)
		}
		if files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit)); !slices.Equal(files, []string{"b.txt"}) {
			t.Errorf("the restarted task's squash changes %v, want b.txt alone", files)
		}
	})
}

// TestLandStackedAggressivePreservesTargetAndConflicts: the further cases
// --aggressive touches never bring a deletion back or undo the target's
// work, and real conflicts and the overlap rule still win.
func TestLandStackedAggressivePreservesTargetAndConflicts(t *testing.T) {
	sharedBase := lines(nil)
	aLine := lines(map[int]string{2: "task one"})

	cases := []struct {
		name        string
		extraSeed   map[string]string
		aFiles      map[string]string
		bFiles      map[string]string
		bDel        []string
		laterFiles  map[string]string
		laterDel    []string
		wantOutcome string
		wantFiles   string
		conflictIn  []string
		wantMain    map[string]string
		absentMain  []string
	}{
		{
			name:        "target-only addition branch lacks never undone",
			bFiles:      map[string]string{"b.txt": "b\n"},
			bDel:        []string{"gone.txt"},
			laterFiles:  map[string]string{"later-only.txt": "later only\n"},
			laterDel:    []string{"gone.txt"},
			wantOutcome: landMemberParked,
			wantMain:    map[string]string{"later-only.txt": "later only\n", "shared.txt": aLine},
			absentMain:  []string{"b.txt", "gone.txt"},
		},
		{
			name:        "target deleted branch unchanged keeps deletion",
			bFiles:      map[string]string{"b.txt": "b\n"},
			laterDel:    []string{"gone.txt"},
			wantOutcome: landMemberLanded,
			wantFiles:   "b.txt",
			wantMain:    map[string]string{"shared.txt": aLine},
			absentMain:  []string{"gone.txt"},
		},
		{
			name:        "branch deleted target unchanged lands deletion",
			bFiles:      map[string]string{"b.txt": "b\n"},
			bDel:        []string{"gone.txt"},
			wantOutcome: landMemberLanded,
			wantFiles:   "b.txt gone.txt",
			absentMain:  []string{"gone.txt"},
			wantMain:    map[string]string{"shared.txt": aLine},
		},
		{
			name:        "delete/modify target modified branch deleted",
			bFiles:      map[string]string{"b.txt": "b\n"},
			bDel:        []string{"gone.txt"},
			laterFiles:  map[string]string{"gone.txt": "modified by later\n"},
			wantOutcome: landMemberParked,
			wantMain:    map[string]string{"gone.txt": "modified by later\n"},
			absentMain:  []string{"b.txt"},
		},
		{
			name:        "delete/modify target deleted branch modified",
			bFiles:      map[string]string{"gone.txt": "modified by b\n", "b.txt": "b\n"},
			laterDel:    []string{"gone.txt"},
			wantOutcome: landMemberParked,
			absentMain:  []string{"gone.txt", "b.txt"},
		},
		{
			name:        "both add same",
			bFiles:      map[string]string{"b.txt": "b\n", "both.txt": "same content\n"},
			laterFiles:  map[string]string{"both.txt": "same content\n"},
			wantOutcome: landMemberLanded,
			wantFiles:   "b.txt",
			wantMain:    map[string]string{"both.txt": "same content\n", "shared.txt": aLine},
		},
		{
			name:        "true content conflict with both delete still parks",
			extraSeed:   map[string]string{"conflict.txt": sharedBase},
			aFiles:      map[string]string{"dep.txt": "dep by A\n"},
			bFiles:      map[string]string{"b.txt": "b\n", "conflict.txt": lines(map[int]string{4: "b four"})},
			bDel:        []string{"gone.txt"},
			laterFiles:  map[string]string{"conflict.txt": lines(map[int]string{4: "later four"})},
			laterDel:    []string{"gone.txt"},
			wantOutcome: landMemberParked,
			wantMain:    map[string]string{"conflict.txt": lines(map[int]string{4: "later four"})},
			absentMain:  []string{"b.txt"},
		},
		{
			name:        "true content conflict alone still conflicts with its file",
			extraSeed:   map[string]string{"conflict.txt": sharedBase},
			aFiles:      map[string]string{"dep.txt": "dep by A\n"},
			bFiles:      map[string]string{"b.txt": "b\n", "conflict.txt": lines(map[int]string{4: "b four"})},
			laterFiles:  map[string]string{"conflict.txt": lines(map[int]string{4: "later four"})},
			wantOutcome: landMemberConflict,
			conflictIn:  []string{"conflict.txt"},
			wantMain:    map[string]string{"conflict.txt": lines(map[int]string{4: "later four"})},
			absentMain:  []string{"b.txt"},
		},
		{
			name:        "overlap rule still wins before aggressive merge",
			bFiles:      map[string]string{"b.txt": "b\n", "shared.txt": lines(map[int]string{2: "task one", 8: "b eight"})},
			bDel:        []string{"gone.txt"},
			laterFiles:  map[string]string{"shared.txt": lines(map[int]string{2: "later two", 8: "later eight"})},
			laterDel:    []string{"gone.txt"},
			wantOutcome: landMemberParked,
			wantMain:    map[string]string{"shared.txt": lines(map[int]string{2: "later two", 8: "later eight"})},
			absentMain:  []string{"b.txt"},
		},
	}
	for _, c := range cases {
		for _, f := range putBackForms {
			t.Run(c.name+"/"+f.name, func(t *testing.T) {
				remote := newRemote(t)
				pushToMain(t, remote, "gone.txt", "gone\n")
				pushToMain(t, remote, "shared.txt", sharedBase)
				for name, content := range c.extraSeed {
					pushToMain(t, remote, name, content)
				}
				aFiles := c.aFiles
				if aFiles == nil {
					aFiles = map[string]string{"shared.txt": aLine}
				}
				a := batchMember(t, remote, 1, "main", nil, aFiles)
				b := batchMember(t, remote, 2, a.Branch, []int64{1}, c.bFiles)
				if len(c.bDel) > 0 {
					deleteOnBranch(t, remote, &b, c.bDel...)
				}
				landTrailered(t, remote, 1, a.Branch+"@"+a.ApprovedHead, aFiles, f.prune, a.Branch)
				before := remoteBranchCommit(t, remote, "main")
				if len(c.laterFiles) > 0 || len(c.laterDel) > 0 {
					before = commitOnMain(t, remote, c.laterFiles, c.laterDel...)
				}
				if f.onMain {
					b.BaseRef, b.Deps = "main", nil
				}

				runOnce := func() map[int64]landMemberJSON {
					r, dir := batchRun(t, remote, engine.GateAuto, "", b)
					settled, errMsg, _ := batchLoop(r, dir)
					if errMsg != "" {
						t.Fatalf("the batch stopped: %s", errMsg)
					}
					return settled
				}
				settled := runOnce()
				out := settled[2]
				if out.Outcome != c.wantOutcome {
					t.Fatalf("outcome = %s (%s), want %s", out.Outcome, out.Reason, c.wantOutcome)
				}
				bare := strings.TrimPrefix(remote, "file://")
				if c.wantOutcome != landMemberLanded {
					if got := remoteBranchCommit(t, remote, "main"); got != before {
						t.Fatalf("main moved on %s: %s, want %s", out.Outcome, got, before)
					}
					if c.wantOutcome == landMemberConflict {
						if got := out.Record.ConflictFiles; !slices.Equal(got, c.conflictIn) {
							t.Errorf("conflict files = %v, want %v", got, c.conflictIn)
						}
					} else if !strings.Contains(out.Reason, "no longer applies") {
						t.Errorf("parked reason = %q, want git's 'no longer applies'", out.Reason)
					}
					// A retry without resolving fails the same way and moves nothing.
					retry := runOnce()[2]
					if retry.Outcome != out.Outcome {
						t.Errorf("retry outcome = %s (%s), want %s", retry.Outcome, retry.Reason, out.Outcome)
					}
					if out.Outcome == landMemberConflict && !slices.Equal(retry.Record.ConflictFiles, c.conflictIn) {
						t.Errorf("retry conflict files = %v, want %v", retry.Record.ConflictFiles, c.conflictIn)
					}
					if got := remoteBranchCommit(t, remote, "main"); got != before {
						t.Errorf("main moved on the retry: %s, want %s", got, before)
					}
				} else {
					commit := out.Record.Commit
					files := strings.Fields(git(t, "", "--git-dir", bare, "diff", "--name-only", before, commit))
					wantFiles := strings.Fields(c.wantFiles)
					slices.Sort(wantFiles)
					if strings.Join(files, " ") != strings.Join(wantFiles, " ") {
						t.Errorf("the squash changes %v, want %v", files, wantFiles)
					}
				}
				for name, want := range c.wantMain {
					if got, ok := mainFileContent(t, remote, name); !ok || got != want {
						t.Errorf("main:%s = %q (present %v), want %q", name, got, ok, want)
					}
				}
				for _, name := range c.absentMain {
					if _, ok := mainFileContent(t, remote, name); ok {
						t.Errorf("%s is on main, want absent", name)
					}
				}
			})
		}
	}
}
