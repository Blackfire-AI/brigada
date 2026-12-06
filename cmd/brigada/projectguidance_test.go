package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
)

func writeRepoFile(t *testing.T, rel, text string) {
	t.Helper()
	p := filepath.Join(".", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// lineWith returns the first line of out that starts with prefix.
func lineWith(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// TestProjectSetRoleInstructions: `project set instructions.<role>=` for the
// four roles, from text and from @file, the old `instructions` key still
// working, and the refusals.
func TestProjectSetRoleInstructions(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	writeRepoFile(t, "rev.md", "review rules\n")
	if code, _, stderr := run1("project", "set", "instructions.foreman=plan well", "instructions.reviewer=@rev.md", "instructions.worker=", "instructions.plan_review=pr"); code != 0 {
		t.Fatalf("set roles = %d, stderr %q", code, stderr)
	}
	if code, _, stderr := run1("project", "set", "instructions=legacy worker text"); code != 0 {
		t.Fatalf("the old instructions key = %d, stderr %q", code, stderr)
	}
	_, out, _ := run1("project", "show")
	for prefix, want := range map[string]string{
		"instructions.foreman:":     "file, file none, 9 bytes",
		"instructions.reviewer:":    "file, file none, 13 bytes",
		"instructions.worker:":      "file, file none, 18 bytes", // the old key set the worker text
		"instructions.plan_review:": "file, file none, 2 bytes",
		"instructions=":             "instructions=",
	} {
		if l := lineWith(out, prefix); !strings.Contains(l, want) {
			t.Errorf("show line %q = %q, want %q in it\n%s", prefix, l, want, out)
		}
	}
	if !strings.Contains(out, "skills: none imported") {
		t.Errorf("show has no skills line:\n%s", out)
	}

	if code, _, stderr := run1("project", "set", "instructions.boss=x"); code == 0 || !strings.Contains(stderr, "boss") {
		t.Errorf("unknown role: code %d, stderr %q", code, stderr)
	}
	if code, _, stderr := run1("project", "set", "instructions.worker="+strings.Repeat("x", 8193)); code == 0 || !strings.Contains(stderr, "8192") {
		t.Errorf("oversized role text: code %d, stderr %q", code, stderr)
	}
	if code, _, stderr := run1("project", "set", "instructions=a", "instructions.worker=b"); code == 0 || !strings.Contains(stderr, "same text") {
		t.Errorf("the old key with instructions.worker: code %d, stderr %q", code, stderr)
	}
	if code, _, stderr := run1("project", "set", "instructions.worker=a", "instructions.worker=b"); code == 0 || !strings.Contains(stderr, "twice") {
		t.Errorf("a role given twice: code %d, stderr %q", code, stderr)
	}
}

// TestProjectGuidanceChangedSinceImport: role files and skills edited,
// added or removed on disk are flagged by show and status while the stored
// snapshot (its digest) stays until a re-import.
func TestProjectGuidanceChangedSinceImport(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  worker: w.md\nskills_dir: sk\n"))
	writeRepoFile(t, "w.md", "worker rules\n")
	writeRepoFile(t, "sk/one/SKILL.md", "---\nname: one\ndescription: first\n---\nbody\n")
	writeRepoFile(t, "sk/two/SKILL.md", "---\nname: two\ndescription: second\n---\nbody\n")
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q %q", code, out, stderr)
	}
	_, base, _ := run1("project", "show")
	for _, want := range []string{"instructions.worker: file, file w.md", "changed since import false", "skill one: first", "skill two: second"} {
		if !strings.Contains(base, want) {
			t.Fatalf("show after import lacks %q:\n%s", want, base)
		}
	}
	baseWorker, baseOne := lineWith(base, "instructions.worker:"), lineWith(base, "skill one:")

	// Edit a role file and a skill, add a skill, remove a skill.
	writeRepoFile(t, "w.md", "worker rules, edited\n")
	writeRepoFile(t, "sk/one/SKILL.md", "---\nname: one\ndescription: first, reworded\n---\nbody\n")
	writeRepoFile(t, "sk/three/SKILL.md", "---\nname: three\ndescription: third\n---\nbody\n")
	if err := os.RemoveAll("sk/two"); err != nil {
		t.Fatal(err)
	}
	_, show, _ := run1("project", "show")
	for _, want := range []string{"skill one: first, sha256", "changed since import true", "skill three: added since the last import", "skill two: removed since the last import"} {
		if !strings.Contains(show, want) {
			t.Errorf("show after the edits lacks %q:\n%s", want, show)
		}
	}
	if l := lineWith(show, "instructions.worker:"); !strings.HasSuffix(l, "changed since import true") {
		t.Errorf("the edited role file is not flagged: %q", l)
	}
	// The stored snapshot is unchanged: same digest, same description.
	sha := func(l string) string {
		_, rest, _ := strings.Cut(l, "sha256 ")
		d, _, _ := strings.Cut(rest, ",")
		return d
	}
	if sha(lineWith(show, "instructions.worker:")) != sha(baseWorker) || sha(lineWith(show, "skill one:")) != sha(baseOne) {
		t.Errorf("the stored digests moved before a re-import")
	}
	_, status, _ := run1("status")
	for _, want := range []string{"instructions.worker: file w.md", "instructions.worker w.md: changed since the last import", "skill one: changed since the last import", "skill three: added since the last import", "skill two: removed since the last import"} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}

	// A re-import applies the changes and clears the flags.
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("re-import = %d %q %q", code, out, stderr)
	}
	_, after, _ := run1("project", "show")
	if strings.Contains(after, "changed since import true") || strings.Contains(after, "added since") || strings.Contains(after, "removed since") || !strings.Contains(after, "skill three: third") || strings.Contains(after, "skill two:") {
		t.Errorf("show after the re-import:\n%s", after)
	}
}

