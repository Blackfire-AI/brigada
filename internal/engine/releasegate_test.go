package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const gatePage = "https://forge.invalid/o/r/commit/c"

// green stores a green answer, as the CI read does.
func (e *ciEnv) green() {
	e.t.Helper()
	e.late(ciAnswer{result: ciGreen, url: gatePage})
}

// gateNever makes the gate never, by the value or by clearing the key, as
// a user's `project set` does.
func (e *ciEnv) gateNever(value string) {
	e.t.Helper()
	if _, err := e.eng.SetProjectSettings(e.ctx, issueRepoGH, map[string]string{SettingGateRelease: value}); err != nil {
		e.t.Fatal(err)
	}
}

// neverWays are the two ways the gate becomes never.
var neverWays = map[string]string{"set": GateNever, "cleared": ""}

// entry is the release's needs-you entry, nil when there is none.
func (e *ciEnv) entry() *NeedsYouItem {
	e.t.Helper()
	info, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range info.NeedsYou {
		if it.Kind == "release" && it.ID == e.id {
			return &it
		}
	}
	return nil
}

func (e *ciEnv) approve() {
	e.t.Helper()
	if res, err := e.eng.ApproveRelease(e.ctx, e.id); err != nil || res.State != "pushing" {
		e.t.Fatalf("approve = %+v, %v", res, err)
	}
}

func (e *ciEnv) events(kind string) int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND json_extract(payload, '$.release') = ?", kind, e.id)
}

// wantHeld asserts that the release is held for why with no live job, that
// release_held and status say so, and returns the needs-you line.
func (e *ciEnv) wantHeld(why string) string {
	e.t.Helper()
	if got := e.row(); got != "held|green" || e.liveReleaseJobs() != 0 {
		e.t.Fatalf("release = %s with %d live jobs, want it held", got, e.liveReleaseJobs())
	}
	var p eventPayload
	if err := json.Unmarshal([]byte(e.str("SELECT payload FROM events WHERE kind = 'release_held' ORDER BY id DESC LIMIT 1")), &p); err != nil {
		e.t.Fatal(err)
	}
	if p.Release != e.id || p.Reason != why || p.SHA != releaseFull || p.Commit != releaseM || p.DefaultBranch != "main" || p.LandTarget != "staging" || p.CIURL != gatePage {
		e.t.Errorf("release_held = %+v, want the reason %q", p, why)
	}
	info, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(info.Releases) != 1 || info.Releases[0].State != "held" || info.Releases[0].Reason != why || info.Releases[0].SHA != releaseFull[:12] {
		e.t.Errorf("status releases = %+v, want it held: %s", info.Releases, why)
	}
	it := e.entry()
	if it == nil {
		e.t.Fatal("a held release has no needs-you entry")
	}
	if it.State != "held" || strings.Contains(it.Reason, releaseHeldNever) != (why == releaseHeldNever) {
		e.t.Errorf("entry = %+v, want the reason %q said only for the gate's change", it, why)
	}
	wantCommands(e.t, e.id, it.Reason)
	return it.Reason
}

// wantCommands asserts that line ends with both commands whole.
func wantCommands(t *testing.T, id int64, line string) {
	t.Helper()
	want := fmt.Sprintf("; release: brigada release approve %d; reject: brigada release reject %d", id, id)
	if !strings.HasSuffix(line, want) {
		t.Errorf("line = %q, want it to end %q", line, want)
	}
}

// pushesM completes the release's push and asserts that it pushed M and
// settled as released.
func (e *ciEnv) pushesM() {
	e.t.Helper()
	g := e.leaseRelease(e.id)
	if g.Release.Phase != ReleasePhasePush || g.Release.Commit != releaseM {
		e.t.Fatalf("grant = %+v, want the push of M", g.Release)
	}
	if ans := e.answerPush(g, releasePushRecordFor(g, ReleasePushed), true, true); ans != AnsOK {
		e.t.Fatalf("complete = %s", ans)
	}
	if p := e.settled(e.id); p.Outcome != ReleaseReleased {
		e.t.Errorf("release_settled = %+v", p)
	}
}

