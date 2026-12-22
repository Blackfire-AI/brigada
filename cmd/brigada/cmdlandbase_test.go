package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func TestLandStackedAfterDependencyLandedWithoutFalseConflict(t *testing.T) {
	remote, clone, f := landFixture(t)
	if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
		t.Fatalf("land the dependency: exit %d\n%s\n%s", code, out, errs)
	}
	landed := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD"))
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "--branch", "brigada/task-2", remote, ".")
	gitIn(t, work, "fetch", "-q", clone, landed)
	writeFile(t, work, "a.txt", "alpha changed by task two\n")
	gitIn(t, work, "commit", "-qam", "task two changes a")
	gitIn(t, work, "rebase", "--onto", "FETCH_HEAD", "origin/brigada/task-1")
	gitIn(t, work, "push", "-qf", "origin", "brigada/task-2")

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}})
	if code != 0 {
		t.Fatalf("land the stacked task: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	if got := gitIn(t, clone, "show", "main:a.txt"); got != "alpha changed by task two\n" {
		t.Errorf("a.txt = %q, want task two's change", got)
	}
	if files := strings.Fields(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); strings.Join(files, " ") != "a.txt b.txt" {
		t.Errorf("the squash changes %v, want task two's files alone", files)
	}
}

func TestLandStackedAfterDependencyLandedKeepsLaterRemoval(t *testing.T) {
	remote, clone, f := landFixture(t)
	if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
		t.Fatalf("land the dependency: exit %d\n%s\n%s", code, out, errs)
	}
	landed := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD"))
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "--branch", "brigada/task-2", remote, ".")
	gitIn(t, work, "fetch", "-q", clone, landed)
	gitIn(t, work, "rebase", "--onto", "FETCH_HEAD", "origin/brigada/task-1")
	gitIn(t, work, "push", "-qf", "origin", "brigada/task-2")
	gitIn(t, clone, "rm", "-q", "a.txt")
	gitIn(t, clone, "commit", "-qm", "a later landing removes a")

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}})
	if code != 0 {
		t.Fatalf("land the stacked task: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	if files := strings.TrimSpace(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); files != "b.txt" {
		t.Errorf("the squash changes %q, want b.txt alone", files)
	}
	if gitSucceeds(context.Background(), clone, "cat-file", "-e", "HEAD:a.txt") {
		t.Error("the stacked landing brought back the file a later landing removed")
	}
}

func TestLandContinuedBranchUsesLandedTip(t *testing.T) {
	_, clone, f := landFixture(t)
	info := f.tasks[2]
	info.BaseRef = "main"
	f.tasks[2] = info
	li := f.land[2]
	li.Deps = nil
	f.land[2] = li
	if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
		t.Fatalf("land the dependency: exit %d\n%s\n%s", code, out, errs)
	}

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}})
	if code != 0 {
		t.Fatalf("land the continued branch: exit %d\n%s\n%s", code, out, errs)
	}
	if files := strings.TrimSpace(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); files != "b.txt" {
		t.Errorf("the squash changes %q, want the continued task's b.txt alone", files)
	}
}

func TestLandPrunedBaseAfterDependencyLanded(t *testing.T) {
	_, clone, f := landFixture(t)
	if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
		t.Fatalf("land the dependency: exit %d\n%s\n%s", code, out, errs)
	}
	gitIn(t, clone, "push", "-q", "origin", ":refs/heads/brigada/task-1")

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}})
	if code != 0 {
		t.Fatalf("land from the pruned base: exit %d\n%s\n%s", code, out, errs)
	}
	if files := strings.TrimSpace(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); files != "b.txt" {
		t.Errorf("the squash changes %q, want b.txt alone", files)
	}
}

func TestLandPrunedBaseRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		landed []int64
		want   string
	}{
		{name: "task not landed", want: "base branch brigada/task-1 is gone from the remote, and its task 1 has not landed here"},
		{name: "named landed without a trailer", landed: []int64{1}, want: "without the trailer the point to diff from isn't known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, clone, f := landFixture(t)
			gitIn(t, clone, "push", "-q", "origin", ":refs/heads/brigada/task-1")
			head := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD"))
			code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}, landed: tc.landed})
			if code == 0 || !strings.Contains(errs, tc.want) {
				t.Fatalf("exit %d, want a refusal containing %q\nstdout: %s\nstderr: %s", code, tc.want, out, errs)
			}
			if got := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD")); got != head {
				t.Errorf("the refusal moved HEAD: %s -> %s", head, got)
			}
		})
	}
}

func TestLandHandLandedIntermediateDoesNotRepeatItsChanges(t *testing.T) {
	remote, clone, f := landFixture(t)
	if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
		t.Fatalf("land the first task: exit %d\n%s\n%s", code, out, errs)
	}
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "--branch", "brigada/task-2", remote, ".")
	gitIn(t, work, "checkout", "-qb", "brigada/task-3")
	writeFile(t, work, "c.txt", "charlie\n")
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "task three")
	gitIn(t, work, "push", "-q", "origin", "brigada/task-3")
	f.tasks[3] = engine.TaskInfo{ID: 3, State: "done", RepoURL: remote, BaseRef: "brigada/task-2", Branch: "brigada/task-3"}
	f.land[3] = engine.TaskLandInfo{ID: 3, Title: "Add c", Class: "implement", State: "done", Approved: true, CommitMessage: "Add c", Deps: []int64{2}}
	writeFile(t, clone, "b.txt", "beta\n")
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-qm", "task two landed by hand without trailers")

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{3}, landed: []int64{2}})
	if code != 0 {
		t.Fatalf("land above the hand-landed intermediate: exit %d\n%s\n%s", code, out, errs)
	}
	if files := strings.TrimSpace(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); files != "c.txt" {
		t.Errorf("the squash changes %q, want c.txt alone", files)
	}
}

