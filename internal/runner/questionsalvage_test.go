package runner

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/landing"
)

func submitQuestionJob(t *testing.T, e *testEnv, task int64, kind engine.Kind, seed, conflict string) int64 {
	t.Helper()
	sr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key: fmt.Sprintf("task:%d", task), ProjectID: e.project, TaskID: task,
		Kind: kind, Mode: engine.ModeFresh, Prompt: "work, then ask",
		SeedBranch: seed, ConflictRef: conflict,
	})
	if err != nil || sr.Answer != engine.AnsCreated {
		t.Fatalf("submit the asking job = %+v, %v", sr, err)
	}
	return sr.JobID
}

func answerQuestion(t *testing.T, e *testEnv, task int64) engine.AnswerResult {
	t.Helper()
	res, err := e.eng.Answer(e.ctx, e.project, task, "continue with the saved work")
	if err != nil {
		t.Fatalf("answer the question: %v", err)
	}
	return res
}

func makeQuestionTaskAnswerClass(t *testing.T, e *testEnv, task int64) {
	t.Helper()
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET class = 'answer' WHERE id = ?", task)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRunnerAnswerStartsFromQuestionSalvage runs the question and its answer
// through the engine and runner. Both a first run with no task branch and a
// fix round with one publish the answer without losing either the worker's
// own commit or its uncommitted edit, and the final diff stays against main.
func TestRunnerAnswerStartsFromQuestionSalvage(t *testing.T) {
	for _, fixRound := range []bool{false, true} {
		name := "first run"
		if fixRound {
			name = "fix round"
		}
		t.Run(name, func(t *testing.T) {
			remote := newRemote(t)
			e := newTestEnv(t, engine.Config{})
			e.seedProject(remote)
			task := e.seedTask("", "true")
			makeQuestionTaskAnswerClass(t, e, task)
			branch := taskBranch(task, 1)
			before := ""
			kind := engine.KindWork
			if fixRound {
				git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "branch", branch, "main")
				before = remoteBranchCommit(t, remote, branch)
				kind = engine.KindFix
			}
			asking := submitQuestionJob(t, e, task, kind, "", "")
			markers := t.TempDir()
			worker := `
n=$(cat '` + markers + `/run' 2>/dev/null || echo 1)
cat > '` + markers + `/prompt-'$n
case $n in
1)
  echo 2 > '` + markers + `/run'
  echo committed > committed.txt
  git add committed.txt
  git commit -qm 'worker commit'
  echo leftover > leftover.txt
  ` + fakeResultScript(`{"status":"needs_help","summary":"need an answer","question":"continue?"}`) + `
  ;;
2)
  if test "$(cat committed.txt)" != committed || test "$(cat leftover.txt)" != leftover; then
    ` + fakeResultScript(`{"status":"failed","summary":"the answer lost the question's edits"}`) + `
    exit 0
  fi
  echo answered > answer.txt
  ` + fakeResultScript(`{"status":"done","summary":"answered with the saved edits"}`) + `
  ;;
esac
`
			p := e.startRunner(writeWorkerScript(t, worker), 50*time.Millisecond)
			defer p.stop(t)
			asked := e.waitJob(asking, func(j *engine.JobInfo) bool { return j.Status == "done" })
			askResult := e.workerResult(asked)
			salvage := fmt.Sprintf("%s-salvage-%d", branch, asking)
			if askResult.Status != statusNeedsHelp || askResult.SalvageBranch != salvage {
				t.Fatalf("asking result = %+v, want a question salvaged on %s", askResult, salvage)
			}
			if got := remoteBranchCommit(t, remote, branch); got != before {
				t.Fatalf("the question moved the task branch from %q to %q", before, got)
			}
			bare := strings.TrimPrefix(remote, "file://")
			if got := git(t, "", "--git-dir", bare, "show", salvage+":committed.txt"); got != "committed\n" {
				t.Errorf("salvage own commit = %q", got)
			}
			if got := git(t, "", "--git-dir", bare, "show", salvage+":leftover.txt"); got != "leftover\n" {
				t.Errorf("salvage leftover = %q", got)
			}

			answer := answerQuestion(t, e, task)
			if got := e.strOf("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", answer.JobID); got != salvage {
				t.Errorf("answer seed = %q, want %s", got, salvage)
			}
			done := e.waitJob(answer.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
			if got := e.workerResult(done); got.Status != statusDone {
				t.Fatalf("answer result = %+v", got)
			}
			for path, want := range map[string]string{"committed.txt": "committed\n", "leftover.txt": "leftover\n", "answer.txt": "answered\n"} {
				if got := git(t, "", "--git-dir", bare, "show", branch+":"+path); got != want {
					t.Errorf("published %s = %q, want %q", path, got, want)
				}
			}
			promptBytes, err := os.ReadFile(filepath.Join(markers, "prompt-2"))
			if err != nil || !strings.Contains(string(promptBytes), "Your earlier edits are in the worktree, committed on top of the start.") {
				t.Errorf("answer prompt lacks the saved-edit note (%v):\n%s", err, promptBytes)
			}

			// The review and landing see the task's real base, not the salvage
			// commit: the patch contains exactly the question's and answer's work.
			land := t.TempDir()
			git(t, "", "clone", "-q", "-b", "main", remote, land)
			git(t, land, "fetch", "-q", "origin", branch)
			patch, err := landing.TreeDiff(context.Background(), land, "main", "FETCH_HEAD", nil)
			if err != nil {
				t.Fatalf("diff the answer against main: %v", err)
			}
			for _, path := range []string{"committed.txt", "leftover.txt", "answer.txt"} {
				if !strings.Contains(string(patch), path) {
					t.Errorf("the landing diff against main lacks %s", path)
				}
			}
		})
	}
}

// TestRunnerQuestionsWithoutNewEditsKeepTheirSeed covers a continued run that
// asks before editing, then its answer asking again without editing. Every
// answer starts from the same older branch; no duplicate salvage replaces it.
func TestRunnerQuestionsWithoutNewEditsKeepTheirSeed(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	makeQuestionTaskAnswerClass(t, e, task)
	seed := taskBranch(task, 1) + "-earlier"
	seeded := t.TempDir()
	git(t, "", "clone", "-q", remote, seeded)
	if err := os.WriteFile(filepath.Join(seeded, "earlier.txt"), []byte("earlier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seeded, "add", "earlier.txt")
	git(t, seeded, "-c", "user.name=seed", "-c", "user.email=seed@brigada.invalid", "commit", "-m", "earlier work")
	git(t, seeded, "push", "-q", "origin", "HEAD:refs/heads/"+seed)

	asking := submitQuestionJob(t, e, task, engine.KindWork, seed, "")
	markers := t.TempDir()
	worker := `
n=$(cat '` + markers + `/run' 2>/dev/null || echo 1)
echo $((n+1)) > '` + markers + `/run'
cat > '` + markers + `/prompt-'$n
if test "$(cat earlier.txt)" != earlier; then
  ` + fakeResultScript(`{"status":"failed","summary":"the inherited seed is missing"}`) + `
  exit 0
fi
case $n in
1|2)
  ` + fakeResultScript(`{"status":"needs_help","summary":"no new edits","question":"still continue?"}`) + `
  ;;
3)
  ` + fakeResultScript(`{"status":"done","summary":"the older edits survived both questions"}`) + `
  ;;
esac
`
	p := e.startRunner(writeWorkerScript(t, worker), 50*time.Millisecond)
	defer p.stop(t)
	jobs := []int64{asking}
	for round := 0; round < 3; round++ {
		if round > 0 {
			jobs = append(jobs, answerQuestion(t, e, task).JobID)
		}
		job := jobs[round]
		done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
		res := e.workerResult(done)
		if round < 2 {
			if res.Status != statusNeedsHelp || res.SalvageBranch != "" || res.SalvageFailed {
				t.Fatalf("round %d result = %+v, want a question with nothing new to save", round+1, res)
			}
			continue
		}
		if res.Status != statusDone {
			t.Fatalf("second answer result = %+v", res)
		}
	}
	for _, id := range jobs[1:] {
		if got := e.strOf("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", id); got != seed {
			t.Errorf("answer job %d seed = %q, want %s", id, got, seed)
		}
	}
	if got := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND result LIKE '%salvage_branch%'", task); got != 0 {
		t.Errorf("the edit-free questions wrote %d salvage outcomes, want none", got)
	}
}

// TestRunnerGrantedQuestionSalvageIsNotAStart: a worker's own commit trips
// the granted-task branch guard before salvage. The work is still pushed and
// named, but the answer starts without it.
func TestRunnerGrantedQuestionSalvageIsNotAStart(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET class = 'answer', tool_grants = '[\"Bash\"]' WHERE id = ?", task)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	branch := taskBranch(task, 1)
	asking := submitQuestionJob(t, e, task, engine.KindWork, "", "")
	markers := t.TempDir()
	worker := `
n=$(cat '` + markers + `/run' 2>/dev/null || echo 1)
echo $((n+1)) > '` + markers + `/run'
case $n in
1)
  echo own > own.txt
  git add own.txt
  git commit -qm 'worker commit'
  ` + fakeResultScript(`{"status":"needs_help","summary":"committed before asking","question":"continue?"}`) + `
  ;;
2)
  if test -f own.txt; then
    ` + fakeResultScript(`{"status":"failed","summary":"guard-refused work seeded the answer"}`) + `
    exit 0
  fi
  ` + fakeResultScript(`{"status":"done","summary":"the answer started without the refused work"}`) + `
  ;;
esac
`
	p := e.startRunner(writeWorkerScript(t, worker), 50*time.Millisecond)
	defer p.stop(t)
	asked := e.waitJob(asking, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(asked)
	salvage := fmt.Sprintf("%s-salvage-%d", branch, asking)
	if res.Status != statusNeedsHelp || !res.SalvageGuardRefused || res.SalvageBranch != salvage {
		t.Fatalf("granted question result = %+v, want a guard-refused salvage on %s", res, salvage)
	}
	if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", salvage+":own.txt"); got != "own\n" {
		t.Errorf("the guard-refused salvage lost the commit: %q", got)
	}
	answer := answerQuestion(t, e, task)
	if got := e.strOf("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", answer.JobID); got != "" {
		t.Errorf("guard-refused answer seed = %q, want none", got)
	}
	done := e.waitJob(answer.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if got := e.workerResult(done); got.Status != statusDone {
		t.Fatalf("answer after guard refusal = %+v", got)
	}
}

// TestRunnerQuestionMergeOutcomes covers a merge the worker finished, one
// salvage must abort, and one whose abort refuses because the worker edited a
// cleanly merged path. The first two answers resume from the saved history;
// the failed save still delivers its question with a structured failure.
func TestRunnerQuestionMergeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		askingBody  string
		answerBody  string
		wantSaved   bool
		wantAborted bool
		wantFailed  bool
	}{
		{
			name:       "finished merge",
			askingBody: "printf '# merged\\n' > README.md\ngit add README.md\n",
			answerBody: "test ! -e .git/MERGE_HEAD\n",
			wantSaved:  true,
		},
		{
			name:       "unfinished merge aborted",
			askingBody: "echo saved > work.txt\n",
			answerBody: "git rev-parse --verify MERGE_HEAD >/dev/null\ntest -f work.txt\nprintf '# merged\\n' > README.md\ngit add README.md\n",
			wantSaved:  true, wantAborted: true,
		},
		{
			name:       "abort refuses",
			askingBody: "echo newer > main.txt\n",
			answerBody: "printf '# merged\\n' > README.md\ngit add README.md\n",
			wantFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := newRemote(t)
			e := newTestEnv(t, engine.Config{})
			e.seedProject(remote)
			task := e.seedTask("", "true")
			makeQuestionTaskAnswerClass(t, e, task)
			m := batchMember(t, remote, task, "main", nil, map[string]string{"README.md": "# task\n"})
			pushToMain(t, remote, "README.md", "# main\n")
			if tc.wantFailed {
				pushToMain(t, remote, "main.txt", "from main\n")
			}
			asking := submitQuestionJob(t, e, task, engine.KindFix, "", "main")
			markers := t.TempDir()
			worker := `
n=$(cat '` + markers + `/run' 2>/dev/null || echo 1)
echo $((n+1)) > '` + markers + `/run'
cat > '` + markers + `/prompt-'$n
case $n in
1)
  ` + tc.askingBody + fakeResultScript(`{"status":"needs_help","summary":"merge question","question":"resolve how?"}`) + `
  ;;
2)
  ` + tc.answerBody + `
  if test $? -ne 0; then
    ` + fakeResultScript(`{"status":"failed","summary":"the answer's merge state is wrong"}`) + `
    exit 0
  fi
  ` + fakeResultScript(`{"status":"done","summary":"answered after the merge question"}`) + `
  ;;
esac
`
			p := e.startRunner(writeWorkerScript(t, worker), 50*time.Millisecond)
			defer p.stop(t)
			asked := e.waitJob(asking, func(j *engine.JobInfo) bool { return j.Status == "done" })
			res := e.workerResult(asked)
			salvage := m.Branch + fmt.Sprintf("-salvage-%d", asking)
			if res.Status != statusNeedsHelp || res.MergeAborted != tc.wantAborted || res.SalvageFailed != tc.wantFailed {
				t.Fatalf("merge question result = %+v, want saved=%v aborted=%v failed=%v", res, tc.wantSaved, tc.wantAborted, tc.wantFailed)
			}
			if tc.wantSaved && res.SalvageBranch != salvage {
				t.Errorf("merge salvage = %q, want %s", res.SalvageBranch, salvage)
			}
			if tc.wantFailed {
				if res.SalvageBranch != "" || !strings.Contains(res.Summary, "the edits were not saved") {
					t.Errorf("failed merge salvage = %+v", res)
				}
				if got := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'task_needs_help' AND task_id = ?", task); got != 1 {
					t.Fatalf("the merge question reached the foreman %d times, want once", got)
				}
			}

			answer := answerQuestion(t, e, task)
			done := e.waitJob(answer.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
			if got := e.workerResult(done); got.Status != statusDone {
				t.Fatalf("merge answer result = %+v", got)
			}
			promptBytes, err := os.ReadFile(filepath.Join(markers, "prompt-2"))
			if err != nil {
				t.Fatal(err)
			}
			prompt := string(promptBytes)
			if !strings.Contains(prompt, "The worker asked:\nresolve how?") || !strings.Contains(prompt, "The foreman answered:\ncontinue with the saved work") {
				t.Errorf("the answer did not reach the worker:\n%s", prompt)
			}
			if tc.wantAborted {
				if !strings.Contains(prompt, "the unfinished merge was aborted during salvage: its conflict resolutions are gone and no merge is in progress") ||
					!strings.Contains(prompt, "that merge is in progress") {
					t.Errorf("the aborted-merge prompt is wrong:\n%s", prompt)
				}
			}
			if tc.wantFailed && !strings.Contains(prompt, "Your newest edits could not be saved and are gone") {
				t.Errorf("the failed-save prompt is wrong:\n%s", prompt)
			}
		})
	}
}

