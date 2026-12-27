package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// "An identical tree is not checked again" (§7.1) on the runner: the
// landing's squashed result, alone or as the stack through a batch
// member's commit, has the approved head's tree and the job that pushed
// that head recorded a passing check of the same command and setup — so
// the land job reuses that check and runs none.

// reuseCheck is a passing check that counts its runs in a file outside
// the clone; reuseRuns reads the count.
func reuseCheck(t *testing.T) (check, counter string) {
	t.Helper()
	counter = filepath.Join(t.TempDir(), "runs")
	return `echo run >> '` + counter + `'`, counter
}

func reuseRuns(t *testing.T, counter string) int {
	t.Helper()
	b, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run\n")
}

// checkedBy is the record of job's passing check of command, as the
// engine hands it to a land grant.
func checkedBy(job int64, command string, setup *engine.SetupSpec) *engine.CheckedBy {
	return &engine.CheckedBy{JobID: job, Record: checkRecord(command, setup)}
}

// TestCheckRecordNamesCommandAndSetup: the record changes with the check
// command and with the setup, and there is none without a command.
func TestCheckRecordNamesCommandAndSetup(t *testing.T) {
	base := checkRecord("go test ./...", nil)
	if base == "" || base != checkRecord("go test ./...", nil) {
		t.Fatalf("checkRecord is not stable: %q", base)
	}
	for name, other := range map[string]string{
		"command": checkRecord("go test ./... -race", nil),
		"setup":   checkRecord("go test ./...", &engine.SetupSpec{Command: "make deps", TimeoutMinutes: 5}),
	} {
		if other == base {
			t.Errorf("a changed %s keeps the record %q", name, base)
		}
	}
	if got := checkRecord("", &engine.SetupSpec{Command: "make deps"}); got != "" {
		t.Errorf("checkRecord without a command = %q, want none", got)
	}
}