// TestProjectImportDroppedRoleKey: a role key dropped from the file's
// instructions map makes that role not configured at the next import
// (§5.9 'Three states, no hidden fallback'), reported as an applied
// change; a local override under the dropped key keeps its text and the
// import prints the conflict, as it does for a text the file carries.
func TestProjectImportDroppedRoleKey(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  foreman: f.md\n  reviewer: r.md\n"))
	writeRepoFile(t, "f.md", "foreman rules\n")
	writeRepoFile(t, "r.md", "reviewer rules\n")
	if code, _, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q", code, stderr)
	}

	// The foreman key is dropped from the map.
	write(projectFile("instructions:\n  reviewer: r.md\n"))
	code, out, stderr := run1("project", "import", "--yes")
	if code != 0 {
		t.Fatalf("re-import = %d %q %q", code, out, stderr)
	}
	if l := lineWith(out, "  instructions.foreman:"); !strings.Contains(l, "-> not configured") {
		t.Errorf("the dropped key was not reported as not configured: %q\n%s", l, out)
	}
	_, show, _ := run1("project", "show")
	if l := lineWith(show, "instructions.foreman:"); !strings.Contains(l, "not configured") {
		t.Errorf("show after the drop: %q\n%s", l, show)
	}
	if l := lineWith(show, "instructions.reviewer:"); !strings.Contains(l, "file") {
		t.Errorf("the reviewer, still named, lost its file state: %q", l)
	}

	// A local override under a dropped key survives it, as a conflict.
	if code, _, stderr := run1("project", "set", "instructions.reviewer=mine"); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	write(projectFile("approval_max_tasks: 3\n"))
	code, out, stderr = run1("project", "import", "--yes")
	if code != 0 {
		t.Fatalf("import without a map = %d %q %q", code, out, stderr)
	}
	if l := lineWith(out, "conflict: instructions.reviewer"); !strings.Contains(l, `"mine"`) || !strings.Contains(l, "not configured") {
		t.Errorf("the kept override was not shown against not configured: %q\n%s", l, out)
	}
	_, show, _ = run1("project", "show")
	if l := lineWith(show, "instructions.reviewer:"); !strings.Contains(l, "file") || !strings.Contains(l, "4 bytes") {
		t.Errorf("the local override did not stand: %q\n%s", l, show)
	}
}