// TestReleaseGateAsk: under ask a role's release is held at green and no
// sooner; approve pushes M and reject pushes nothing and leaves the
// candidate; the entry goes with either. The user's own request goes on.
func TestReleaseGateAsk(t *testing.T) {
	for _, verb := range []string{"approve", "reject"} {
		t.Run(verb, func(t *testing.T) {
			e := newCIEnv(t)
			e.byRole()
			e.exec("UPDATE releases SET issues = '[12,14]' WHERE id = ?", e.id)
			e.minute(1)
			if e.entry() != nil || e.events("release_held") != 0 {
				t.Error("the entry is there before green CI")
			}
			e.green()
			line := e.wantHeld(releaseHeldAsk)
			want := fmt.Sprintf("release %d: staging@%s -> main, CI green %s, issues 12, 14, requested by %s; release: brigada release approve %d; reject: brigada release reject %d",
				e.id, releaseFull[:12], gatePage, releaseLead, e.id, e.id)
			if line != want {
				t.Errorf("line = %q, want %q", line, want)
			}
			if verb == "approve" {
				e.approve()
				if e.entry() != nil || e.str("SELECT approved_gate FROM releases WHERE id = ?", e.id) != GateAsk {
					t.Error("the approval left the entry or recorded no gate")
				}
				e.pushesM()
				return
			}
			if _, err := e.eng.RejectRelease(e.ctx, e.id); err != nil {
				t.Fatal(err)
			}
			p := e.settled(e.id)
			if p.Outcome != "rejected" || p.Reason != "rejected by the user" || e.entry() != nil || e.liveReleaseJobs() != 0 {
				t.Errorf("release_settled = %+v with %d live jobs", p, e.liveReleaseJobs())
			}
			if got := e.str("SELECT candidate_branch FROM releases WHERE id = ?", e.id); got != ReleaseBranch(e.id) {
				t.Errorf("the candidate branch is %q", got)
			}
			if n := e.int("SELECT COUNT(*) FROM jobs WHERE json_extract(prompt, '$.phase') = 'push'"); n != 0 {
				t.Errorf("%d push jobs of a rejected release", n)
			}
		})
	}
	e := newCIEnv(t)
	e.green()
	if e.events("release_held") != 0 || e.entry() != nil {
		t.Error("the user's own request is held under ask")
	}
	e.pushesM()
}

// TestReleaseGateNeverBeforeGreen: the gate changed to never after the
// request, set so or cleared, holds a role's release and the user's own at
// green, and an approval given under it pushes M without a second hold.
func TestReleaseGateNeverBeforeGreen(t *testing.T) {
	for way, value := range neverWays {
		for _, role := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, by a role %v", way, role), func(t *testing.T) {
				e := newCIEnv(t)
				by := "requested by the user; "
				if role {
					e.byRole()
					by = "requested by " + releaseLead + "; "
				}
				e.gateNever(value)
				e.green()
				if line := e.wantHeld(releaseHeldNever); !strings.Contains(line, by+"gate_release is now never; release:") {
					t.Errorf("line = %q", line)
				}
				e.approve()
				if got := e.str("SELECT approved_gate FROM releases WHERE id = ?", e.id); got != GateNever {
					t.Errorf("approved_gate = %q, want never", got)
				}
				e.pushesM()
				if n := e.events("release_held"); n != 1 {
					t.Errorf("%d release_held events, want 1", n)
				}
			})
		}
	}
}

