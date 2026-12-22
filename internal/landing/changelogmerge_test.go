package landing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type changelogEntries struct {
	d, e, ePrime, landed string
}

// repoAttributes reads the repository's own .gitattributes and refuses a
// CHANGELOG.md line that still asks git for a union merge.
func repoAttributes(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", ".gitattributes")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if strings.TrimPrefix(fields[0], "/") != "CHANGELOG.md" {
			continue
		}
		for _, attr := range fields[1:] {
			if attr == "merge=union" {
				t.Fatalf("%s:%d: CHANGELOG.md must not take union merge: %s", path, i+1, trimmed)
			}
		}
	}
	return text
}

// countLine counts how many times want appears as a whole line of lines.
func countLine(lines []string, want string) int {
	n := 0
	for _, line := range lines {
		if line == want {
			n++
		}
	}
	return n
}

func checkChangelogLines(t *testing.T, text string, want map[string]int) {
	t.Helper()
	lines := strings.Split(text, "\n")
	for line, n := range want {
		if got := countLine(lines, line); got != n {
			t.Errorf("CHANGELOG.md holds %q %d times, want %d:\n%s", line, got, n, text)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "<<<<<<<") || line == "=======" || strings.HasPrefix(line, ">>>>>>>") {
			t.Errorf("CHANGELOG.md holds a conflict marker %q:\n%s", line, text)
		}
	}
}

func TestSquashEditedEntryConflictsInsteadOfUniting(t *testing.T) {
	const changelogHead = "# Changelog\n\n## [Unreleased]\n\n"
	setup := func(t *testing.T, attributes string) (string, string, changelogEntries) {
		t.Helper()
		entries := changelogEntries{
			d:      "- document the changelog conflict rule for workers.",
			e:      "- drop union merge for the changelog. An edited entry replaces its predecessor.",
			ePrime: "- drop union merge for the changelog. An edited entry replaces its predecessor. A colliding landing conflicts at squash.",
			landed: "- record the changelog cleanup in the Unreleased section.",
		}
		dir := newRepo(t)
		write(t, dir, ".gitattributes", attributes)
		write(t, dir, "CHANGELOG.md", changelogHead+entries.d+"\n"+entries.e+"\n")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", "add the changelog")
		base := head(t, dir)
		taskBranch(t, dir, "brigada/task-20", "main", "", map[string]string{
			"CHANGELOG.md": changelogHead + entries.d + "\n" + entries.ePrime + "\n",
		})
		// Another landing adds its entry on the line directly above E.
		write(t, dir, "CHANGELOG.md", changelogHead+entries.d+"\n"+entries.landed+"\n"+entries.e+"\n")
		git(t, dir, "commit", "-qam", "another task's entry")
		return dir, base, entries
	}

	t.Run("repository attributes conflict on an edited entry", func(t *testing.T) {
		dir, base, _ := setup(t, repoAttributes(t))
		moved := head(t, dir)
		patch, err := Diff(context.Background(), dir, base, "brigada/task-20", nil)
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := Message(Task{ID: 20, Title: "Replace an entry", Branch: "brigada/task-20", Head: base, Spec: "Replace the entry."})
		res, err := Squash(context.Background(), dir, 20, msg, patch, nil)
		var conflict *Conflict
		if !errors.As(err, &conflict) {
			t.Fatalf("the squash must conflict without union merge, got %v", err)
		}
		if len(conflict.Files) != 1 || conflict.Files[0] != "CHANGELOG.md" {
			t.Fatalf("the conflict must name CHANGELOG.md alone, got %v", conflict.Files)
		}
		if res.SHA != "" {
			t.Errorf("a conflict makes no commit, got %+v", res)
		}
		if got := head(t, dir); got != moved {
			t.Errorf("main must stay at the other landing's head %s, got %s", moved, got)
		}
	})

	t.Run("merge=union unites the old and new entry", func(t *testing.T) {
		dir, base, entries := setup(t, "CHANGELOG.md merge=union\n")
		patch, err := Diff(context.Background(), dir, base, "brigada/task-20", nil)
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := Message(Task{ID: 20, Title: "Replace an entry", Branch: "brigada/task-20", Head: base, Spec: "Replace the entry."})
		res, err := Squash(context.Background(), dir, 20, msg, patch, nil)
		if err != nil {
			t.Fatalf("the squash must apply under merge=union: %v", err)
		}
		if res.SHA == "" {
			t.Fatal("the squash must commit")
		}
		data, err := os.ReadFile(filepath.Join(dir, "CHANGELOG.md"))
		if err != nil {
			t.Fatal(err)
		}
		checkChangelogLines(t, string(data), map[string]int{
			entries.d:      1,
			entries.landed: 1,
			entries.e:      1,
			entries.ePrime: 1,
		})
	})

	t.Run("resolved branch squashes cleanly keeping the new entry alone", func(t *testing.T) {
		dir, _, entries := setup(t, repoAttributes(t))
		moved := head(t, dir)
		resolved := changelogHead + entries.d + "\n" + entries.landed + "\n" + entries.ePrime + "\n"
		resolveHead := taskBranch(t, dir, "brigada/task-21", "main", "", map[string]string{
			"CHANGELOG.md": resolved,
		})
		patch, err := Diff(context.Background(), dir, moved, "brigada/task-21", nil)
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := Message(Task{ID: 21, Title: "Resolve the changelog conflict", Branch: "brigada/task-21", Head: resolveHead, Spec: "Keep the edited entry alone."})
		res, err := Squash(context.Background(), dir, 21, msg, patch, nil)
		if err != nil {
			t.Fatalf("the resolved tree must squash cleanly: %v", err)
		}
		if res.SHA == "" {
			t.Fatal("the resolved squash must commit")
		}
		data, err := os.ReadFile(filepath.Join(dir, "CHANGELOG.md"))
		if err != nil {
			t.Fatal(err)
		}
		checkChangelogLines(t, string(data), map[string]int{
			entries.d:      1,
			entries.landed: 1,
			entries.ePrime: 1,
			entries.e:      0,
		})
	})
}
