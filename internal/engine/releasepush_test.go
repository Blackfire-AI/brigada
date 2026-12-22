package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// greenPush turns the CI wait green under auto and leases the push it queued.
func (e *ciEnv) greenPush() *LeaseGrant {
	e.t.Helper()
	e.setting("gate_release", `"auto"`)
	e.late(ciAnswer{result: ciGreen, url: "https://forge.invalid/green"})
	if got := e.row(); got != "pushing|green" {
		e.t.Fatalf("release = %s, want its push", got)
	}
	return e.leaseRelease(e.id)
}

func releasePushRecordFor(g *LeaseGrant, outcome string) ReleasePushRecord {
	return ReleasePushRecord{Outcome: outcome, Commit: g.Release.Commit,
		DefaultBranch: g.DefaultBranch, OldDefaultHead: g.Release.OldDefaultHead}
}

func (e *ciEnv) answerPush(g *LeaseGrant, rec ReleasePushRecord, started, clear bool) Answer {
	e.t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.complete(g, Completion{Result: string(b), PushStarted: started, PushClear: clear})
}

// TestReleaseGreenQueuesPushOnlyUnderAuto: of a role's release the gate
// queues the push under auto alone, and holds it under ask and never. The
// push grant keeps the row's branches and old head over later settings.
func TestReleaseGreenQueuesPushOnlyUnderAuto(t *testing.T) {
	for _, gate := range []string{GateAuto, GateAsk, GateNever} {
		t.Run(gate, func(t *testing.T) {
			e := newCIEnv(t)
			e.byRole()
			e.setting("gate_release", fmt.Sprintf("%q", gate))
			e.late(ciAnswer{result: ciGreen})
			if gate != GateAuto {
				if got := e.row(); got != "held|green" || e.liveReleaseJobs() != 0 {
					t.Errorf("release = %s with %d live jobs, want it held with no push", got, e.liveReleaseJobs())
				}
				return
			}
			e.setting("land_target", `"next"`)
			e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			g := e.leaseRelease(e.id)
			if g.LandTarget != "staging" || g.DefaultBranch != "main" || g.Release.Commit != releaseM || g.Release.OldDefaultHead != releaseOld {
				t.Errorf("grant = %+v, release %+v; want the row's branches, M and old head", g, g.Release)
			}
			if ans := e.answerPush(g, releasePushRecordFor(g, ReleasePushed), true, true); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			p := e.settled(e.id)
			if p.Outcome != ReleaseReleased || p.PushUnclear {
				t.Errorf("release_settled = %+v", p)
			}
			var merged eventPayload
			if err := json.Unmarshal([]byte(e.str("SELECT payload FROM events WHERE kind = 'release_merged'")), &merged); err != nil {
				t.Fatal(err)
			}
			if merged.Commit != releaseM || merged.DefaultBranch != "main" || merged.OldDefaultHead != releaseOld {
				t.Errorf("release_merged = %+v", merged)
			}
		})
	}
}

// TestReleasePushBranchChanges: changing land_target and, separately, the
// project's default branch between queue and lease redirects neither push.
func TestReleasePushBranchChanges(t *testing.T) {
	for _, change := range []string{"land_target", "default_branch"} {
		t.Run(change, func(t *testing.T) {
			e := newCIEnv(t)
			e.setting("gate_release", `"auto"`)
			e.late(ciAnswer{result: ciGreen})
			if change == "land_target" {
				e.setting("land_target", `"next"`)
			} else {
				e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			}
			g := e.leaseRelease(e.id)
			if g.LandTarget != "staging" || g.DefaultBranch != "main" || g.Release.Commit != releaseM {
				t.Errorf("grant = %+v, release %+v; want the row's staging, main and M", g, g.Release)
			}
		})
	}
}

