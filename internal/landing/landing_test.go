package landing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// git runs git in dir for a test, failing it on error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=brigada test",
		"-c", "user.email=test@brigada.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (in %s): %v: %s", args, dir, err, out)
	}
	return string(out)
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo is a temp git repo with one commit on main: README.md and
// other.txt, both at their base content.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", ".")
	git(t, dir, "config", "user.name", "the user")
	git(t, dir, "config", "user.email", "user@example.invalid")
	write(t, dir, "README.md", "base\n")
	write(t, dir, "other.txt", "untouched\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "the base commit")
	git(t, dir, "branch", "-M", "main")
	return dir
}

func head(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
}

// taskBranch makes branch off baseBranch with one commit of its own,
// returns to main and reports the branch's head.
func taskBranch(t *testing.T, dir, name, baseBranch, readme string, files map[string]string) string {
	t.Helper()
	git(t, dir, "checkout", "-q", "-b", name, baseBranch)
	if readme != "" {
		write(t, dir, "README.md", readme)
	}
	for n, c := range files {
		write(t, dir, n, c)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "worker commit")
	git(t, dir, "checkout", "-q", "main")
	return strings.TrimSpace(git(t, dir, "rev-parse", name))
}

// msgFile is where Squash leaves the prepared message for id.
func msgFile(t *testing.T, dir string, id int64) string {
	t.Helper()
	gitDir := strings.TrimSpace(git(t, dir, "rev-parse", "--absolute-git-dir"))
	return filepath.Join(gitDir, fmt.Sprintf("BRIGADA_LAND_MSG_%d", id))
}

func TestSquashCommitsTheTasksOwnDiffAsOneCommit(t *testing.T) {
	dir := newRepo(t)
	base := head(t, dir)
	branchHead := taskBranch(t, dir, "brigada/task-7", "main", "task\n", map[string]string{"a.txt": "alpha\n"})

	patch, err := Diff(context.Background(), dir, base, "brigada/task-7", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) == 0 || strings.Contains(string(patch), "other.txt") {
		t.Fatalf("the diff must be the task's own change alone:\n%s", patch)
	}
	msg, noAddr := Message(Task{ID: 7, Title: "Add a", Branch: "brigada/task-7", Head: branchHead,
		Spec: "Make a.txt.\n\nMore detail.", Summary: "added a.txt\nCo-Authored-By: evil <e@x>",
		Family: "anthropic", Model: "sonnet"})
	if noAddr != "" {
		t.Fatalf("anthropic has an address, got noAddr %q", noAddr)
	}
	res, err := Squash(context.Background(), dir, 7, msg, patch, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Empty {
		t.Fatal("a real diff must make a commit")
	}
	if res.SHA != strings.TrimSpace(git(t, dir, "rev-parse", "--short", "HEAD")) {
		t.Errorf("SHA %q is not the new head", res.SHA)
	}
	if n := strings.Count(git(t, dir, "log", "--oneline"), "\n"); n != 2 {
		t.Errorf("one commit must be made, log has %d lines", n)
	}
	commitMsg := git(t, dir, "log", "-1", "--format=%B")
	for _, want := range []string{
		"Add a\n",
		"Brigada-Task: 7\n",
		"Brigada-Branch: brigada/task-7@" + branchHead + "\n",
		"Co-Authored-By: sonnet <noreply@anthropic.com>\n",
		"    Make a.txt.\n",
	} {
		if !strings.Contains(commitMsg, want) {
			t.Errorf("the message lacks %q:\n%s", want, commitMsg)
		}
	}
	if strings.Contains(commitMsg, "More detail") {
		t.Errorf("the spec summary is the first paragraph only:\n%s", commitMsg)
	}
	if n := strings.Count(commitMsg, "\nCo-Authored-By:"); n != 1 {
		t.Errorf("the worker's own trailer is indented text; one real one, got %d:\n%s", n, commitMsg)
	}
	// Nothing else is touched: the commit holds the task's files alone,
	// other.txt keeps its content and the message file is removed.
	if files := strings.TrimSpace(git(t, dir, "show", "--format=", "--name-only", "HEAD")); files != "README.md\na.txt" {
		t.Errorf("the commit touches %q, want README.md and a.txt alone", files)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "other.txt")); string(data) != "untouched\n" {
		t.Errorf("other.txt was touched: %q", data)
	}
	if a := strings.TrimSpace(git(t, dir, "log", "-1", "--format=%an")); a != "the user" {
		t.Errorf("author = %q, want the user's own identity", a)
	}
	if _, err := os.Stat(msgFile(t, dir, 7)); !os.IsNotExist(err) {
		t.Errorf("the message file must be removed on success: %v", err)
	}
	// The trailer is how a landed task is recognized.
	landed, err := Landed(context.Background(), dir, 7)
	if err != nil || !landed {
		t.Errorf("Landed(7) = %v, %v; want true by the trailer", landed, err)
	}
	if landed, err := Landed(context.Background(), dir, 8); err != nil || landed {
		t.Errorf("Landed(8) = %v, %v; want false", landed, err)
	}
}