func TestLandPlainBaseWithAnotherOntoBranch(t *testing.T) {
	remote, clone, f := landFixture(t)
	oldMain := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD"))
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", remote, ".")
	gitIn(t, work, "checkout", "-qB", "main", "origin/main")
	writeFile(t, work, "base-only.txt", "the base's own commit\n")
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "move main")
	gitIn(t, work, "push", "-q", "origin", "main")
	gitIn(t, clone, "checkout", "-qb", "staging", oldMain)

	code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}, onto: "staging"})
	if code != 0 {
		t.Fatalf("land onto the older local branch: exit %d\n%s\n%s", code, out, errs)
	}
	if files := strings.TrimSpace(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")); files != "a.txt" {
		t.Errorf("the squash changes %q, want the task's a.txt alone", files)
	}
	if gitSucceeds(context.Background(), clone, "cat-file", "-e", "HEAD:base-only.txt") {
		t.Error("the squash carried the recorded base's own commit")
	}
}

func landLines(set map[int]string) string {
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

func landPutBackFixture(t *testing.T, bLine8 bool) (remote, clone string, f fakeLand) {
	t.Helper()
	remote = testsupport.NewGitRemote(t)
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", remote, ".")
	gitIn(t, work, "checkout", "-qB", "main", "origin/main")
	writeFile(t, work, "shared.txt", landLines(nil))
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "the base")
	gitIn(t, work, "push", "-q", "origin", "main")
	gitIn(t, work, "checkout", "-qb", "brigada/task-1")
	writeFile(t, work, "a.txt", "a\n")
	writeFile(t, work, "shared.txt", landLines(map[int]string{2: "task one"}))
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "task one")
	gitIn(t, work, "push", "-q", "origin", "brigada/task-1")
	gitIn(t, work, "checkout", "-qb", "brigada/task-2")
	writeFile(t, work, "b.txt", "b\n")
	if bLine8 {
		writeFile(t, work, "shared.txt", landLines(map[int]string{2: "task one", 8: "b eight"}))
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "task two")
	gitIn(t, work, "push", "-q", "origin", "brigada/task-2")
	clone = t.TempDir()
	gitIn(t, clone, "clone", "-q", remote, ".")
	gitIn(t, clone, "checkout", "-qB", "main", "origin/main")
	gitIn(t, clone, "remote", "set-head", "origin", "main")
	gitIn(t, clone, "config", "user.name", "the user")
	gitIn(t, clone, "config", "user.email", "user@example.invalid")
	f = fakeLand{
		check: "true",
		tasks: map[int64]engine.TaskInfo{
			1: {ID: 1, State: "done", RepoURL: remote, BaseRef: "main", Branch: "brigada/task-1"},
			2: {ID: 2, State: "done", RepoURL: remote, BaseRef: "brigada/task-1", Branch: "brigada/task-2"},
		},
		land: map[int64]engine.TaskLandInfo{
			1: {ID: 1, Title: "Change a", Class: "implement", State: "done", Approved: true, CommitMessage: "Change a"},
			2: {ID: 2, Title: "Change b", Class: "implement", State: "done", Approved: true, CommitMessage: "Change b", Deps: []int64{1}},
		},
	}
	return remote, clone, f
}

func TestLandStackedKeepsLaterLandingPutBacks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bLine8    bool
		putBack   bool
		wantFiles string
		wantA     bool
		wantText  string
	}{
		{name: "file deleted and line put back", putBack: true, wantFiles: "b.txt", wantText: landLines(nil)},
		{name: "file deleted alone", wantFiles: "b.txt", wantText: landLines(map[int]string{2: "task one"})},
		{name: "line put back with another line changed", bLine8: true, putBack: true, wantFiles: "b.txt shared.txt", wantA: true, wantText: landLines(map[int]string{8: "b eight"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, clone, f := landPutBackFixture(t, tc.bLine8)
			if code, out, errs := land(t, f, clone, landOptions{ids: []int64{1}}); code != 0 {
				t.Fatalf("land the dependency: exit %d\n%s\n%s", code, out, errs)
			}
			if !tc.wantA {
				gitIn(t, clone, "rm", "-q", "a.txt")
			}
			if tc.putBack {
				writeFile(t, clone, "shared.txt", landLines(nil))
				gitIn(t, clone, "add", "-A")
			}
			gitIn(t, clone, "commit", "-qm", "a later landing takes task one's change out")
			code, out, errs := land(t, f, clone, landOptions{ids: []int64{2}})
			if code != 0 {
				t.Fatalf("land the stacked task: exit %d\n%s\n%s", code, out, errs)
			}
			if files := strings.Join(strings.Fields(gitIn(t, clone, "show", "--format=", "--name-only", "HEAD")), " "); files != tc.wantFiles {
				t.Errorf("the squash changes %q, want %q", files, tc.wantFiles)
			}
			if hasA := gitSucceeds(context.Background(), clone, "cat-file", "-e", "HEAD:a.txt"); hasA != tc.wantA {
				t.Errorf("a.txt remains = %v, want %v", hasA, tc.wantA)
			}
			if got := gitIn(t, clone, "show", "HEAD:shared.txt"); got != tc.wantText {
				t.Errorf("shared.txt = %q, want %q", got, tc.wantText)
			}
		})
	}
}