// TestLandIdenticalTreeSkipsTheCheck: a single landing reuses the
// approved head's check only when the squashed tree is the approved
// head's — the target unmoved since the task's base — and the recorded
// command and setup are the ones the land job runs, with no extra
// repositories; in every other case the check runs as before.
func TestLandIdenticalTreeSkipsTheCheck(t *testing.T) {
	for _, c := range []struct {
		name   string
		adjust func(t *testing.T, remote, check string, r *jobRun)
		reused bool
	}{
		{"unmoved target", nil, true},
		{"moved target", func(t *testing.T, remote, _ string, _ *jobRun) {
			pushToMain(t, remote, "other.txt", "another engineer's\n")
		}, false},
		{"changed default_check", func(_ *testing.T, _, check string, r *jobRun) {
			r.grant.ApprovedCheck = checkedBy(41, check+" && true", nil)
		}, false},
		{"changed setup", func(_ *testing.T, _, check string, r *jobRun) {
			r.grant.ApprovedCheck = checkedBy(41, check, &engine.SetupSpec{Command: "make deps", TimeoutMinutes: 5})
		}, false},
		{"extra repositories", func(_ *testing.T, _, _ string, r *jobRun) {
			r.grant.ExtraRepos = []engine.ExtraRepo{{Name: "tools", Repo: "example.invalid/tools"}}
		}, false},
		{"no record", func(_ *testing.T, _, _ string, r *jobRun) {
			r.grant.ApprovedCheck = nil
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			remote := newRemote(t)
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			check, counter := reuseCheck(t)
			r, dir := batchRun(t, remote, engine.GateAuto, check, m)
			r.grant.LandBatch, r.grant.LandMembers = false, nil
			r.grant.Branch, r.grant.BaseRef, r.grant.ApprovedHead = m.Branch, m.BaseRef, m.ApprovedHead
			r.grant.LandMessage = m.Message
			r.grant.ApprovedCheck = checkedBy(41, check, nil)
			if c.adjust != nil {
				c.adjust(t, remote, check, r)
			}

			o, err := r.landAttempt(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			rec := o.record()
			if !rec.CheckPassed || rec.Pushed != "pushed" {
				t.Fatalf("landing = %+v, want it pushed past a passing check", rec)
			}
			runs := reuseRuns(t, counter)
			if rec.CheckRan == c.reused {
				t.Errorf("check_ran = %v beside a check reused %v", rec.CheckRan, c.reused)
			}
			if c.reused {
				if rec.CheckReusedJob != 41 || runs != 0 {
					t.Errorf("check_reused_job = %d with %d check runs, want job 41 reused and none run", rec.CheckReusedJob, runs)
				}
				return
			}
			if rec.CheckReusedJob != 0 || runs != 1 {
				t.Errorf("check_reused_job = %d with %d check runs, want the check run once", rec.CheckReusedJob, runs)
			}
		})
	}
}

// TestRunnerLandReusesTheWorkJobsCheck, end to end: the work job's passing
// check records what it ran, the engine keeps it on the job and grants it
// to the land job, and the landing — on a target unmoved since the task's
// base, under a default_check that is the task's check — reuses it: the
// landing record names the work job and the history says the check was
// skipped on an identical tree.
func TestRunnerLandReusesTheWorkJobsCheck(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	const check = `test "$(cat work.txt)" = hello`
	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","default_check":"test \"$(cat work.txt)\" = hello"}`)
	task := e.seedTask("", check)
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	e.startLandRunner(t, reviewScript(reviewApproveResult))

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if got := e.strOf("SELECT check_record FROM jobs WHERE id = ?", work); got != checkRecord(check, nil) {
		t.Errorf("work job check_record = %q, want the record of its check", got)
	}
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("remote main = %s, want the landing commit %s", got, commit)
	}
	if got := e.int64Of("SELECT check_reused_job FROM landings WHERE task_id = ?", task); got != work {
		t.Errorf("landing check_reused_job = %d, want the work job %d", got, work)
	}
	if p := e.strOf("SELECT payload FROM events WHERE task_id = ? AND kind = 'task_landed'", task); !strings.Contains(p, `"check_reused_job":`) {
		t.Errorf("task_landed payload = %s, want the reused check's job", p)
	}
}

// TestLandBatchIdenticalTreeSkipsTheCheck: in a batch the test is the
// same on the stack through each member's commit — the first member on an
// unmoved target reuses its check, a later independent member (another
// member beneath it) runs its own, and a member based on its dependency
// whose landing is the only commit beneath it since that base reuses
// its check too.
func TestLandBatchIdenticalTreeSkipsTheCheck(t *testing.T) {
	remote := newRemote(t)
	check, counter := reuseCheck(t)
	a := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	b := batchMember(t, remote, 2, a.Branch, []int64{1}, map[string]string{"b.txt": "b\n"})
	d := batchMember(t, remote, 3, "main", nil, map[string]string{"d.txt": "d\n"})
	a.ApprovedCheck = checkedBy(11, check, nil)
	b.ApprovedCheck = checkedBy(12, check, nil)
	d.ApprovedCheck = checkedBy(13, check, nil)
	members := []engine.LandMember{a, b, d}
	r, dir := batchRun(t, remote, engine.GateAuto, check, members...)

	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the batch stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, members, "1:landed", "2:landed", "3:landed")
	for task, want := range map[int64]int64{1: 11, 2: 12, 3: 0} {
		if got := settled[task].Record.CheckReusedJob; got != want {
			t.Errorf("task %d check_reused_job = %d, want %d", task, got, want)
		}
		if got := settled[task].Record.CheckRan; got != (want == 0) {
			t.Errorf("task %d check_ran = %v, want it only without a reused check", task, got)
		}
	}
	if runs := reuseRuns(t, counter); runs != 1 {
		t.Errorf("check runs = %d, want one, for the independent member alone", runs)
	}
}