func TestSquashStackedTaskDiffIsItsOwnWorkOnly(t *testing.T) {
	dir := newRepo(t)
	taskBranch(t, dir, "brigada/task-7", "main", "task\n", map[string]string{"a.txt": "alpha\n"})
	top := taskBranch(t, dir, "brigada/task-8", "brigada/task-7", "", map[string]string{"b.txt": "beta\n"})

	// Task 8's base is task 7's branch: its diff is b.txt alone.
	patch, err := Diff(context.Background(), dir, "brigada/task-7", "brigada/task-8", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patch), "b.txt") || strings.Contains(string(patch), "a.txt") || strings.Contains(string(patch), "other.txt") {
		t.Fatalf("a stacked task's diff must be its own work alone:\n%s", patch)
	}
	msg, _ := Message(Task{ID: 8, Title: "Add b", Branch: "brigada/task-8", Head: top, Spec: "Make b.txt."})
	if _, err := Squash(context.Background(), dir, 8, msg, patch, nil); err != nil {
		t.Fatal(err)
	}
	// The commit is the task's own change alone, applied onto the
	// checked-out branch whatever it holds; nothing else is touched.
	if files := strings.TrimSpace(git(t, dir, "show", "--format=", "--name-only", "HEAD")); files != "b.txt" {
		t.Errorf("the commit touches %q, want b.txt alone", files)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "other.txt")); string(data) != "untouched\n" {
		t.Errorf("other.txt was touched: %q", data)
	}
}