// TestReleasePushOutcomesSettle covers success on a repeated push, a moved
// branch, an ordinary refusal, a missing branch and a terminal local error.
func TestReleasePushOutcomesSettle(t *testing.T) {
	for _, c := range []struct {
		name       string
		outcome    string
		unclear    bool
		want       string
		wantFlag   bool
		wantReason []string
	}{
		{name: "pushed", outcome: ReleasePushed, unclear: true, want: ReleaseReleased},
		{name: "moved", outcome: ReleaseDefaultMoved, want: ReleaseDefaultMoved, wantReason: []string{"outside commit stays"}},
		{name: "refused", outcome: ReleasePushRefused, want: ReleasePushRefused, wantReason: []string{"protected"}},
		{name: "missing", outcome: ReleasePushRefused, unclear: true, want: ReleasePushRefused, wantFlag: true,
			wantReason: []string{"this attempt pushed nothing", "an earlier push may have reached main", releaseM}},
		{name: "bad old head", outcome: ReleaseError, want: ReleaseError, wantReason: []string{"no full old default head"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCIEnv(t)
			g := e.greenPush()
			if c.unclear {
				e.exec("UPDATE releases SET push_unclear = 1 WHERE id = ?", e.id)
			}
			rec := releasePushRecordFor(g, c.outcome)
			rec.MissingDefaultBranch = c.name == "missing"
			rec.Reason = map[string]string{"refused": "protected", "bad old head": "no full old default head"}[c.name]
			if ans := e.answerPush(g, rec, true, true); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			p := e.settled(e.id)
			if p.Outcome != c.want || p.PushUnclear != c.wantFlag {
				t.Errorf("release_settled = %+v, want outcome %s and unclear %v", p, c.want, c.wantFlag)
			}
			for _, want := range c.wantReason {
				if !strings.Contains(p.Reason, want) {
					t.Errorf("reason = %q, want %q", p.Reason, want)
				}
			}
			if got := e.int("SELECT push_unclear FROM releases WHERE id = ?", e.id); got != 0 && !c.wantFlag {
				t.Errorf("push_unclear = %d", got)
			}
			if e.liveReleaseJobs() != 0 {
				t.Errorf("%d live jobs, want no retry or after job", e.liveReleaseJobs())
			}
			if c.outcome == ReleasePushed {
				if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_merged'"); n != 1 {
					t.Errorf("%d release_merged events", n)
				}
			} else if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_merged'"); n != 0 {
				t.Errorf("%d release_merged events for a failed push", n)
			}
			e.mustRequest()
		})
	}
}

// TestReleasePushWithAfterRelease: with a command set the pushed release
// moves on to after_release with its one job queued, labelled git by
// default, and stays live: nothing is settled and a new request is refused.
func TestReleasePushWithAfterRelease(t *testing.T) {
	e := newCIEnv(t)
	job := e.pushedWith("./deploy")
	if got := e.str("SELECT status || '|' || labels FROM jobs WHERE id = ?", job); got != `queued|["git"]` {
		t.Errorf("after job = %s", got)
	}
	if n := e.events("release_merged"); n != 1 || e.liveReleaseJobs() != 1 || e.events("release_settled") != 0 {
		t.Errorf("%d release_merged events, %d live jobs and %d settlements, want one move, one job and none", n, e.liveReleaseJobs(), e.events("release_settled"))
	}
	if _, err := e.request(); err == nil {
		t.Error("a request beside the live release was accepted")
	}
}

// spendPush fails every attempt of the release's push with c until no job
// is left, and returns the settlement.
func (e *ciEnv) spendPush(g *LeaseGrant, c Completion) eventPayload {
	e.t.Helper()
	for n := 1; ; n++ {
		if ans := e.complete(g, c); ans != AnsOK {
			e.t.Fatalf("complete = %s", ans)
		}
		if e.liveReleaseJobs() == 0 {
			return e.settled(e.id)
		}
		if n > 60 {
			e.t.Fatal("push errors did not spend their window")
		}
		e.elapse(infraDelayFor(60)) // the longest wait, whatever the streak
		g = e.leaseRelease(e.id)
	}
}

// TestReleasePushErrorsBeforeAnyPush: a window spent without a push started
// settles as error with neither the flag nor its sentence.
func TestReleasePushErrorsBeforeAnyPush(t *testing.T) {
	e := newCIEnv(t)
	e.eng.cfg.QueueTTL = 1000 * time.Hour
	p := e.spendPush(e.greenPush(), Completion{Error: "the remote is away"})
	if p.Outcome != ReleaseError || p.PushUnclear || strings.Contains(p.Reason, "may already hold") || !strings.Contains(p.Reason, "the remote is away") {
		t.Errorf("release_settled = %+v, want a plain error", p)
	}
	e.mustRequest()
}