// TestReleaseGateNeverBetweenPushAttempts: never set after a push attempt
// holds the release at the next lease, also one approved under ask or
// asked for by the user, after an error and after a lost lease. The next
// sweep leaves it held, and approve pushes M without a second hold.
func TestReleaseGateNeverBetweenPushAttempts(t *testing.T) {
	for way, value := range neverWays {
		for _, approved := range []bool{true, false} {
			for _, lost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, approved under ask %v, lost lease %v", way, approved, lost), func(t *testing.T) {
					e := newCIEnv(t)
					if approved {
						e.byRole()
					}
					e.green()
					if approved {
						e.approve()
					}
					g := e.leaseRelease(e.id)
					e.gateNever(value)
					if lost {
						e.expireLease()
					} else {
						if ans := e.complete(g, Completion{Error: "the remote is away"}); ans != AnsOK {
							t.Fatal(ans)
						}
						e.elapse(infraDelayFor(1))
					}
					if got := e.row(); got != "pushing|green" {
						t.Fatalf("release = %s before the next attempt", got)
					}
					if g := e.leaseGit(e.runner1); g != nil {
						t.Fatalf("a push was handed out under never: %+v", g)
					}
					line := e.wantHeld(releaseHeldNever)
					if strings.Contains(line, "main may already hold "+releaseM) != lost {
						t.Errorf("line = %q, an unclear push %v", line, lost)
					}
					job := e.int("SELECT push_job FROM releases WHERE id = ?", e.id)
					if got := e.str("SELECT status FROM jobs WHERE id = ?", job); got != statusCancelled {
						t.Errorf("the held push is %s", got)
					}
					events := e.int("SELECT COUNT(*) FROM events")
					e.elapse(time.Minute)
					if g := e.leaseGit(e.runner1); g != nil || e.int("SELECT COUNT(*) FROM events") != events {
						t.Errorf("after the next sweep: grant %+v, %d new events", g, e.int("SELECT COUNT(*) FROM events")-events)
					}
					e.wantHeld(releaseHeldNever)
					e.approve()
					e.elapse(time.Minute)
					e.pushesM()
				})
			}
		}
	}
}

// TestReleaseGateApprovedUnderNever: under never a queued push goes out
// when approved_gate holds an empty text, as an older build stored the gate
// unset, and is held when it is NULL: nobody approved the release.
func TestReleaseGateApprovedUnderNever(t *testing.T) {
	for _, stored := range []any{"", nil, GateNever, GateAsk, GateAuto} {
		t.Run(fmt.Sprintf("stored %q", fmt.Sprint(stored)), func(t *testing.T) {
			e := newCIEnv(t)
			e.green()
			e.gateNever(GateNever)
			e.exec("UPDATE releases SET approved_gate = ? WHERE id = ?", stored, e.id)
			if stored == "" || stored == GateNever {
				e.pushesM()
				return
			}
			if g := e.leaseGit(e.runner1); g != nil {
				t.Fatalf("grant = %+v, want the release held", g)
			}
			e.wantHeld(releaseHeldNever)
		})
	}
}

// TestReleaseHeldPushFailsNoPoll: the poll that meets a push the gate holds
// goes on and serves the next project's job.
func TestReleaseHeldPushFailsNoPoll(t *testing.T) {
	e := newCIEnv(t)
	e.green()
	e.gateNever(GateNever)
	second := e.secondProjectJob()
	if g := e.leaseGit(e.runner1); g == nil || g.JobID != second {
		t.Errorf("poll = %+v, want the second project's job %d", g, second)
	}
	e.wantHeld(releaseHeldNever)
}