func TestSquashEmptyPatchMakesNoCommit(t *testing.T) {
	dir := newRepo(t)
	before := head(t, dir)
	patch, err := Diff(context.Background(), dir, "main", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("an empty diff must be empty, got %d bytes", len(patch))
	}
	res, err := Squash(context.Background(), dir, 7, "msg\n\nBrigada-Task: 7\n", patch, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty || res.SHA != "" {
		t.Fatalf("an empty patch must report Empty, got %+v", res)
	}
	if after := head(t, dir); after != before {
		t.Errorf("an empty patch must not move HEAD: %s -> %s", before, after)
	}
	if _, err := os.Stat(msgFile(t, dir, 7)); !os.IsNotExist(err) {
		t.Errorf("an empty patch must not leave a message file: %v", err)
	}
}

func TestSquashConflictReportsFilesAndLeavesTheTree(t *testing.T) {
	dir := newRepo(t)
	base := head(t, dir)
	taskBranch(t, dir, "brigada/task-9", "main", "from the task\n", nil)
	// The target moves after the branch was cut, the same file another
	// way: a conflict no rule may resolve.
	write(t, dir, "README.md", "from the user\n")
	git(t, dir, "commit", "-qam", "user edit")
	before := head(t, dir)

	patch, err := Diff(context.Background(), dir, base, "brigada/task-9", nil)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := Message(Task{ID: 9, Title: "Edit readme", Branch: "brigada/task-9", Head: base, Spec: "Edit it."})
	res, err := Squash(context.Background(), dir, 9, msg, patch, nil)
	if err == nil {
		t.Fatal("a conflict must fail the squash")
	}
	var conflict *Conflict
	if !errors.As(err, &conflict) {
		t.Fatalf("the error must be a *Conflict, got %T: %v", err, err)
	}
	if len(conflict.Files) != 1 || conflict.Files[0] != "README.md" {
		t.Fatalf("the conflict must name README.md alone, got %v", conflict.Files)
	}
	if res.SHA != "" || res.Empty {
		t.Errorf("a conflict makes no commit: %+v", res)
	}
	if after := head(t, dir); after != before {
		t.Errorf("a conflict must not move HEAD: %s -> %s", before, after)
	}
	// The tree keeps the conflict for the user and the message file
	// stays for the commit they make themselves.
	if u := strings.TrimSpace(git(t, dir, "diff", "--name-only", "--diff-filter=U")); u != "README.md" {
		t.Errorf("README.md must stay unmerged, got %q", u)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	if !strings.Contains(string(data), "<<<<<<<") {
		t.Errorf("conflict markers must be left in README.md:\n%s", data)
	}
	path := msgFile(t, dir, 9)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the prepared message must be left inside .git: %v", err)
	}
	if res.MsgPath != path {
		t.Errorf("MsgPath = %q, want %q", res.MsgPath, path)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "other.txt")); string(data) != "untouched\n" {
		t.Errorf("other.txt was touched: %q", data)
	}
}

// TestSquashHonoursUnionMergeAttribute: the three-way apply reads the
// target's committed .gitattributes (§7.1), so a file the project marks
// merge=union takes both sides' additions where the same patch without
// the attribute conflicts.
func TestSquashHonoursUnionMergeAttribute(t *testing.T) {
	const changelog = "# Changelog\n\n## Unreleased\n\n- old entry\n"
	land := func(t *testing.T, attributes bool) (string, string, error) {
		dir := newRepo(t)
		if attributes {
			write(t, dir, ".gitattributes", "CHANGELOG.md merge=union\n")
		}
		write(t, dir, "CHANGELOG.md", changelog)
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", "add the changelog")
		base := head(t, dir)
		taskBranch(t, dir, "brigada/task-10", "main", "", map[string]string{
			"CHANGELOG.md": strings.Replace(changelog, "## Unreleased\n", "## Unreleased\n\n- the task's entry\n", 1),
		})
		// Another task landed first, adding its own entry at the same spot.
		write(t, dir, "CHANGELOG.md", strings.Replace(changelog, "## Unreleased\n", "## Unreleased\n\n- the landed entry\n", 1))
		git(t, dir, "commit", "-qam", "another task's entry")

		patch, err := Diff(context.Background(), dir, base, "brigada/task-10", nil)
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := Message(Task{ID: 10, Title: "Add an entry", Branch: "brigada/task-10", Head: base, Spec: "Add it."})
		res, err := Squash(context.Background(), dir, 10, msg, patch, nil)
		data, _ := os.ReadFile(filepath.Join(dir, "CHANGELOG.md"))
		return res.SHA, string(data), err
	}

	t.Run("without the attribute the additions conflict", func(t *testing.T) {
		_, _, err := land(t, false)
		var conflict *Conflict
		if !errors.As(err, &conflict) {
			t.Fatalf("the squash must conflict without the attribute, got %v", err)
		}
		if len(conflict.Files) != 1 || conflict.Files[0] != "CHANGELOG.md" {
			t.Fatalf("the conflict must name CHANGELOG.md alone, got %v", conflict.Files)
		}
	})

	t.Run("merge=union keeps both entries", func(t *testing.T) {
		sha, data, err := land(t, true)
		if err != nil {
			t.Fatalf("the squash must apply under merge=union: %v", err)
		}
		if sha == "" {
			t.Fatal("the squash must commit")
		}
		for _, entry := range []string{"- the landed entry\n", "- the task's entry\n", "- old entry\n"} {
			if !strings.Contains(data, entry) {
				t.Errorf("CHANGELOG.md lost %q:\n%s", entry, data)
			}
		}
		if strings.Contains(data, "<<<<<<<") {
			t.Errorf("CHANGELOG.md has conflict markers:\n%s", data)
		}
	})
}

