package runner

import (
	"database/sql"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// TestRunnerAdvertisesRetro: the runner registers with the retro
// capability (§14.3) and the release capability (§7.1), and the engine
// records both, and no other, on the runner's row.
func TestRunnerAdvertisesRetro(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	p := e.startRunner(writeWorkerScript(t, slowWorker), time.Second)
	defer p.stop(t)
	e.waitUntil("the runner to register with release and retro", func() bool {
		var raw string
		err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT capabilities FROM runners WHERE name = 'r1'").Scan(&raw)
		})
		return err == nil && raw == `["release","retro"]`
	})
}

// TestRetroGrantNamesTheListedFiles: a retro's work job leases only to a
// runner that advertised retro, and the grant the runner reads names the
// retro's listed files (§14.3): the role files, then the skills pattern.
func TestRetroGrantNamesTheListedFiles(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	task := e.seedTask("", "true")
	if err := e.update(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE tasks SET retro = 1, skills_dir = 'kit/skills' WHERE id = ?", task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at, path)
			VALUES (?, 'worker', 'a rule', 'imported', '', '', ?, '.brigada/instructions/worker.md')`, e.project, e2eSeedTS)
		return err
	}); err != nil {
		t.Fatalf("mark the task a retro: %v", err)
	}
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Change the rules.", "", ""))

	plain := api.NewClient(e.socket, e.secrets["r2"])
	if err := plain.Register(e.ctx, nil, 0); err != nil {
		t.Fatalf("register: %v", err)
	}
	if g, err := plain.Lease(e.ctx, 200*time.Millisecond, nil, nil); err != nil || g != nil {
		t.Fatalf("a runner without retro leased %+v (err %v), want nothing", g, err)
	}
	if err := plain.Register(e.ctx, nil, 0, api.CapabilityRetro); err != nil {
		t.Fatalf("register with retro: %v", err)
	}
	g, err := plain.Lease(e.ctx, 5*time.Second, nil, nil)
	if err != nil || g == nil || g.JobID != job {
		t.Fatalf("the retro runner leased %+v (err %v), want job %d", g, err, job)
	}
	want := []string{".brigada/instructions/worker.md", "kit/skills/*/SKILL.md"}
	if !slices.Equal(g.RetroFiles, want) {
		t.Errorf("grant files = %q, want %q", g.RetroFiles, want)
	}
}

// retroWorker is a scripted worker that writes each of the given files,
// commits them and ends done.
func retroWorker(files ...string) string {
	var b strings.Builder
	b.WriteString("cat > /dev/null\n")
	for _, f := range files {
		body := `retro rule\n`
		if path.Base(f) == "SKILL.md" {
			body = fmt.Sprintf(`---\nname: %s\ndescription: a retro skill\n---\nretro rule\n`, path.Base(path.Dir(f)))
		}
		fmt.Fprintf(&b, "mkdir -p \"$(dirname '%s')\"\nprintf -- '%s' > '%s'\n", f, body, f)
	}
	b.WriteString(`git add -A
git commit -qm 'retro: change the texts'
br=$(git rev-parse --abbrev-ref HEAD)
printf '{"type":"result","text":"changed: {\\"status\\":\\"done\\",\\"summary\\":\\"changed the texts\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"
`)
	return b.String()
}

// TestRetroScopeCheck: before the project's check, a retro work job's
// branch is held to its listed files (§14.3). Listed files alone pass,
// the project's check runs, and its result carries the scope check's
// pass ahead of its output (§14.2); any other path, .brigada/project.yaml
// above all, is a failed check whose output names the path and the rule,
// and the project's check never runs.
func TestRetroScopeCheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		files   []string
		outside []string
	}{
		{"listed", []string{"kit/skills/new/SKILL.md", ".brigada/instructions/worker.md"}, nil},
		{"unlisted", []string{"kit/skills/new/SKILL.md", "work.txt"}, []string{"work.txt"}},
		{"project file", []string{".brigada/project.yaml"}, []string{".brigada/project.yaml"}},
		{"contract template", []string{"internal/prompt/worker_contract.txt"}, []string{"internal/prompt/worker_contract.txt"}},
		{"skill script", []string{"kit/skills/new/scripts/run.sh"}, []string{"kit/skills/new/scripts/run.sh"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newTestEnv(t, engine.Config{})
			e.seedProject(newRemote(t))
			task := e.seedTask("", "echo the project check ran")
			if err := e.update(func(tx *sql.Tx) error {
				if _, err := tx.Exec("UPDATE tasks SET retro = 1, skills_dir = 'kit/skills' WHERE id = ?", task); err != nil {
					return err
				}
				_, err := tx.Exec(`INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at, path)
					VALUES (?, 'worker', 'a rule', 'imported', '', '', ?, '.brigada/instructions/worker.md')`, e.project, e2eSeedTS)
				return err
			}); err != nil {
				t.Fatalf("mark the task a retro: %v", err)
			}
			job := e.submitWork(task, prompt.ComposeWorkerPrompt("Change the rules.", "", ""))
			p := e.startRunner(writeWorkerScript(t, retroWorker(c.files...)), 100*time.Millisecond)
			defer p.stop(t)
			done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
			res, check := e.workerResult(done), e.checkResult(done)
			if c.outside == nil {
				if res.Status != statusDone || check.Failed() || !strings.HasPrefix(check.Output, scopePassed) ||
					!strings.Contains(check.Output, "the project check ran") {
					t.Fatalf("result %+v, check %+v; want done with the scope check's pass and the project's check", res, check)
				}
				return
			}
			if res.Status != statusCheckFail || !check.Failed() {
				t.Fatalf("result %+v, check %+v; want a failed check", res, check)
			}
			for _, want := range append([]string{"retro scope check", "listed files", "never .brigada/project.yaml"}, c.outside...) {
				if !strings.Contains(check.Output, want) {
					t.Errorf("check output %q does not name %q", check.Output, want)
				}
			}
			if strings.Contains(check.Output, "the project check ran") {
				t.Errorf("the project's check ran after a failed scope check: %q", check.Output)
			}
		})
	}
}

// TestRetroScopeCheckValidatesTexts: once the paths pass, the scope check
// reads the retro's texts at the branch's HEAD and validates each as the
// import does (§14.3). A valid role text and skill pass; a role text with
// a NUL byte or over the byte limit, a SKILL.md with broken frontmatter, a
// skill named for another directory and a skill over its bound fail,
// naming the file and the reason; a deleted file has no text to refuse.
func TestRetroScopeCheckValidatesTexts(t *testing.T) {
	t.Parallel()
	const skill = "---\nname: y\ndescription: why it fails\n---\nreproduce first\n"
	cases := []struct {
		name  string
		files map[string]string
		want  []string // the substrings a failing output names; none: it passes
	}{
		{"valid", map[string]string{"AGENTS.md": "a rule\n", "kit/skills/y/SKILL.md": skill}, nil},
		{"NUL in a role text", map[string]string{"AGENTS.md": "a rule\x00\n"}, []string{"AGENTS.md", "NUL"}},
		{"role text over the limit", map[string]string{"AGENTS.md": strings.Repeat("x", engine.MaxRoleInstructionBytes+1)},
			[]string{"AGENTS.md", "byte limit"}},
		{"no frontmatter", map[string]string{"kit/skills/y/SKILL.md": "no frontmatter\n"},
			[]string{"kit/skills/y/SKILL.md", "frontmatter"}},
		{"unclosed frontmatter", map[string]string{"kit/skills/y/SKILL.md": "---\nname: y\ndescription: d\n"},
			[]string{"kit/skills/y/SKILL.md", "not closed"}},
		{"name of another directory", map[string]string{"kit/skills/z/SKILL.md": skill},
			[]string{"kit/skills/z/SKILL.md", "must equal the directory name"}},
		{"skill over the limit", map[string]string{"kit/skills/y/SKILL.md": skill + strings.Repeat("x", engine.MaxSkillBytes)},
			[]string{"kit/skills/y/SKILL.md", "byte limit"}},
		{"NUL in a skill", map[string]string{"kit/skills/y/SKILL.md": skill + "\x00"},
			[]string{"kit/skills/y/SKILL.md", "NUL"}},
		{"valid and invalid", map[string]string{"AGENTS.md": "a rule\n", "kit/skills/y/SKILL.md": "broken\n"},
			[]string{"kit/skills/y/SKILL.md"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t)
			scratch := t.TempDir()
			git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
			base := strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
			for f, text := range c.files {
				full := filepath.Join(scratch, filepath.FromSlash(f))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git(t, scratch, "add", "-A")
			git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "retro")
			r := &jobRun{cfg: &Config{}, grant: &api.JobGrant{BaseRef: base, RetroFiles: []string{"AGENTS.md", "kit/skills/*/SKILL.md"}}}
			res, err := r.retroScopeCheck(t.Context(), &workspace{dir: scratch})
			if err != nil {
				t.Fatal(err)
			}
			if c.want == nil {
				if res.Failed() || !strings.HasPrefix(res.Output, scopePassed) {
					t.Errorf("check = %+v, want a pass", res)
				}
				return
			}
			if !res.Failed() {
				t.Fatalf("check = %+v, want a failure", res)
			}
			for _, want := range append([]string{"retro scope check", "validation"}, c.want...) {
				if !strings.Contains(res.Output, want) {
					t.Errorf("check output %q does not name %q", res.Output, want)
				}
			}
		})
	}
}

// TestRetroScopeCheckSkipsRemovedTexts: a retro that deletes a listed file
// leaves no text to validate, and its scope check passes.
func TestRetroScopeCheckSkipsRemovedTexts(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	if err := os.WriteFile(filepath.Join(scratch, "AGENTS.md"), []byte("a rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "rules")
	base := strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
	git(t, scratch, "rm", "-q", "AGENTS.md")
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "drop")
	r := &jobRun{cfg: &Config{}, grant: &api.JobGrant{BaseRef: base, RetroFiles: []string{"AGENTS.md"}}}
	res, err := r.retroScopeCheck(t.Context(), &workspace{dir: scratch})
	if err != nil || res.Failed() {
		t.Errorf("check = %+v, err %v, want a pass", res, err)
	}
}

// TestOutsideListed: a path is listed when it is a role file or matches
// the skills pattern, one level deep; a rename's source path counts as
// any other; .brigada/project.yaml never is listed, even when the list
// names it.
func TestOutsideListed(t *testing.T) {
	listed := []string{"AGENTS.md", engine.ProjectConfigPath, "kit/skills/*/SKILL.md"}
	got := outsideListed([]string{"AGENTS.md", "kit/skills/a/SKILL.md", "kit/skills/a/b/SKILL.md",
		"kit/skills/a/references/x.md", engine.ProjectConfigPath, "internal/prompt/worker.txt"}, listed)
	want := []string{"kit/skills/a/b/SKILL.md", "kit/skills/a/references/x.md", engine.ProjectConfigPath, "internal/prompt/worker.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("outside = %q, want %q", got, want)
	}
}

// TestRetroScopeCheckSeesARenamesSource: a retro that renames an unlisted
// file into a listed one changes the source path too, and the scope
// check's --no-renames diff names it.
func TestRetroScopeCheckSeesARenamesSource(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	if err := os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("a long enough text to rename\nand a second line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "notes")
	base := strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))
	git(t, scratch, "mv", "notes.md", "AGENTS.md")
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "rename")
	r := &jobRun{cfg: &Config{}, grant: &api.JobGrant{BaseRef: base, RetroFiles: []string{"AGENTS.md", "kit/skills/*/SKILL.md"}}}
	res, err := r.retroScopeCheck(t.Context(), &workspace{dir: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Failed() || !strings.Contains(res.Output, "notes.md") || strings.Contains(res.Output, "AGENTS.md,") {
		t.Errorf("check = %+v, want a failure naming the rename's source notes.md alone", res)
	}
}

// TestLandBatchRetroPathCheck: at the landing each retro member's
// squashed commit is held to its listed files (§14.3). A retro that
// changes another path, or .brigada/project.yaml, parks with the paths
// and the rule named and nothing of it lands; a retro within its list and
// a plain member land.
func TestLandBatchRetroPathCheck(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	listed := []string{"AGENTS.md", "kit/skills/*/SKILL.md"}
	a := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	b := batchMember(t, remote, 2, "main", nil, map[string]string{"kit/skills/x/SKILL.md": "x\n", "work.txt": "w\n"})
	b.RetroFiles = listed
	c := batchMember(t, remote, 3, "main", nil, map[string]string{engine.ProjectConfigPath: "schema: 1\n"})
	c.RetroFiles = listed
	d := batchMember(t, remote, 4, "main", nil, map[string]string{"AGENTS.md": "rules\n", "kit/skills/y/SKILL.md": "---\nname: y\ndescription: why it fails\n---\nreproduce first\n"})
	d.RetroFiles = listed
	members := []engine.LandMember{a, b, c, d}
	r, dir := batchRun(t, remote, engine.GateAuto, "", members...)

	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the batch stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, members, "1:landed", "2:parked", "3:parked", "4:landed")
	for id, path := range map[int64]string{2: "work.txt", 3: engine.ProjectConfigPath} {
		if why := settled[id].Reason; !strings.Contains(why, "path check") || !strings.Contains(why, path) || !strings.Contains(why, "listed files") {
			t.Errorf("task %d's reason = %q, want the path check naming %s and the rule", id, why, path)
		}
	}
	if got := parentOf(t, remote, settled[4].Record.Commit); got != settled[1].Record.Commit {
		t.Errorf("task 4 sits on %s, want task 1's %s: the parked retros left nothing", got, settled[1].Record.Commit)
	}
	clone := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, clone)
	for _, f := range []string{"work.txt", engine.ProjectConfigPath, "kit/skills/x/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(clone, f)); err == nil {
			t.Errorf("main holds %s from a parked retro", f)
		}
	}
}

// TestLandBatchRetroTexts: a landed retro member's record carries the
// texts its squashed commit changed, read from that commit (§12.3,
// §14.4): a role file without its header, a skill as an import sends it
// with its tree digest, and a SKILL.md the import's reading refuses with
// the refusal; a plain member's record carries none.
func TestLandBatchRetroTexts(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	listed := []string{"AGENTS.md", "kit/skills/*/SKILL.md"}
	skill := "---\nname: y\ndescription: why it fails\n---\n<!-- brigada: version=1 digest=abc -->\nreproduce first\n"
	a := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	b := batchMember(t, remote, 2, "main", nil, map[string]string{
		"AGENTS.md":             "<!-- brigada: version=1 digest=abc -->\nrules\n",
		"kit/skills/y/SKILL.md": skill,
	})
	b.RetroFiles = listed
	members := []engine.LandMember{a, b}
	r, dir := batchRun(t, remote, engine.GateAuto, "", members...)

	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the batch stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, members, "1:landed", "2:landed")
	if texts := settled[1].Record.RetroTexts; len(texts) != 0 {
		t.Errorf("the plain member carries texts %+v, want none", texts)
	}
	byPath := map[string]engine.RetroText{}
	for _, x := range settled[2].Record.RetroTexts {
		byPath[x.Path] = x
	}
	if len(byPath) != 2 {
		t.Fatalf("retro texts = %+v, want the two changed files", settled[2].Record.RetroTexts)
	}
	if x := byPath["AGENTS.md"]; x.Text != "rules\n" || x.Skill != nil || x.Error != "" {
		t.Errorf("the role file = %+v, want its text without the header", x)
	}
	tree, err := engine.SkillTreeDigest(map[string]string{"SKILL.md": skill})
	if err != nil {
		t.Fatal(err)
	}
	want := "---\nname: y\ndescription: why it fails\n---\nreproduce first\n"
	if x := byPath["kit/skills/y/SKILL.md"]; x.Skill == nil || x.Skill.Name != "y" || x.Skill.Description != "why it fails" ||
		x.Skill.Text != want || x.Skill.TreeDigest != tree || x.Skill.Digest == "" {
		t.Errorf("the skill = %+v (%+v), want it as an import sends it", x, x.Skill)
	}
}

// TestLandBatchRetroTextCheck: a retro's text that fits its bound on its
// base but goes over it once squashed onto a target that moved is refused
// at the landing (§14.3): the member parks with the file and the reason
// named, the target head is unchanged and nothing of it lands. A retro
// whose text stays within the bound still lands.
func TestLandBatchRetroTextCheck(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	const foreman = ".brigada/instructions/foreman.md"
	listed := []string{foreman}
	lines := func(n int) string { return strings.Repeat(strings.Repeat("x", 99)+"\n", n) }
	push := func(content string) {
		scratch := t.TempDir()
		git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
		if err := os.MkdirAll(filepath.Join(scratch, filepath.Dir(foreman)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scratch, foreman), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, scratch, "add", "-A")
		git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "foreman text")
		git(t, scratch, "push", "-q", "origin", "main")
	}
	base := "top\n" + lines(40) + "bottom\n"
	push(base)
	a := batchMember(t, remote, 1, "main", nil, map[string]string{foreman: base + lines(30)})
	a.RetroFiles = listed
	b := batchMember(t, remote, 2, "main", nil, map[string]string{"b.txt": "b\n"})
	if len(base)+len(lines(30)) > 8192 || len(base)+len(lines(30))+len(lines(30)) <= 8192 {
		t.Fatalf("the sizes no longer straddle the bound")
	}
	push("top\n" + lines(30) + strings.TrimPrefix(base, "top\n"))
	moved := remoteBranchCommit(t, remote, "main")
	members := []engine.LandMember{a, b}
	r, dir := batchRun(t, remote, engine.GateAuto, "", members...)

	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the batch stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, members, "1:parked", "2:landed")
	if why := settled[1].Reason; !strings.Contains(why, "text check") || !strings.Contains(why, foreman) || !strings.Contains(why, "byte") {
		t.Errorf("task 1's reason = %q, want the text check naming %s and the bound", why, foreman)
	}
	if got := parentOf(t, remote, settled[2].Record.Commit); got != moved {
		t.Errorf("task 2 sits on %s, want the moved head %s: the parked retro left nothing", got, moved)
	}
	if settled[1].Record != nil {
		t.Errorf("the parked retro has a record %+v, want none", settled[1].Record)
	}
}