// TestReleaseRejectAfterUnclearPush: the line and the rejection both say
// that the default branch may hold M, naming both, and only after an
// unclear push.
func TestReleaseRejectAfterUnclearPush(t *testing.T) {
	for _, unclear := range []bool{true, false} {
		t.Run(fmt.Sprint(unclear), func(t *testing.T) {
			e := newCIEnv(t)
			e.green()
			g := e.leaseRelease(e.id)
			if ans := e.complete(g, Completion{Error: "answer lost", PushStarted: unclear}); ans != AnsOK {
				t.Fatal(ans)
			}
			e.gateNever(GateNever)
			e.elapse(infraDelayFor(1))
			if g := e.leaseGit(e.runner1); g != nil {
				t.Fatalf("grant = %+v", g)
			}
			if line := e.wantHeld(releaseHeldNever); strings.Contains(line, "main may already hold "+releaseM) != unclear {
				t.Errorf("line = %q", line)
			}
			if _, err := e.eng.RejectRelease(e.ctx, e.id); err != nil {
				t.Fatal(err)
			}
			p := e.settled(e.id)
			if strings.Contains(p.Reason, "default branch main may already hold the candidate "+releaseM) != unclear || p.PushUnclear != unclear || p.Outcome != "rejected" {
				t.Errorf("release_settled = %+v", p)
			}
		})
	}
}

// TestReleaseHeldLineKeepsItsCommands: whatever the issues, the CI page,
// the names, the reason and the unclear push, the line fits its limit and
// holds the reason, M and both commands whole; the issues give way first.
func TestReleaseHeldLineKeepsItsCommands(t *testing.T) {
	long := strings.Repeat("a-very-long-name/", 12)
	var many []int
	for n := 1; n <= maxReleaseIssues; n++ {
		many = append(many, 1000+n)
	}
	issues, err := json.Marshal(many)
	if err != nil {
		t.Fatal(err)
	}
	const id = int64(1<<62 + 1)
	for _, issueText := range []string{"[]", "[12]", string(issues)} {
		for _, page := range []string{gatePage, gatePage + strings.Repeat("c", maxCIURL-len(gatePage))} {
			for _, name := range []string{"main", long} {
				for _, why := range []string{releaseHeldAsk, releaseHeldNever} {
					for _, unclear := range []bool{false, true} {
						r := &releaseRow{id: id, sha: "0123abc", resolved: releaseFull, issues: issueText, commitIssues: "[]",
							landTarget: name, defaultBranch: name, candidate: releaseM, ciURL: page, pushUnclear: unclear, address: name}
						line, err := releaseHeldLine(r, why)
						if err != nil {
							t.Fatal(err)
						}
						wantCommands(t, id, line)
						if len(line) > releaseLineLimit || !strings.Contains(line, "@"+releaseFull[:12]+" -> ") ||
							strings.Contains(line, why) != (why == releaseHeldNever) || strings.Contains(line, " may already hold "+releaseM) != unclear {
							t.Errorf("%d bytes: %q", len(line), line)
						}
						if len(page) < maxCIURL && name == "main" && !strings.Contains(line, page) {
							t.Errorf("line = %q gave up the CI page before the issues", line)
						}
						if issueText == string(issues) && !strings.Contains(line, "more") && !strings.Contains(line, "50 issues") && !strings.Contains(line, "1050") {
							t.Errorf("line = %q does not say it cut the issues", line)
						}
					}
				}
			}
		}
	}
}

// TestReleaseHeldLineNamesTheCommitsIssues: the line lists the request's
// issues and then the further ones the released commits name.
func TestReleaseHeldLineNamesTheCommitsIssues(t *testing.T) {
	r := &releaseRow{id: 5, resolved: releaseFull, issues: "[12]", commitIssues: `{"issues":[{"number":14},{"number":12}],"left_out":0}`,
		landTarget: "staging", defaultBranch: "main"}
	if line, err := releaseHeldLine(r, releaseHeldAsk); err != nil || !strings.Contains(line, "CI green, issues 12, 14, requested by the user; release:") {
		t.Errorf("line = %q, %v", line, err)
	}
}