// TestReleasePushUnclearWordsAreNeverCut: a reason that fills the bound
// gives way to the words naming the branch and M.
func TestReleasePushUnclearWordsAreNeverCut(t *testing.T) {
	e := newCIEnv(t)
	g := e.greenPush()
	e.exec("UPDATE releases SET push_unclear = 1 WHERE id = ?", e.id)
	rec := releasePushRecordFor(g, ReleaseError)
	rec.Reason = strings.Repeat("long words ", 2*maxReleaseReason/10)
	if ans := e.answerPush(g, rec, false, false); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.settled(e.id)
	if len(p.Reason) > maxReleaseReason || !p.PushUnclear || !strings.Contains(p.Reason, "main may already hold the candidate "+releaseM+"; check that branch") {
		t.Errorf("reason of %d bytes = %q", len(p.Reason), p.Reason)
	}
}

// TestReleasePushMissingBranchWords: without an earlier unclear push the
// settlement says that nothing was pushed, and names `brigada init` only
// while the project still records the missing branch. Nothing is retried
// and after_release isn't run.
func TestReleasePushMissingBranchWords(t *testing.T) {
	for _, corrected := range []bool{false, true} {
		t.Run(fmt.Sprint("corrected ", corrected), func(t *testing.T) {
			e := newCIEnv(t)
			e.setting("after_release", `"./deploy"`)
			g := e.greenPush()
			if corrected {
				e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			}
			rec := releasePushRecordFor(g, ReleasePushRefused)
			rec.MissingDefaultBranch = true
			if ans := e.answerPush(g, rec, false, false); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			p := e.settled(e.id)
			if p.Outcome != ReleasePushRefused || p.PushUnclear || strings.Contains(p.Reason, "earlier push") || strings.Contains(p.Reason, "after_release") {
				t.Errorf("release_settled = %+v", p)
			}
			for _, want := range []string{"the default branch main is not on the remote", "nothing was pushed", "a new request uses the project's present branches"} {
				if !strings.Contains(p.Reason, want) {
					t.Errorf("reason = %q, want %q", p.Reason, want)
				}
			}
			if strings.Contains(p.Reason, "brigada init") == corrected {
				t.Errorf("reason = %q, project corrected %v", p.Reason, corrected)
			}
			if n := e.liveReleaseJobs(); n != 0 {
				t.Errorf("%d live jobs, want no retry", n)
			}
			e.mustRequest()
		})
	}
}

