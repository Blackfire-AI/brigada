package landing

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestChooseDiffBaseLeavesIndexAndTreeUnchanged(t *testing.T) {
	dir := newRepo(t)
	aHead := taskBranch(t, dir, "brigada/task-7", "main", "task\n", map[string]string{"a.txt": "alpha\n"})
	taskBranch(t, dir, "brigada/task-8", "brigada/task-7", "", map[string]string{"b.txt": "beta\n"})
	write(t, dir, "README.md", "task\n")
	write(t, dir, "a.txt", "alpha\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task seven\n\nBrigada-Task: 7\nBrigada-Branch: brigada/task-7@"+aHead)
	write(t, dir, "other.txt", "staged by the user\n")
	git(t, dir, "add", "other.txt")
	indexBefore := git(t, dir, "ls-files", "--stage")
	statusBefore := git(t, dir, "status", "--porcelain")
	headBefore := head(t, dir)

	base, tree, err := ChooseDiffBase(context.Background(), dir, DiffBaseSpec{
		Onto:       "HEAD",
		Target:     "main",
		BranchName: "brigada/task-8",
		BranchRef:  "brigada/task-8",
		BaseName:   "brigada/task-7",
		BaseRef:    "brigada/task-7",
		BaseTask:   7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if base != "brigada/task-7" || !tree {
		t.Errorf("ChooseDiffBase = %q, tree %v; want the dependency and a tree diff", base, tree)
	}
	if got := git(t, dir, "ls-files", "--stage"); got != indexBefore {
		t.Errorf("the choice changed the index:\nbefore:\n%s\nafter:\n%s", indexBefore, got)
	}
	if got := git(t, dir, "status", "--porcelain"); got != statusBefore {
		t.Errorf("the choice changed the tree or staged state:\nbefore:\n%s\nafter:\n%s", statusBefore, got)
	}
	if got := head(t, dir); got != headBefore {
		t.Errorf("the choice moved HEAD: %s -> %s", headBefore, got)
	}
	if got := strings.TrimSpace(git(t, dir, "diff", "--cached", "--name-only")); got != "other.txt" {
		t.Errorf("the user's staged file = %q, want other.txt", got)
	}
}

func landingLines(set map[int]string) string {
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

type trivialMergeCase struct {
	aFiles      map[string]string
	bFiles      map[string]string
	bDel        []string
	mergeDel    bool
	laterFiles  map[string]string
	laterDel    []string
	pruned      bool
	continued   bool
	wantTree    bool
	wantApplies bool
	wantFiles   string
	wantMain    map[string]string
	absentAfter []string
	// wantAggressiveMergeMatchesBranch proves the aggressive three-way
	// merge of merge-base(onto, branch), onto and branch itself produces
	// branch's tree, so a tree=false verdict can only come from the
	// overlap check before it.
	wantAggressiveMergeMatchesBranch bool
}

// runTrivialMergeCase builds a bare remote and a landing clone holding
// main's history and the task refs, runs ChooseDiffBase against them and,
// when wantApplies is set, squashes the chosen diff onto main's tip.
func runTrivialMergeCase(t *testing.T, tc trivialMergeCase) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	git(t, dir, "init", "-q", "-b", "main", "--bare", remote)

	seed := filepath.Join(dir, "seed")
	git(t, dir, "clone", "-q", remote, seed)
	write(t, seed, "gone.txt", "gone\n")
	write(t, seed, "shared.txt", landingLines(nil))
	write(t, seed, "other.txt", "other base\n")
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-qm", "seed")
	git(t, seed, "push", "-q", "origin", "main")

	aFiles := tc.aFiles
	if aFiles == nil {
		aFiles = map[string]string{"shared.txt": landingLines(map[int]string{2: "task one"})}
	}
	aBranch := "brigada/task-1"
	bBranch := "brigada/task-2"
	git(t, seed, "checkout", "-q", "-b", aBranch)
	for name, content := range aFiles {
		write(t, seed, name, content)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-qm", "task one")
	aTip := strings.TrimSpace(git(t, seed, "rev-parse", "HEAD"))
	git(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+aBranch)

	if tc.mergeDel {
		git(t, seed, "checkout", "-q", "-b", "brigada/del-3", "main")
		git(t, seed, "rm", "-q", "gone.txt")
		git(t, seed, "commit", "-qm", "delete gone.txt")
		git(t, seed, "push", "-q", "origin", "HEAD:refs/heads/brigada/del-3")
	}

	git(t, seed, "checkout", "-q", "-b", bBranch, aBranch)
	for name, content := range tc.bFiles {
		write(t, seed, name, content)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-qm", "task two")
	if len(tc.bDel) > 0 {
		git(t, seed, append([]string{"rm", "-q"}, tc.bDel...)...)
		git(t, seed, "commit", "-qm", "delete in task two")
	}
	if tc.mergeDel {
		git(t, seed, "merge", "-q", "--no-ff", "-m", "merge deletion branch", "brigada/del-3")
	}
	git(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+bBranch)

	mainWork := filepath.Join(dir, "mainwork")
	git(t, dir, "clone", "-q", "--branch", "main", remote, mainWork)
	for name, content := range aFiles {
		write(t, mainWork, name, content)
	}
	git(t, mainWork, "add", "-A")
	git(t, mainWork, "commit", "-qm", "task one\n\nBrigada-Task: 1\nBrigada-Branch: "+aBranch+"@"+aTip)
	git(t, mainWork, "push", "-q", "origin", "main")
	if len(tc.laterFiles) > 0 || len(tc.laterDel) > 0 {
		for name, content := range tc.laterFiles {
			write(t, mainWork, name, content)
		}
		if len(tc.laterDel) > 0 {
			git(t, mainWork, append([]string{"rm", "-q"}, tc.laterDel...)...)
		}
		git(t, mainWork, "add", "-A")
		git(t, mainWork, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "a later landing")
		git(t, mainWork, "push", "-q", "origin", "main")
	}
	if tc.pruned {
		git(t, mainWork, "push", "-q", "origin", ":refs/heads/"+aBranch)
	}

	landDir := filepath.Join(dir, "land")
	git(t, dir, "clone", "-q", "--branch", "main", remote, landDir)
	git(t, landDir, "config", "user.name", "the user")
	git(t, landDir, "config", "user.email", "user@example.invalid")
	git(t, landDir, "fetch", "-q", "origin", "+refs/heads/brigada/*:refs/heads/brigada/*")
	git(t, landDir, "checkout", "-q", "--detach", "refs/heads/main")
	ontoSHA := strings.TrimSpace(git(t, landDir, "rev-parse", "HEAD"))

	s := DiffBaseSpec{
		Onto:                 "refs/heads/main",
		Target:               "main",
		BranchName:           bBranch,
		BranchRef:            "refs/heads/" + bBranch,
		BaseName:             aBranch,
		BaseRef:              "refs/heads/" + aBranch,
		BaseTask:             1,
		BasePruned:           tc.pruned,
		LandedTipOnPlainBase: true,
	}
	if tc.continued {
		s.BaseName, s.BaseRef, s.BaseTask = "main", "refs/heads/main", 0
	}

	base, tree, err := ChooseDiffBase(ctx, landDir, s)
	if err != nil {
		t.Fatal(err)
	}
	if tree != tc.wantTree {
		t.Fatalf("ChooseDiffBase = (%q, tree %v), want tree %v", base, tree, tc.wantTree)
	}
	if got := git(t, landDir, "status", "--porcelain"); got != "" {
		t.Errorf("ChooseDiffBase left the caller's tree or index dirty:\n%s", got)
	}
	if tc.wantAggressiveMergeMatchesBranch {
		mb := strings.TrimSpace(git(t, landDir, "merge-base", "refs/heads/main", s.BranchRef))
		idx := filepath.Join(t.TempDir(), "index")
		if _, err := indexText(ctx, landDir, idx, "read-tree", "-m", "--aggressive", mb, "refs/heads/main", s.BranchRef); err != nil {
			t.Fatalf("aggressive read-tree of the merge inputs failed: %v", err)
		}
		merged, err := indexText(ctx, landDir, idx, "write-tree")
		if err != nil {
			t.Fatal(err)
		}
		branchTree, err := indexText(ctx, landDir, idx, "rev-parse", s.BranchRef+"^{tree}")
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(merged) != strings.TrimSpace(branchTree) {
			t.Fatalf("aggressive merge tree %s != branch tree %s: the case does not isolate the overlap rule", merged, branchTree)
		}
	}
	if !tc.wantApplies {
		return
	}

	var patch []byte
	if tree {
		patch, err = TreeDiff(ctx, landDir, "refs/heads/main", bBranch, nil)
	} else {
		patch, err = Diff(ctx, landDir, base, bBranch, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	res, err := Squash(ctx, landDir, 2, "task two\n\nBrigada-Task: 2\n", patch, nil)
	if err != nil {
		t.Fatalf("squash the chosen diff onto main: %v\npatch:\n%s", err, patch)
	}
	if res.Empty {
		t.Fatal("the squash was empty, want the task's own change")
	}
	files := strings.Fields(strings.TrimSpace(git(t, landDir, "diff", "--name-only", ontoSHA, "HEAD")))
	wantFiles := strings.Fields(tc.wantFiles)
	if strings.Join(files, " ") != strings.Join(wantFiles, " ") {
		t.Errorf("the squash changes %v, want %v", files, wantFiles)
	}
	for name, want := range tc.wantMain {
		if got := git(t, landDir, "show", "HEAD:"+name); got != want {
			t.Errorf("HEAD:%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range tc.absentAfter {
		if out := strings.TrimSpace(git(t, landDir, "ls-tree", "HEAD", "--", name)); out != "" {
			t.Errorf("%s is in the squashed tree (%q), want absent", name, out)
		}
	}
}

// TestChooseDiffBaseBothDeleteTakesTreeDiff: the cases git read-tree -m
// --aggressive resolves where the merged tree equals the branch's tree
// take the tree diff on a real bare remote and its clone. Plain read-tree
// -m leaves them unmerged, so ChooseDiffBase returns tree=false on the
// unmodified code.
func TestChooseDiffBaseBothDeleteTakesTreeDiff(t *testing.T) {
	aLine := landingLines(map[int]string{2: "task one"})
	putBackShared := landingLines(map[int]string{})

	shapes := []struct {
		name string
		tc   trivialMergeCase
	}{
		{"both delete by the task itself", trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n"}, bDel: []string{"gone.txt"}, laterDel: []string{"gone.txt"},
			wantTree: true, wantApplies: true, wantFiles: "b.txt",
			wantMain: map[string]string{"shared.txt": aLine}, absentAfter: []string{"gone.txt"},
		}},
		{"both delete held through a merge", trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n"}, mergeDel: true, laterDel: []string{"gone.txt"},
			wantTree: true, wantApplies: true, wantFiles: "b.txt",
			wantMain: map[string]string{"shared.txt": aLine}, absentAfter: []string{"gone.txt"},
		}},
		{"both delete and put a line back elsewhere", trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n", "shared.txt": putBackShared}, bDel: []string{"gone.txt"},
			laterFiles: map[string]string{"shared.txt": putBackShared}, laterDel: []string{"gone.txt"},
			wantTree: true, wantApplies: true, wantFiles: "b.txt",
			wantMain: map[string]string{"shared.txt": putBackShared}, absentAfter: []string{"gone.txt"},
		}},
		{"delete/delete with independent surviving edits", trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n", "other.txt": "other by b\n"}, bDel: []string{"gone.txt"},
			laterDel: []string{"gone.txt"},
			wantTree: true, wantApplies: true, wantFiles: "b.txt other.txt",
			wantMain: map[string]string{"shared.txt": aLine, "other.txt": "other by b\n"}, absentAfter: []string{"gone.txt"},
		}},
		{"branch deletes, target unchanged", trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n"}, bDel: []string{"gone.txt"},
			wantTree: true, wantApplies: true, wantFiles: "b.txt gone.txt",
			wantMain: map[string]string{"shared.txt": aLine}, absentAfter: []string{"gone.txt"},
		}},
		{"both add same", trivialMergeCase{
			bFiles:     map[string]string{"b.txt": "b\n", "both.txt": "same content\n"},
			laterFiles: map[string]string{"both.txt": "same content\n"},
			wantTree:   true, wantApplies: true, wantFiles: "b.txt",
			wantMain: map[string]string{"both.txt": "same content\n", "shared.txt": aLine},
		}},
	}
	forms := []struct {
		name              string
		pruned, continued bool
	}{
		{"base kept", false, false},
		{"base pruned", true, false},
		{"continued, kept", false, true},
		{"continued, pruned", true, true},
	}
	for _, s := range shapes {
		for _, f := range forms {
			t.Run(s.name+"/"+f.name, func(t *testing.T) {
				tc := s.tc
				tc.pruned, tc.continued = f.pruned, f.continued
				runTrivialMergeCase(t, tc)
			})
		}
	}
}

// TestChooseDiffBaseAggressiveKeepsTheInvariants: the tree-diff choice
// still requires the merged tree to equal the branch's tree, and the
// ownPaths/depPaths overlap check still runs before the merge and wins
// even where the aggressive merge itself would resolve and equal the
// branch's tree.
func TestChooseDiffBaseAggressiveKeepsTheInvariants(t *testing.T) {
	sharedBase := landingLines(nil)
	aLine := landingLines(map[int]string{2: "task one"})

	t.Run("target deleted branch unchanged never restored", func(t *testing.T) {
		runTrivialMergeCase(t, trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n"}, laterDel: []string{"gone.txt"},
			wantTree: false, wantApplies: true, wantFiles: "b.txt",
			wantMain: map[string]string{"shared.txt": aLine}, absentAfter: []string{"gone.txt"},
		})
	})

	t.Run("target only edit branch lacks is not undone", func(t *testing.T) {
		runTrivialMergeCase(t, trivialMergeCase{
			bFiles: map[string]string{"b.txt": "b\n"}, bDel: []string{"gone.txt"},
			laterFiles: map[string]string{"later-only.txt": "later only\n"},
			wantTree:   false, wantApplies: false,
		})
	})

	t.Run("overlap wins before the merge", func(t *testing.T) {
		// onto reverts shared.txt line 2 to mb's text while branch adds
		// line 8 on top of A's line 2 and both delete gone.txt: an
		// aggressive 3-way merge would take branch's shared.txt whole
		// and equal branch's tree, bringing A's line 2 back. Only the
		// overlap check before it refuses the tree diff.
		runTrivialMergeCase(t, trivialMergeCase{
			bFiles:     map[string]string{"b.txt": "b\n", "shared.txt": landingLines(map[int]string{2: "task one", 8: "b eight"})},
			bDel:       []string{"gone.txt"},
			laterFiles: map[string]string{"shared.txt": sharedBase},
			laterDel:   []string{"gone.txt"},
			wantTree:   false, wantApplies: false, wantAggressiveMergeMatchesBranch: true,
		})
	})

	t.Run("overlap refused falls back to the branch's own three-dot diff", func(t *testing.T) {
		line8Back := strings.Replace(sharedBase, "line 8\n", "b eight\n", 1)
		runTrivialMergeCase(t, trivialMergeCase{
			bFiles:     map[string]string{"b.txt": "b\n", "shared.txt": landingLines(map[int]string{2: "task one", 8: "b eight"})},
			laterFiles: map[string]string{"shared.txt": sharedBase},
			wantTree:   false, wantApplies: true, wantFiles: "b.txt shared.txt",
			wantMain: map[string]string{"shared.txt": line8Back},
		})
	})
}