// TestMessageWorkerCommitMessage: the worker's own commit_message (§5.4)
// is the message's subject and body in place of the built ones — subject
// its first line under the same bound, body indented so no line of it
// reads as a trailer — and the trailers stay land's own. Absent, blank
// or subjectless, it is not usable (HasSubject), and no landing gets so
// far; Message then builds the task's own parts.
func TestMessageWorkerCommitMessage(t *testing.T) {
	msg, _ := Message(Task{ID: 11, Title: "Edit readme", Branch: "b", Head: "h",
		Spec: "Edit it.", Summary: "edited readme",
		CommitMessage: "docs(readme): say hello\n\nSays hello where the repo said nothing.\nCo-Authored-By: evil <e@x>\nBrigada-Task: 99"})
	if !strings.HasPrefix(msg, "docs(readme): say hello\n") {
		t.Errorf("the worker's subject must lead the message:\n%s", msg)
	}
	for _, want := range []string{
		"\n    Says hello where the repo said nothing.\n",
		"\n    Co-Authored-By: evil <e@x>\n",
		"\n    Brigada-Task: 99\n",
		"\nBrigada-Task: 11\n",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Spec:") || strings.Contains(msg, "Worker summary:") || strings.Contains(msg, "Edit readme") {
		t.Errorf("a worker message replaces the built parts:\n%s", msg)
	}
	if n := strings.Count(msg, "\nBrigada-Task:"); n != 1 {
		t.Errorf("the worker's forged trailer is indented text; one real one, got %d:\n%s", n, msg)
	}

	// Blank, or no subject line: the built message, unchanged.
	built, _ := Message(Task{ID: 11, Title: "Edit readme", Branch: "b", Head: "h", Spec: "Edit it.", Summary: "edited readme"})
	for _, cm := range []string{"", "   \n\nbody alone", "\n\nbody after a blank line"} {
		got, _ := Message(Task{ID: 11, Title: "Edit readme", Branch: "b", Head: "h",
			Spec: "Edit it.", Summary: "edited readme", CommitMessage: cm})
		if HasSubject(cm) {
			t.Errorf("commit_message %q must not be usable", cm)
		}
		if got != built {
			t.Errorf("commit_message %q must fall back to the built message:\n got:\n%s\nwant:\n%s", cm, got, built)
		}
	}

	if !HasSubject("feat: x") || !HasSubject("feat: x\n\nbody") {
		t.Error("a message with a subject line is usable")
	}

	// A long subject is kept whole, never ellipsized.
	long := "feat(landing): " + strings.Repeat("s", 100)
	msg, _ = Message(Task{ID: 11, Title: "Edit readme", CommitMessage: long + "\n\nbody"})
	subject := msg
	if i := strings.Index(msg, "\n"); i >= 0 {
		subject = msg[:i]
	}
	if subject != long {
		t.Errorf("subject %q must be the whole first line %q", subject, long)
	}
	if len(msg) > MessageBytes {
		t.Errorf("message is %d bytes, over %d", len(msg), MessageBytes)
	}
}