// TestProjectImportSendsEveryConfiguredRole pins what the removal rides
// on (§5.9): the CLI's import request carries every role the file's
// instructions map names — no more, no fewer — so a re-import of an
// unchanged file leaves every named role imported, and only a role whose
// key the file really dropped moves to not configured.
func TestProjectImportSendsEveryConfiguredRole(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  foreman: f.md\n  reviewer: r.md\n  worker: w.md\n"))
	writeRepoFile(t, "f.md", "foreman rules\n")
	writeRepoFile(t, "r.md", "reviewer rules\n")
	writeRepoFile(t, "w.md", "worker rules\n")
	if code, _, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q", code, stderr)
	}

	// The unchanged file, imported again: every named role stays. A
	// request that carried fewer roles than the map names would move
	// the missing ones to not configured here.
	code, out, stderr := run1("project", "import", "--yes")
	if code != 0 {
		t.Fatalf("re-import = %d %q %q", code, out, stderr)
	}
	if strings.Contains(out, "-> not configured") {
		t.Errorf("an unchanged file unconfigured a role:\n%s", out)
	}
	_, show, _ := run1("project", "show")
	for _, role := range []string{"foreman", "reviewer", "worker"} {
		if l := lineWith(show, "instructions."+role+":"); !strings.Contains(l, "file, file ") {
			t.Errorf("%s lost its imported file state: %q\n%s", role, l, show)
		}
	}
}

// TestProjectRoleConflictShowsBothTexts: after the first import, a local
// override keeps its text against a different imported file, and the
// conflict prints both texts; the same file over a still-imported text
// applies. (A first import accepted with --yes replaces hand-set values,
// as it does for every setting.)
func TestProjectRoleConflictShowsBothTexts(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  worker: w.md\n  reviewer: r.md\n"))
	writeRepoFile(t, "w.md", "file worker text")
	writeRepoFile(t, "r.md", "file reviewer v1")
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("first import = %d %q %q", code, out, stderr)
	}
	if code, _, stderr := run1("project", "set", "instructions.worker=local worker text"); code != 0 {
		t.Fatalf("set = %d %q", code, stderr)
	}
	code, out, stderr := run1("project", "import", "--yes")
	if code != 0 {
		t.Fatalf("import = %d %q %q", code, out, stderr)
	}
	conflict := lineWith(out, "conflict: instructions.worker")
	if !strings.Contains(conflict, `"local worker text"`) || !strings.Contains(conflict, `"file worker text"`) {
		t.Errorf("the conflict does not show both texts: %q", conflict)
	}
	if strings.Contains(out, "conflict: instructions.reviewer") {
		t.Errorf("an unoverridden role conflicted:\n%s", out)
	}

	// A changed file over a still-imported text applies; the override stays.
	writeRepoFile(t, "r.md", "file reviewer v2")
	if code, out, stderr = run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("re-import = %d %q %q", code, out, stderr)
	}
	_, show, _ := run1("project", "show")
	if l := lineWith(show, "instructions.reviewer:"); !strings.Contains(l, "16 bytes") || !strings.Contains(l, "changed since import false") {
		t.Errorf("the changed file did not apply over the previous import: %q", l)
	}
	if l := lineWith(show, "instructions.worker:"); !strings.Contains(l, "17 bytes") {
		t.Errorf("the local override did not stand: %q", l)
	}
}

// TestProjectShowRoleStates: project show names the three states of §5.9
// — not configured for an absent key, empty by choice for an empty role
// file, the file with its size and digest otherwise — and the import
// never says an empty worker file lets the default worker text apply.
func TestProjectShowRoleStates(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  worker: empty.md\n  reviewer: rev.md\n  foreman: none.md\n"))
	writeRepoFile(t, "empty.md", "")
	writeRepoFile(t, "rev.md", "review rules\n")
	writeRepoFile(t, "none.md", "")
	code, out, stderr := run1("project", "import", "--yes")
	if code != 0 {
		t.Fatalf("import = %d %q %q", code, out, stderr)
	}
	for _, role := range []string{"worker", "foreman"} {
		l := lineWith(out, "instructions."+role+" ")
		if !strings.Contains(l, "empty by choice") || strings.Contains(l, "default worker text") {
			t.Errorf("import line for the empty %s file = %q, want empty by choice", role, l)
		}
	}

	_, show, _ := run1("project", "show")
	for prefix, want := range map[string]string{
		"instructions.worker:":      "instructions.worker: empty by choice, file empty.md",
		"instructions.foreman:":     "instructions.foreman: empty by choice, file none.md",
		"instructions.plan_review:": "instructions.plan_review: not configured, file none",
		"instructions.reviewer:":    "instructions.reviewer: file, file rev.md, 13 bytes, sha256 ",
	} {
		if l := lineWith(show, prefix); !strings.HasPrefix(l, want) {
			t.Errorf("show line %q = %q, want it to start %q\n%s", prefix, l, want, show)
		}
	}
	for _, role := range []string{"worker", "foreman", "plan_review"} {
		l := lineWith(show, "instructions."+role+":")
		if strings.Contains(l, "bytes") || strings.Contains(l, "sha256") || strings.Contains(l, "generated from") || strings.Contains(l, "edited") {
			t.Errorf("%s shows more than its state: %q", role, l)
		}
	}
}

