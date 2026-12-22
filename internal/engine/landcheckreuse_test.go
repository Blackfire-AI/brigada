package engine

import (
	"testing"
)

// The engine's half of "An identical tree is not checked again" (§7.1):
// the checking job keeps the record of what its passing check ran, the
// land grant carries the record of the job that pushed the approved head,
// and the landing record keeps the job whose check a skipped landing
// reused. The runner's half — the tree and record comparison — is tested
// beside the runner's landing.

// checkRecordA and checkRecordB stand for two digests of a check command
// and setup: the engine keeps and carries them, never reads them.
const (
	checkRecordA = "sha256:aaaa"
	checkRecordB = "sha256:bbbb"
)

// doneChecked is doneOn with the head the review judges and the record
// of what the check ran.
func doneChecked(head, check, record string) Completion {
	return Completion{
		Result:      `{"status":"done","summary":"added the thing","branch":"task/1-1","head":"` + head + `","commit_message":"feat: add the thing"}`,
		CheckResult: check,
		CheckRecord: record,
	}
}

// TestLandGrantCarriesTheCheckRecord: a work job whose check passed keeps
// what it ran; the land grant names that job and its record beside the
// approved head; a landing that reused it records the job, on the
// landing row and on task_landed.
func TestLandGrantCarriesTheCheckRecord(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.submit(e.work())
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("no work job to lease")
	}
	if ans := e.complete(g, doneChecked("head-approved", passCheck, checkRecordA)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	if got := e.str("SELECT check_record FROM jobs WHERE id = ?", g.JobID); got != checkRecordA {
		t.Errorf("work job check_record = %q, want %q", got, checkRecordA)
	}
	e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
	lg := e.leaseGit(author)
	if lg == nil || lg.Kind != KindLand {
		t.Fatalf("land grant = %+v, want the land job", lg)
	}
	if lg.ApprovedCheck == nil || lg.ApprovedCheck.JobID != g.JobID || lg.ApprovedCheck.Record != checkRecordA {
		t.Fatalf("land grant ApprovedCheck = %+v, want job %d with %q", lg.ApprovedCheck, g.JobID, checkRecordA)
	}
	if ans := e.complete(lg, Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"pushed","check_reused_job":` +
		itoa(g.JobID) + `}`}); ans != AnsOK {
		t.Fatalf("complete the land job: %s", ans)
	}
	if got := e.int("SELECT check_reused_job FROM landings WHERE task_id = ?", e.task); got != g.JobID {
		t.Errorf("landing check_reused_job = %d, want %d", got, g.JobID)
	}
	if p, ok := e.taskEvent(e.task, evTaskLanded); !ok || p.CheckReusedJob != g.JobID {
		t.Errorf("task_landed = %+v (%t), want check_reused_job %d", p, ok, g.JobID)
	}
}

// TestLandGrantCarriesTheFixRoundsCheckRecord: when a fix round pushed
// the approved head, the record compared is the fix job's, not the work
// job's that an earlier review sent back.
func TestLandGrantCarriesTheFixRoundsCheckRecord(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.submit(e.work())
	g := e.leaseAny(author)
	if ans := e.complete(g, doneChecked("head-1", passCheck, checkRecordA)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	e.runReview(reviewer, `{"verdict":"changes","findings":"`+substantiveFindings+`"}`)
	fix := e.fixJob()
	fg := e.authorLease(author)
	if fg == nil || fg.JobID != fix {
		t.Fatalf("author leased %+v, want fix %d", fg, fix)
	}
	if ans := e.complete(fg, doneChecked("head-2", passCheck, checkRecordB)); ans != AnsOK {
		t.Fatalf("complete the fix: %s", ans)
	}
	e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
	lg := e.leaseGit(author)
	if lg == nil || lg.ApprovedHead != "head-2" {
		t.Fatalf("land grant = %+v, want the fix round's head", lg)
	}
	if lg.ApprovedCheck == nil || lg.ApprovedCheck.JobID != fix || lg.ApprovedCheck.Record != checkRecordB {
		t.Errorf("land grant ApprovedCheck = %+v, want the fix job %d with %q", lg.ApprovedCheck, fix, checkRecordB)
	}
}

// TestLandGrantWithoutACheckRecord: a missing record runs the check — the
// grant carries none — when the pushing job reported none (a job recorded
// before the record existed, or no check ran), and when the task has extra
// repositories, whose heads feed the check without being in the tree. A
// record sent beside a failing check is never kept.
func TestLandGrantWithoutACheckRecord(t *testing.T) {
	for _, c := range []struct {
		name   string
		record string
		extras bool
	}{
		{"no record", "", false},
		{"extra repositories", checkRecordA, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("reviewer", "google", "implement", "review")
			if c.extras {
				e.exec(`UPDATE tasks SET extra_repos = ? WHERE id = ?`,
					`{"repos":[{"name":"tools","repo":"example.invalid/tools","url":"file:///nowhere"}],"source":"task"}`, e.task)
			}
			e.submit(e.work())
			g := e.leaseAny(author)
			if ans := e.complete(g, doneChecked("head-approved", passCheck, c.record)); ans != AnsOK {
				t.Fatalf("complete the work: %s", ans)
			}
			e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
			lg := e.leaseGit(author)
			if lg == nil || lg.Kind != KindLand {
				t.Fatalf("land grant = %+v, want the land job", lg)
			}
			if lg.ApprovedCheck != nil {
				t.Errorf("land grant ApprovedCheck = %+v, want none", lg.ApprovedCheck)
			}
		})
	}

	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.submit(e.work())
	g := e.leaseAny(author)
	if ans := e.complete(g, doneChecked("head-1", failCheck, checkRecordA)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	if got := e.str("SELECT check_record FROM jobs WHERE id = ?", g.JobID); got != "" {
		t.Errorf("check_record beside a failed check = %q, want none kept", got)
	}
}

// TestLandBatchMembersCarryTheirCheckRecords: every batch member carries
// the record of its own pushing job, a member with extra repositories
// none, and a member that reused its check records the job it reused.
func TestLandBatchMembersCarryTheirCheckRecords(t *testing.T) {
	e, tasks, blocker := landBatchEnv(t)
	e.exec("UPDATE jobs SET check_record = ? WHERE kind = 'work'", checkRecordA)
	e.exec(`UPDATE tasks SET extra_repos = ? WHERE id = ?`,
		`{"repos":[{"name":"tools","repo":"example.invalid/tools","url":"file:///nowhere"}],"source":"task"}`, tasks[2])
	if ans, err := e.eng.Cancel(e.ctx, blocker); err != nil || ans != AnsOK {
		t.Fatalf("cancel the stand-in batch: %s, %v", ans, err)
	}
	e.formBatch()
	g := e.leaseGit(e.runner1)
	if g == nil || !g.LandBatch {
		t.Fatalf("leased %+v, want the batch grant", g)
	}
	works := map[int64]int64{}
	for _, id := range tasks {
		works[id] = e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work'", id)
	}
	for _, m := range g.LandMembers {
		if m.TaskID == tasks[2] {
			if m.ApprovedCheck != nil {
				t.Errorf("member %d with extra repositories carries %+v, want none", m.TaskID, m.ApprovedCheck)
			}
			continue
		}
		if m.ApprovedCheck == nil || m.ApprovedCheck.JobID != works[m.TaskID] || m.ApprovedCheck.Record != checkRecordA {
			t.Errorf("member %d ApprovedCheck = %+v, want its work job %d", m.TaskID, m.ApprovedCheck, works[m.TaskID])
		}
	}
	reused := landedResult(tasks[0], "c0")
	reused.Record.CheckReusedJob = works[tasks[0]]
	if ans := e.complete(g, batchResult(t, "", reused, landedResult(tasks[1], "c1"),
		landedResult(tasks[2], "c2"), landedResult(tasks[3], "c3"))); ans != AnsOK {
		t.Fatalf("complete the batch: %s", ans)
	}
	if got := e.int("SELECT check_reused_job FROM landings WHERE task_id = ?", tasks[0]); got != works[tasks[0]] {
		t.Errorf("first member's check_reused_job = %d, want %d", got, works[tasks[0]])
	}
	if got := e.int("SELECT check_reused_job FROM landings WHERE task_id = ?", tasks[1]); got != 0 {
		t.Errorf("checked member's check_reused_job = %d, want 0", got)
	}
}