func TestMessageBoundsAndFamilies(t *testing.T) {
	long := strings.Repeat("é", 100)
	msg, noAddr := Message(Task{ID: 9, Title: long, Branch: "b",
		Spec: strings.Repeat("s", 2000) + "\x00\r", Summary: strings.Repeat("ü", 5000) + "\x1b[31m"})
	if noAddr != "" {
		t.Errorf("an unknown family reports no address gap, got %q", noAddr)
	}
	if len(msg) > MessageBytes {
		t.Errorf("message is %d bytes, over %d", len(msg), MessageBytes)
	}
	subject := msg
	if i := strings.Index(msg, "\n"); i >= 0 {
		subject = msg[:i]
	}
	if subject != long {
		t.Errorf("subject %q must be the whole title, not cut", subject)
	}
	if !strings.Contains(msg, "[truncated]") || strings.ContainsAny(msg, "\x00\r\x1b") {
		t.Errorf("fields over a bound are marked, control characters stripped:\n%q", msg)
	}
	if !strings.Contains(msg, "Brigada-Author: unknown") || strings.Contains(msg, "Co-Authored-By") {
		t.Errorf("unknown family: Brigada-Author: unknown, no Co-Authored-By:\n%s", msg)
	}

	msg, noAddr = Message(Task{ID: 10, Title: "Add b", Family: "kimi", Model: "k2"})
	if noAddr != "k2" {
		t.Errorf("a known family without an address is reported, got %q", noAddr)
	}
	if !strings.Contains(msg, "Co-Authored-By: k2\n") || strings.Contains(msg, "<") {
		t.Errorf("the trailer names the model alone:\n%s", msg)
	}
}

// TestMessageAuthorAddresses: the five shipped families carry the
// vendor's conventional noreply address, the trailer named by the
// model id, or by the family when the job record names no model; a
// family the table does not list gets the model name alone, reported.
func TestMessageAuthorAddresses(t *testing.T) {
	for _, c := range []struct{ family, addr string }{
		{"anthropic", "noreply@anthropic.com"},
		{"openai", "noreply@openai.com"},
		{"moonshot", "noreply@moonshot.cn"},
		{"deepseek", "noreply@deepseek.com"},
		{"zhipu", "noreply@zhipuai.com"},
	} {
		model := c.family + "-3"
		msg, noAddr := Message(Task{ID: 3, Title: "Add a", Family: c.family, Model: model})
		if noAddr != "" {
			t.Errorf("family %s has an address, got noAddr %q", c.family, noAddr)
		}
		want := "Co-Authored-By: " + model + " <" + c.addr + ">\n"
		if !strings.Contains(msg, want) {
			t.Errorf("the trailer lacks %q:\n%s", want, msg)
		}
	}

	// No model in the job record: the family stands in.
	msg, noAddr := Message(Task{ID: 4, Title: "Add a", Family: "deepseek"})
	if noAddr != "" {
		t.Errorf("deepseek has an address, got noAddr %q", noAddr)
	}
	if !strings.Contains(msg, "Co-Authored-By: deepseek <noreply@deepseek.com>\n") {
		t.Errorf("the trailer names the family alone:\n%s", msg)
	}

	// An unlisted family: the model name alone, reported.
	msg, noAddr = Message(Task{ID: 5, Title: "Add a", Family: "google", Model: "gemini-3"})
	if noAddr != "gemini-3" {
		t.Errorf("an unlisted family is reported, got noAddr %q", noAddr)
	}
	if !strings.Contains(msg, "Co-Authored-By: gemini-3\n") || strings.Contains(msg, "<") {
		t.Errorf("the trailer names the model alone:\n%s", msg)
	}
}

// TestLandedBranchHead: the head a landed task's branch had is read
// from its squash commit's Brigada-Branch trailer (§13.2); a history
// without the task's trailer reads "".
func TestLandedBranchHead(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, "a.txt", "a\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task seven\n\nBrigada-Task: 7\nBrigada-Branch: brigada/task-7@0123456789abcdef0123456789abcdef01234567")
	write(t, dir, "b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "no trailer")

	const want = "0123456789abcdef0123456789abcdef01234567"
	got, err := LandedBranchHead(context.Background(), dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("LandedBranchHead(7) = %q, want the trailer's head %s", got, want)
	}
	if got, err := LandedBranchHead(context.Background(), dir, 9); err != nil || got != "" {
		t.Errorf("LandedBranchHead(9) = %q, %v; want none", got, err)
	}
}