// TestReleaseStatus: a live release is in status with its state and 12
// digits of the resolved commit, also when it was asked for with 7, and in
// no status once it settled or in another project's.
func TestReleaseStatus(t *testing.T) {
	e := newCIEnv(t)
	e.byRole()
	e.exec("UPDATE releases SET sha = ? WHERE id = ?", releaseFull[:7], e.id)
	want := StatusRelease{ID: e.id, ProjectID: e.project, State: "ci_wait", SHA: releaseFull[:12], LandTarget: "staging", DefaultBranch: "main", Commit: releaseM}
	read := func(project int64) []StatusRelease {
		t.Helper()
		info, err := e.eng.Status(e.ctx, project)
		if err != nil {
			t.Fatal(err)
		}
		return info.Releases
	}
	if got := read(e.project); len(got) != 1 || got[0] != want {
		t.Errorf("releases = %+v, want %+v", got, want)
	}
	if got := read(e.project + 1000); got != nil {
		t.Errorf("another project's status lists %+v", got)
	}
	e.green()
	if line := e.wantHeld(releaseHeldAsk); !strings.Contains(line, "staging@"+releaseFull[:12]+" -> main") {
		t.Errorf("line = %q, want 12 digits of the full id", line)
	}
	if _, err := e.eng.RejectRelease(e.ctx, e.id); err != nil {
		t.Fatal(err)
	}
	if got := read(e.project); got != nil {
		t.Errorf("a settled release is in status: %+v", got)
	}
}

// TestReleaseHeldInARemovedProject: a held release refuses the removal of
// its project by name; with cancel it settles once as error, with the words
// about M only after an unclear push, its entry is gone, neither decision
// reaches it, and the project registered again takes a new request.
func TestReleaseHeldInARemovedProject(t *testing.T) {
	for _, unclear := range []bool{false, true} {
		t.Run(fmt.Sprintf("unclear push %v", unclear), func(t *testing.T) {
			e := newCIEnv(t)
			e.byRole()
			e.green()
			e.exec("UPDATE releases SET push_unclear = ? WHERE id = ?", unclear, e.id)
			if _, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, false); !errors.Is(err, ErrProjectBusy) || !strings.Contains(fmt.Sprint(err), fmt.Sprintf("the live release %d;", e.id)) {
				t.Fatalf("remove = %v, want a refusal naming release %d", err, e.id)
			}
			e.wantHeld(releaseHeldAsk)
			if ans, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil || ans != AnsOK {
				t.Fatalf("remove with cancel = %s, %v", ans, err)
			}
			e.mustSweep()
			p := e.settled(e.id)
			if p.Outcome != ReleaseError || !strings.HasPrefix(p.Reason, "the project was removed") ||
				strings.Contains(p.Reason, "default branch main may already hold the candidate "+releaseM) != unclear {
				t.Errorf("release_settled = %+v", p)
			}
			if e.entry() != nil {
				t.Error("the needs-you entry outlived the project")
			}
			if _, err := e.eng.ApproveRelease(e.ctx, e.id); !errors.Is(err, ErrReleaseNotHeld) {
				t.Errorf("approve = %v", err)
			}
			if _, err := e.eng.RejectRelease(e.ctx, e.id); !errors.Is(err, ErrReleaseNotHeld) {
				t.Errorf("reject = %v", err)
			}
			if _, err := e.eng.SetProjectForeman(e.ctx, issueRepoGH, "claude", "sonnet"); err != nil {
				t.Fatal(err)
			}
			e.mustRequest()
		})
	}
}