// TestReleasePushErrorsRememberUnclear: failures before a push preserve the
// flag, a started failure without an answer sets it, the spent window keeps
// it in the reason and event, and a later clear success clears it.
func TestReleasePushErrorsRememberUnclear(t *testing.T) {
	e := newCIEnv(t)
	e.eng.cfg.QueueTTL = 1000 * time.Hour
	g := e.greenPush()
	if ans := e.complete(g, Completion{Error: "before the push"}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.int("SELECT push_unclear FROM releases WHERE id = ?", e.id); got != 0 {
		t.Fatalf("an error before the push set the flag")
	}
	e.elapse(infraDelayFor(1))
	g = e.leaseRelease(e.id)
	if ans := e.complete(g, Completion{Error: "answer lost", PushStarted: true}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.int("SELECT push_unclear FROM releases WHERE id = ?", e.id); got != 1 {
		t.Fatalf("an unclear push did not set the flag")
	}
	e.elapse(infraDelayFor(2))
	p := e.spendPush(e.leaseRelease(e.id), Completion{Error: "before the push"})
	if p.Outcome != ReleaseError || !p.PushUnclear || !strings.Contains(p.Reason, "default branch main may already hold the candidate "+releaseM) {
		t.Errorf("release_settled = %+v", p)
	}

	// With the remote back in time, the clear answer clears the flag; until
	// then a failure before the push keeps it.
	next := newCIEnv(t)
	g = next.greenPush()
	if ans := next.complete(g, Completion{Error: "answer lost", PushStarted: true}); ans != AnsOK {
		t.Fatal(ans)
	}
	next.elapse(infraDelayFor(1))
	g = next.leaseRelease(next.id)
	if ans := next.complete(g, Completion{Error: "before the push"}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := next.int("SELECT push_unclear FROM releases WHERE id = ?", next.id); got != 1 {
		t.Errorf("a failure before the later push cleared or changed the flag: %d", got)
	}
	next.elapse(infraDelayFor(2))
	g = next.leaseRelease(next.id)
	if ans := next.answerPush(g, releasePushRecordFor(g, ReleasePushed), true, true); ans != AnsOK {
		t.Fatal(ans)
	}
	if p := next.settled(next.id); p.Outcome != ReleaseReleased || p.PushUnclear {
		t.Errorf("release_settled = %+v, want released with the flag cleared", p)
	}
	if got := next.int("SELECT push_unclear FROM releases WHERE id = ?", next.id); got != 0 {
		t.Errorf("push_unclear = %d after a clear answer", got)
	}
}

// TestReleasePushLeaseEndSetsUnclear: release and expiry requeue the same
// job, but already remember that its runner may have pushed.
func TestReleasePushLeaseEndSetsUnclear(t *testing.T) {
	for _, released := range []bool{false, true} {
		t.Run(map[bool]string{false: "expired", true: "released"}[released], func(t *testing.T) {
			e := newCIEnv(t)
			g := e.greenPush()
			if released {
				if ans := e.release(e.runner1, g, "runner stopping"); ans != AnsOK {
					t.Fatal(ans)
				}
			} else {
				e.expireLease()
			}
			if got := e.str("SELECT push_unclear FROM releases WHERE id = ?", e.id); got != "1" {
				t.Errorf("push_unclear = %s", got)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != statusQueued {
				t.Errorf("job = %s, want requeued", got)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_settled'"); n != 0 {
				t.Errorf("%d settlements, want the retry live", n)
			}
		})
	}
}

// TestReleasePushEndSettles covers each terminal job end, leased and never
// leased, the once-only settlement and a new request.
func TestReleasePushEndSettles(t *testing.T) {
	for _, c := range []struct {
		name    string
		leased  bool
		end     func(*ciEnv, *LeaseGrant)
		unclear bool
		want    string
	}{
		{name: "cancel leased", leased: true, unclear: true, want: "was cancelled",
			end: func(e *ciEnv, g *LeaseGrant) { e.cancel(g.JobID) }},
		{name: "cancel never leased", want: "was cancelled",
			end: func(e *ciEnv, g *LeaseGrant) { e.cancel(e.int("SELECT push_job FROM releases WHERE id = ?", e.id)) }},
		{name: "queue TTL", want: "queue TTL exceeded",
			end: func(e *ciEnv, g *LeaseGrant) {
				e.eng.cfg.QueueTTL = time.Minute
				e.elapse(2 * time.Minute)
			}},
		{name: "spent attempts", leased: true, unclear: true, want: "runner lost 1 times",
			end: func(e *ciEnv, g *LeaseGrant) {
				e.eng.cfg.MaxAttempts = 1
				e.expireLease()
				if next := e.leaseGit(e.runner1); next != nil {
					t.Errorf("spent job leased again: %+v", next)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCIEnv(t)
			var g *LeaseGrant
			if c.leased {
				g = e.greenPush()
			} else {
				e.setting("gate_release", `"auto"`)
				e.late(ciAnswer{result: ciGreen})
			}
			c.end(e, g)
			e.mustSweep()
			p := e.settled(e.id)
			if p.Outcome != ReleaseError || p.PushUnclear != c.unclear || !strings.Contains(p.Reason, c.want) {
				t.Errorf("release_settled = %+v, want %q and unclear %v", p, c.want, c.unclear)
			}
			if got := strings.Contains(p.Reason, "may already hold"); got != c.unclear {
				t.Errorf("reason = %q, unclear words %v", p.Reason, got)
			}
			events := e.int("SELECT COUNT(*) FROM events")
			if g != nil {
				if ans := e.answerPush(g, releasePushRecordFor(g, ReleasePushed), true, true); ans == AnsOK {
					t.Error("a late completion was accepted")
				}
				e.mustSweep()
			}
			if got := e.int("SELECT COUNT(*) FROM events"); got != events {
				t.Errorf("late completion added events: %d to %d", events, got)
			}
			e.mustRequest()
		})
	}
}

// TestReleasePushOfRemovedProjectSettles: removal refuses live work without
// cancel, and with cancel the sweep settles even though the project is gone.
func TestReleasePushOfRemovedProjectSettles(t *testing.T) {
	for _, leased := range []bool{false, true} {
		t.Run(fmt.Sprint("leased ", leased), func(t *testing.T) {
			e := newCIEnv(t)
			if leased {
				e.greenPush()
			} else {
				e.setting("gate_release", `"auto"`)
				e.late(ciAnswer{result: ciGreen})
			}
			if _, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, false); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("release %d", e.id)) {
				t.Fatalf("removal without cancel = %v, want the release named", err)
			}
			if ans, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil || ans != AnsOK {
				t.Fatalf("removal with cancel = %s, %v", ans, err)
			}
			e.mustSweep()
			p := e.settled(e.id)
			if p.Outcome != ReleaseError || p.PushUnclear != leased || strings.Contains(p.Reason, "may already hold") != leased {
				t.Errorf("release_settled = %+v, leased %v", p, leased)
			}
			e.exec("UPDATE projects SET archived_at = NULL WHERE id = ?", e.project)
			e.mustRequest()
		})
	}
}

// TestReleaseDeadPushFailsNoPoll: a stale queued push is cancelled and the
// same walk serves the next project's job.
func TestReleaseDeadPushFailsNoPoll(t *testing.T) {
	e := newCIEnv(t)
	e.setting("gate_release", `"auto"`)
	e.late(ciAnswer{result: ciGreen})
	job := e.int("SELECT push_job FROM releases WHERE id = ?", e.id)
	e.exec("UPDATE releases SET state = 'settled', outcome = 'red', settled_at = created_at WHERE id = ?", e.id)
	second := e.secondProjectJob()
	if g := e.leaseGit(e.runner1); g == nil || g.JobID != second {
		t.Errorf("poll = %+v, want the second project's job %d", g, second)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", job); got != statusCancelled {
		t.Errorf("dead push = %s", got)
	}
}

// TestReleasePushRetryWindowIsItsOwn: merge errors and another release's
// spent push window do not move the first push retry off infraDelayFor(1).
func TestReleasePushRetryWindowIsItsOwn(t *testing.T) {
	raw := newReleaseJobEnv(t)
	id := raw.mustRequest()
	e := &ciEnv{issueEnv: raw, id: id}
	e.eng.cfg.QueueTTL = 1000 * time.Hour
	if d := e.failMerge(id, ErrorKindInfra); d != infraDelayFor(1) {
		t.Fatal(d)
	}
	e.elapse(infraDelayFor(1))
	e.answerMerge(id, mergedRecord(id))
	g := e.greenPush()
	if ans := e.complete(g, Completion{Error: "push offline", PushStarted: true}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.str("SELECT not_before FROM jobs WHERE id = (SELECT push_job FROM releases WHERE id = ?)", e.id); got != fmtTime(e.clock.Now().Add(infraDelayFor(1))) {
		t.Errorf("first push retry after merge errors = %s", got)
	}
	e.elapse(infraDelayFor(1))
	e.spendPush(e.leaseRelease(e.id), Completion{Error: "push offline", PushStarted: true})
	next := e.mustRequest()
	e.answerMerge(next, mergedRecord(next))
	e.id = next
	g = e.greenPush()
	if ans := e.complete(g, Completion{Error: "push offline", PushStarted: true}); ans != AnsOK {
		t.Fatal(ans)
	}
	if got := e.str("SELECT not_before FROM jobs WHERE id = (SELECT push_job FROM releases WHERE id = ?)", next); got != fmtTime(e.clock.Now().Add(infraDelayFor(1))) {
		t.Errorf("next release's first push retry = %s", got)
	}
}