// TestProjectShowRetroSource: `project show` prints a role text and a
// skill a landed retro stored with `(retro <commit>)` (§13.1, §14.4),
// and an imported one without it.
func TestProjectShowRetroSource(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  reviewer: rev.md\n  worker: work.md\n"))
	writeRepoFile(t, "rev.md", "review rules\n")
	writeRepoFile(t, "work.md", "work rules\n")
	writeRepoFile(t, ".brigada/skills/bugfix/SKILL.md", "---\nname: bugfix\ndescription: fix a bug\n---\nreproduce first\n")
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q %q", code, out, stderr)
	}

	// Stand in for a retro's application, which a later change builds:
	// mark the reviewer text and the skill as a retro stored them.
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	err = st.Update(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE role_instructions SET source = 'retro', settings_version = '', retro_commit = 'c0ffee1234567890' WHERE role = 'reviewer'`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE role_instructions SET source = 'generated', settings_version = '0.9.0' WHERE role = 'worker'`); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE skills SET source = 'retro', retro_commit = 'c0ffee1234567890' WHERE name = 'bugfix'`)
		return err
	})
	st.Close()
	if err != nil {
		t.Fatalf("mark the retro rows: %v", err)
	}

	_, show, _ := run1("project", "show")
	if l := lineWith(show, "instructions.reviewer:"); !strings.Contains(l, " (retro c0ffee123456)") {
		t.Errorf("reviewer line = %q, want (retro c0ffee123456)\n%s", l, show)
	}
	if l := lineWith(show, "instructions.worker:"); strings.Contains(l, "retro") || !strings.Contains(l, ", convert: brigada instructions convert worker") {
		t.Errorf("worker line = %q, want no retro mark and the convert hint (generated, on none)", l)
	}
	if l := lineWith(show, "instructions.reviewer:"); strings.Contains(l, "convert") {
		t.Errorf("reviewer line = %q, want no convert hint on a retro text", l)
	}
	if l := lineWith(show, "skill bugfix:"); !strings.Contains(l, " (retro c0ffee123456)") {
		t.Errorf("skill line = %q, want (retro c0ffee123456)\n%s", l, show)
	}
}

// TestProjectImportBehindRetro: §14.4's precedence at the client. A
// working copy without a landed retro's commit, whose files still hold
// the texts the retro replaced and which lacks the skill the retro
// added, is behind it: the import says `behind retro <commit>` per file
// and keeps the stored texts, the worker's instructions setting naming
// the retro's worker text, and status and `project show` say the same
// in place of changed since import. Once the commit is pulled the files
// are unchanged and the retro texts stay; reverting the retro and
// importing restores the old texts and removes the added skill.
func TestProjectImportBehindRetro(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	importOut := func() string {
		t.Helper()
		code, out, stderr := run1("project", "import", "--yes")
		if code != 0 {
			t.Fatalf("import = %d %q %q", code, out, stderr)
		}
		return out
	}
	settingLine := func(text string) string {
		return fmt.Sprintf("instructions=%d bytes, sha256 %s (imported ", len(text), textDigest(text)[:12])
	}

	write(projectFile("instructions:\n  reviewer: rev.md\n  worker: work.md\n"))
	writeRepoFile(t, "rev.md", "review rules\n")
	writeRepoFile(t, "work.md", "work rules\n")
	writeRepoFile(t, ".brigada/skills/bugfix/SKILL.md", "---\nname: bugfix\ndescription: fix a bug\n---\nreproduce first\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	importOut()

	// The retro's commit, on a branch this working copy has not merged:
	// it changes the two role files and bugfix and adds triage.
	git("checkout", "-q", "-b", "retro")
	writeRepoFile(t, "rev.md", "review rules\nname the failing case\n")
	writeRepoFile(t, "work.md", "work rules\nrun the package's tests\n")
	writeRepoFile(t, ".brigada/skills/bugfix/SKILL.md", "---\nname: bugfix\ndescription: fix a bug\n---\nreproduce first, then fix\n")
	writeRepoFile(t, ".brigada/skills/triage/SKILL.md", "---\nname: triage\ndescription: sort a report\n---\nread the log first\n")
	git("add", "-A")
	git("commit", "-q", "-m", "retro")
	commit := git("rev-parse", "HEAD")
	revText, err := readRoleFile(".", "reviewer", "rev.md")
	if err != nil {
		t.Fatal(err)
	}
	workText, err := readRoleFile(".", "worker", "work.md")
	if err != nil {
		t.Fatal(err)
	}
	read, err := readSkills(".", ".brigada/skills")
	if err != nil || len(read) != 2 {
		t.Fatalf("read the retro's skills: %v %+v", err, read)
	}
	skills := map[string]engine.Skill{}
	for _, sk := range read {
		skills[sk.Name] = sk
	}
	git("checkout", "-q", "-")

	// Stand in for the retro's application, which a later change builds:
	// the store holds the retro's texts with the digests they replaced.
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	err = st.Update(context.Background(), func(tx *sql.Tx) error {
		for role, text := range map[string]string{"reviewer": revText, "worker": workText} {
			if _, err := tx.Exec(`UPDATE role_instructions SET replaced_digest = digest, text = ?, digest = ?, source = 'retro', settings_version = '', retro_commit = ? WHERE role = ?`,
				text, textDigest(text), commit, role); err != nil {
				return err
			}
		}
		fix := skills["bugfix"]
		if _, err := tx.Exec(`UPDATE skills SET replaced_digest = digest, text = ?, digest = ?, tree_digest = ?, source = 'retro', retro_commit = ? WHERE name = 'bugfix'`,
			fix.Text, fix.Digest, fix.TreeDigest, commit); err != nil {
			return err
		}
		tri := skills["triage"]
		if tri.For == "" {
			tri.For = engine.SkillForBoth
		}
		_, err := tx.Exec(`INSERT INTO skills (project_id, name, description, for_role, text, digest, tree_digest, source, retro_commit, replaced_digest)
			SELECT project_id, 'triage', ?, ?, ?, ?, ?, 'retro', ?, '' FROM skills WHERE name = 'bugfix'`,
			tri.Description, tri.For, tri.Text, tri.Digest, tri.TreeDigest, commit)
		return err
	})
	st.Close()
	if err != nil {
		t.Fatalf("store the retro's texts: %v", err)
	}
	short := commit[:12]

	// Behind: the import keeps the retro's texts and says so per file.
	out := importOut()
	for _, want := range []string{
		"  instructions.reviewer: behind retro " + short + ";",
		"  instructions.worker: behind retro " + short + ";",
		"  skill.bugfix: behind retro " + short + ";",
		"  skill.triage: behind retro " + short + ";",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("import output lacks %q:\n%s", want, out)
		}
	}
	_, show, _ := run1("project", "show")
	for _, prefix := range []string{"instructions.reviewer:", "instructions.worker:", "skill bugfix:", "skill triage:"} {
		if l := lineWith(show, prefix); !strings.Contains(l, " (retro "+short+")") || !strings.HasSuffix(l, ", behind retro "+short) {
			t.Errorf("%s line = %q, want the retro text kept and behind retro\n%s", prefix, l, show)
		}
	}
	if strings.Contains(show, "removed since the last import") {
		t.Errorf("project show calls the retro's added skill removed:\n%s", show)
	}
	// The worker's text is the instructions setting (§5.9): it names the
	// retro's worker text, the one in effect, not the file's.
	if l := lineWith(show, "instructions="); !strings.HasPrefix(l, settingLine(workText)) {
		t.Errorf("instructions setting = %q, want %q…\n%s", l, settingLine(workText), show)
	}
	_, status, _ := run1("status")
	for _, want := range []string{
		"instructions.reviewer rev.md: behind retro " + short,
		"instructions.worker work.md: behind retro " + short,
		"skill bugfix: behind retro " + short,
		"skill triage: behind retro " + short,
	} {
		if lineWith(status, want) == "" {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	if strings.Contains(status, "changed since the last import") || strings.Contains(status, "removed since the last import") {
		t.Errorf("status flags a file behind a retro as changed or removed:\n%s", status)
	}

	// Pulled: the files hold the retro's texts, which stay.
	git("merge", "-q", "--ff-only", "retro")
	out = importOut()
	if strings.Contains(out, "behind retro") || strings.Contains(out, "retro "+short+" ") {
		t.Errorf("an import of the pulled retro = %q, want the files unchanged", out)
	}
	_, show, _ = run1("project", "show")
	for _, prefix := range []string{"instructions.reviewer:", "instructions.worker:", "skill triage:"} {
		if l := lineWith(show, prefix); !strings.Contains(l, " (retro "+short+")") || strings.Contains(l, "behind") {
			t.Errorf("%s line after the pull = %q, want the retro text, not behind", prefix, l)
		}
	}

	// Undo: the reverted files hold the replaced texts in a working copy
	// that has the retro's commit, so they are edits and apply, and the
	// added skill, gone with the commit present, is removed.
	git("revert", "--no-edit", "HEAD")
	out = importOut()
	for _, want := range []string{"  instructions.reviewer: retro " + short + " ", "  instructions.worker: retro " + short + " ", "  skill.bugfix: retro " + short + " "} {
		if !strings.Contains(out, want) {
			t.Errorf("import after the revert lacks %q:\n%s", want, out)
		}
	}
	_, show, _ = run1("project", "show")
	for prefix, text := range map[string]string{"instructions.reviewer:": "review rules\n", "instructions.worker:": "work rules\n"} {
		if l := lineWith(show, prefix); strings.Contains(l, "retro") || !strings.Contains(l, "sha256 "+textDigest(text)) {
			t.Errorf("%s line after the revert = %q, want the old text imported", prefix, l)
		}
	}
	if l := lineWith(show, "skill bugfix:"); strings.Contains(l, "retro") {
		t.Errorf("skill line after the revert = %q, want imported", l)
	}
	if l := lineWith(show, "skill triage:"); l != "" {
		t.Errorf("the retro's added skill after the revert = %q, want it removed", l)
	}
	if l := lineWith(show, "instructions="); !strings.HasPrefix(l, settingLine("work rules\n")) {
		t.Errorf("instructions setting after the revert = %q, want %q…", l, settingLine("work rules\n"))
	}
}

// TestInstructionsShowAndStatusBase: `instructions show` prints a role's
// effective text through the engine, the base with its version and digest
// then the rules, and status and its JSON carry the same base fields, for a
// role on default and one on none (§5.9 'Visible').
func TestInstructionsShowAndStatusBase(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	write(projectFile("instructions:\n  worker: w.md\n  reviewer: r.md\ninstructions_base:\n  worker: default\n  reviewer: none\n"))
	writeRepoFile(t, "w.md", "worker rules here\n")
	writeRepoFile(t, "r.md", "reviewer whole text\n")
	if code, out, errs := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q %q", code, out, errs)
	}
	base, err := defaults.LiveRoleText("worker")
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := run1("instructions", "show", "worker")
	if code != 0 {
		t.Fatalf("show worker = %d %q %q", code, out, errs)
	}
	for _, want := range []string{"base default " + defaults.Version + ", sha256 " + defaults.Digest(base), strings.TrimSuffix(base, "\n"), "-- rules (18 bytes", "worker rules here"} {
		if !strings.Contains(out, want) {
			t.Errorf("show worker lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "-- base") > strings.Index(out, "-- rules") {
		t.Errorf("the base must come before the rules:\n%s", out)
	}
	code, out, errs = run1("instructions", "show", "reviewer")
	if code != 0 || !strings.Contains(out, "base none") || strings.Contains(out, "-- base") || !strings.Contains(out, "reviewer whole text") {
		t.Errorf("show reviewer = %d %q %q", code, out, errs)
	}
	if code, out, _ = run1("instructions", "show"); code != 0 || strings.Count(out, "== ") < 4 || !strings.Contains(out, "foreman: base none; rules not configured") {
		t.Errorf("show all = %d:\n%s", code, out)
	}

	_, st, _ := run1("status")
	for _, want := range []string{"worker instructions (project #1): base default " + defaults.Version + ", sha256 " + defaults.Digest(base) + ", file, 18 bytes", "reviewer instructions (project #1): base none, file, 20 bytes"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	_, js, _ := run1("status", "--json")
	if !strings.Contains(js, `"base": "default"`) || !strings.Contains(js, `"base_version": "`+defaults.Version+`"`) || !strings.Contains(js, `"base": "none"`) {
		t.Errorf("status --json lacks the base fields:\n%s", js)
	}

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown role": {[]string{"instructions", "show", "boss"}, `unknown role "boss"`},
		"two roles":    {[]string{"instructions", "show", "worker", "reviewer"}, "usage: brigada instructions show [role]"},
		"bad flag":     {[]string{"instructions", "show", "--bogus"}, "bogus"},
	} {
		if code, _, errs := run1(tc.args...); code != 2 || !strings.Contains(errs, tc.want) {
			t.Errorf("%s: code %d, stderr %q", name, code, errs)
		}
	}
}

// TestProjectImportSendsRoleHeader: the import strips a role file's brigada
// header from the text but sends its version and digest beside it, so an
// edited file from a shipped default is named for `instructions convert`;
// a headerless file sends nothing, and a re-import without the header
// clears what was recorded.
func TestProjectImportSendsRoleHeader(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	run1 := func(args ...string) (int, string, string) { return runWithStdin(t, ctx, state, "", args) }

	shipped, err := defaults.ArchiveRoleText(defaults.Version, engine.RoleForeman)
	if err != nil {
		t.Fatal(err)
	}
	digest := defaults.Digest(shipped)
	write(projectFile("instructions:\n  foreman: f.md\n  reviewer: r.md\n"))
	writeRepoFile(t, "f.md", "<!-- brigada: version="+defaults.Version+" digest="+digest+" -->\n"+shipped+"my addition\n")
	writeRepoFile(t, "r.md", "reviewer rules\n")
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("import = %d %q %q", code, out, stderr)
	}
	recorded := func(role string) string {
		t.Helper()
		st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
		if err != nil {
			t.Fatalf("open the store: %v", err)
		}
		defer st.Close()
		var got string
		err = st.Update(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT coalesce(text LIKE '<!--%', 0) || '|' || coalesce(header_version, '') || '|' || coalesce(header_digest, '')
				FROM role_instructions WHERE role = ?`, role).Scan(&got)
		})
		if err != nil {
			t.Fatalf("read the %s row: %v", role, err)
		}
		return got
	}
	if got, want := recorded("foreman"), "0|"+defaults.Version+"|"+digest; got != want {
		t.Errorf("foreman row = %q, want %q: the text headerless, the header recorded", got, want)
	}
	if got := recorded("reviewer"); got != "0||" {
		t.Errorf("reviewer row = %q, want no header recorded", got)
	}
	_, show, _ := run1("project", "show")
	if l := lineWith(show, "instructions.foreman:"); !strings.Contains(l, "convert: brigada instructions convert foreman") {
		t.Errorf("foreman line = %q, want the convert hint for the edited imported file\n%s", l, show)
	}
	if l := lineWith(show, "instructions.reviewer:"); strings.Contains(l, "convert") {
		t.Errorf("reviewer line = %q, want no convert hint without a header", l)
	}

	writeRepoFile(t, "f.md", shipped+"my addition\n")
	if code, out, stderr := run1("project", "import", "--yes"); code != 0 {
		t.Fatalf("re-import = %d %q %q", code, out, stderr)
	}
	if got := recorded("foreman"); got != "0||" {
		t.Errorf("foreman row after a headerless re-import = %q, want the header cleared", got)
	}
}