// TestAnswerSeedAvailabilityAndFreshSession covers the runner-side fallback:
// a missing salvage says its edits are gone, a task head the salvage does not
// contain says the branch moved, and a valid seed works just as well for a
// fresh session on another agent as for a resumed one.
func TestAnswerSeedAvailabilityAndFreshSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		missing    bool
		moved      bool
		fresh      bool
		wantEdits  bool
		wantPrompt string
	}{
		{name: "missing seed", missing: true, wantPrompt: "Your earlier edits are gone because the branch that held them is missing on the remote."},
		{name: "task branch moved", moved: true, wantPrompt: "The task branch moved after your earlier edits were saved"},
		{name: "fresh session", fresh: true, wantEdits: true, wantPrompt: "Your earlier edits are in the worktree, committed on top of the start."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			remote := newRemote(t)
			cfg := &Config{StateDir: t.TempDir()}
			branch := "brigada/task-44"
			seed := branch + "-salvage-41"
			git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "branch", branch, "main")

			clone := t.TempDir()
			git(t, "", "clone", "-q", remote, clone)
			if err := os.WriteFile(filepath.Join(clone, "earlier.txt"), []byte("earlier\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, clone, "add", "earlier.txt")
			git(t, clone, "-c", "user.name=seed", "-c", "user.email=seed@brigada.invalid", "commit", "-m", "earlier work")
			git(t, clone, "push", "-q", "origin", "HEAD:refs/heads/"+seed)
			seedSHA := remoteBranchCommit(t, remote, seed)
			if tc.missing {
				git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "update-ref", "-d", "refs/heads/"+seed)
			}
			if tc.moved {
				git(t, clone, "checkout", "-q", "-b", branch, "origin/main")
				if err := os.WriteFile(filepath.Join(clone, "moved.txt"), []byte("moved\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				git(t, clone, "add", "moved.txt")
				git(t, clone, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-m", "task moved")
				git(t, clone, "push", "-q", "origin", branch)
			}
			taskSHA := remoteBranchCommit(t, remote, branch)
			mode := engine.ModeSession
			resume := "session-to-resume"
			if tc.fresh {
				mode = engine.ModeFresh
				resume = ""
			}
			grant := &api.JobGrant{
				JobID: 42, TaskID: 44, Kind: string(engine.KindFix), Mode: string(mode), ResumeSessionID: resume,
				RepoURL: remote, BaseRef: "main", Branch: branch, SeedBranch: seed, IsAnswer: true,
			}
			ws, err := prepareWorkspace(ctx, cfg, grant)
			if err != nil {
				t.Fatalf("prepare the answer: %v", err)
			}
			defer ws.remove(ctx)
			_, err = os.Stat(filepath.Join(ws.dir, "earlier.txt"))
			if (err == nil) != tc.wantEdits {
				t.Errorf("earlier edits present = %v (%v), want %v; start %s seed %s task %s; prompt:\n%s", err == nil, err, tc.wantEdits, ws.base, seedSHA, taskSHA, grant.Prompt)
			}
			if !strings.Contains(grant.Prompt, tc.wantPrompt) {
				t.Errorf("answer prompt lacks %q:\n%s", tc.wantPrompt, grant.Prompt)
			}
			wantBase := taskSHA
			if tc.wantEdits {
				wantBase = seedSHA
			}
			if ws.base != wantBase {
				t.Errorf("answer start = %s, want %s", ws.base, wantBase)
			}
			if err := os.WriteFile(filepath.Join(ws.dir, "answer.txt"), []byte("answer\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := ws.ensurePushed(ctx); err != nil {
				t.Fatalf("publish the answer: %v", err)
			}
		})
	}
}