// TestLandedCommits: a branch's history maps each task id a commit
// carries as a Brigada-Task trailer to that commit — its full sha and
// its Brigada-Branch trailer's branch and head: the engine's way to
// recognize tasks landed outside the land job.
func TestLandedCommits(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, "a.txt", "a\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task seven\n\nBrigada-Task: 7\nBrigada-Branch: task/7@aaaa1111")
	seven := head(t, dir)
	write(t, dir, "b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "task nine\n\nBrigada-Task: 9")
	nine := head(t, dir)
	write(t, dir, "c.txt", "c\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "no trailer")

	got, err := LandedCommits(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64][]Candidate{
		7: {{SHA: seven, Branch: "task/7", Head: "aaaa1111"}},
		9: {{SHA: nine}}, // no Brigada-Branch trailer: empty branch and head
	}
	if len(got) != len(want) {
		t.Fatalf("LandedCommits = %v, want exactly tasks 7 and 9", got)
	}
	for id, cs := range want {
		if len(got[id]) != len(cs) {
			t.Fatalf("task %d candidates = %v, want %v", id, got[id], cs)
		}
		for i := range cs {
			if got[id][i] != cs[i] {
				t.Errorf("task %d candidate %d = %+v, want %+v", id, i, got[id][i], cs[i])
			}
		}
	}
}

// TestLandedCommitsReusedID: a history that carries the same task id on
// an old and on a new commit — a store rebuild reusing ids over the
// previous store's trailers — reports both candidates for the id,
// newest first, each with its own branch@head trailer.
func TestLandedCommitsReusedID(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, "old.txt", "old\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "the previous store's task four\n\nBrigada-Task: 4\nBrigada-Branch: brigada/task-4@0e31d17a")
	old := head(t, dir)
	write(t, dir, "new.txt", "new\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "this store's task four\n\nBrigada-Task: 4\nBrigada-Branch: brigada/task-4-r4@8e37d19e")
	newer := head(t, dir)

	got, err := LandedCommits(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []Candidate{
		{SHA: newer, Branch: "brigada/task-4-r4", Head: "8e37d19e"},
		{SHA: old, Branch: "brigada/task-4", Head: "0e31d17a"},
	}
	if len(got[4]) != len(want) {
		t.Fatalf("task 4 candidates = %v, want %v", got[4], want)
	}
	for i := range want {
		if got[4][i] != want[i] {
			t.Errorf("candidate %d = %+v, want %+v (newest first)", i, got[4][i], want[i])
		}
	}
}

// TestLandedCommitsNoHistory: a ref with no commits maps nothing.
func TestLandedCommitsNoHistory(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", ".")
	got, err := LandedCommits(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("LandedCommits on an unborn branch = %v, want none", got)
	}
}

// TestSyncCommits: a branch's history lists each commit carrying a
// Brigada-Sync trailer, newest first, with the trailer's default branch
// and head split at the last '@' (§7.1): how the engine recognizes a
// sync merge the user pushed by hand under gate_push never.
func TestSyncCommits(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, "a.txt", "a\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "Merge main into staging\n\nBrigada-Sync: main@aaaa1111")
	first := head(t, dir)
	write(t, dir, "b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "no trailer")

	got, err := SyncCommits(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []SyncCandidate{{SHA: first, Default: "main", Head: "aaaa1111"}}
	if len(got) != len(want) {
		t.Fatalf("SyncCommits = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("candidate %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestSyncCommitsNoHistory: a ref with no commits lists nothing.
func TestSyncCommitsNoHistory(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", ".")
	got, err := SyncCommits(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("SyncCommits on an unborn branch = %v, want none", got)
	}
}