// TestReleaseApprovalStartsThePushWindowAnew: an approval more than 3 hours
// after the first push error leaves the errors before it uncounted.
func TestReleaseApprovalStartsThePushWindowAnew(t *testing.T) {
	e := newCIEnv(t)
	e.eng.cfg.QueueTTL = 1000 * time.Hour
	g := e.greenPush()
	for n := 1; n <= 3; n++ {
		if ans := e.complete(g, Completion{Error: "push offline"}); ans != AnsOK {
			t.Fatal(ans)
		}
		if n < 3 {
			e.elapse(infraDelayFor(n))
			g = e.leaseRelease(e.id)
		}
	}
	e.gateNever(GateNever)
	e.elapse(infraDelayFor(3))
	if g := e.leaseGit(e.runner1); g != nil {
		t.Fatalf("grant = %+v", g)
	}
	e.elapseJump(infraRetryWindow + time.Hour)
	e.approve()
	// The approval's moment alone bounds the streak: with the cancelled push
	// between read as one more error, the earlier ones still do not count.
	e.exec(`UPDATE jobs SET result = '{"error":"push offline"}' WHERE kind = 'release' AND status = 'cancelled'`)
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		n, err := releaseErrorStreakTx(tx, e.project, e.id, ReleasePhasePush)
		if n != 0 {
			t.Errorf("the streak after the approval is %d", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if ans := e.complete(e.leaseRelease(e.id), Completion{Error: "push offline"}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.row(); got != "pushing|green" {
		t.Fatalf("release = %s, want the push retried", got)
	}
	if got := e.str("SELECT not_before FROM jobs WHERE id = (SELECT push_job FROM releases WHERE id = ?)", e.id); got != fmtTime(e.clock.Now().Add(infraDelayFor(1))) {
		t.Errorf("the first retry after the approval waits until %s", got)
	}
}

// TestReleaseGreenBeforeTheGate: a green release an older build left in
// ci_wait with no push job goes through the gate in one sweep, once; a read
// knows that the sweep is due; a removed project's stays as it is.
func TestReleaseGreenBeforeTheGate(t *testing.T) {
	for _, c := range []struct {
		gate string
		role bool
		want string
	}{
		{GateAuto, true, "pushing"}, {GateAuto, false, "pushing"},
		{GateAsk, true, "held"}, {GateAsk, false, "pushing"},
		{GateNever, true, "held"}, {GateNever, false, "held"},
	} {
		t.Run(fmt.Sprintf("%s, by a role %v", c.gate, c.role), func(t *testing.T) {
			e := newCIEnv(t)
			if c.role {
				e.byRole()
			}
			e.setting("gate_release", fmt.Sprintf("%q", c.gate))
			e.mustSweep()
			e.eng.WaitReleaseCI()
			if e.sweepDue() {
				t.Fatal("a sweep is due already")
			}
			e.exec("UPDATE releases SET ci_result = 'green', ci_url = ? WHERE id = ?", gatePage, e.id)
			if !e.sweepDue() {
				t.Error("no sweep is due for a green release the gate has not acted on")
			}
			e.mustSweep()
			if got := e.row(); got != c.want+"|green" {
				t.Fatalf("release = %s, want %s", got, c.want)
			}
			jobs := int64(0)
			if c.want == "held" {
				e.wantHeld(map[string]string{GateAsk: releaseHeldAsk, GateNever: releaseHeldNever}[c.gate])
			} else {
				jobs = 1
			}
			events := e.int("SELECT COUNT(*) FROM events")
			if e.sweepDue() {
				t.Error("a sweep is still due")
			}
			e.mustSweep()
			if e.int("SELECT COUNT(*) FROM events") != events || e.liveReleaseJobs() != jobs || e.row() != c.want+"|green" {
				t.Errorf("a second sweep changed the release: %s, %d jobs", e.row(), e.liveReleaseJobs())
			}
		})
	}
	e := newCIEnv(t)
	e.exec("UPDATE releases SET ci_result = 'green' WHERE id = ?", e.id)
	e.exec("UPDATE projects SET archived_at = ? WHERE id = ?", fmtTime(e.clock.Now()), e.project)
	events := e.int("SELECT COUNT(*) FROM events")
	e.mustSweep()
	if e.row() != "ci_wait|green" || e.int("SELECT COUNT(*) FROM events") != events || e.liveReleaseJobs() != 0 {
		t.Errorf("a removed project's release became %s", e.row())
	}
}
