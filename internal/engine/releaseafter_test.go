package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// pushedWith takes the release through its push with the after_release
// command set, and returns the after job the push queued.
func (e *ciEnv) pushedWith(command string) int64 {
	e.t.Helper()
	e.setting("after_release", fmt.Sprintf("%q", command))
	g := e.greenPush()
	if ans := e.answerPush(g, releasePushRecordFor(g, ReleasePushed), true, true); ans != AnsOK {
		e.t.Fatalf("complete the push = %s", ans)
	}
	if got := e.row(); got != "after_release|green" {
		e.t.Fatalf("release = %s, want its command to run", got)
	}
	return e.int("SELECT after_release_job FROM releases WHERE id = ?", e.id)
}

// leaseAfter leases the after job.
func (e *ciEnv) leaseAfter() *LeaseGrant {
	e.t.Helper()
	g := e.leaseRelease(e.id)
	if g.Release.Phase != ReleasePhaseAfter {
		e.t.Fatalf("grant = %+v, want the after phase", g.Release)
	}
	return g
}

func releaseAfterRecordFor(g *LeaseGrant, ended, reason string) ReleaseAfterRecord {
	return ReleaseAfterRecord{Ran: true, Ended: ended, Commit: g.Release.Commit,
		LandTarget: g.LandTarget, DefaultBranch: g.DefaultBranch, Reason: reason}
}

func afterCompletion(t *testing.T, rec ReleaseAfterRecord) Completion {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return Completion{Result: string(b)}
}

// wantAfter asserts that the release settled once as released with this
// after_release result, in the row, in one release_after and in
// release_settled, all naming the recorded branches and M.
func (e *ciEnv) wantAfter(result string) {
	e.t.Helper()
	p := e.settled(e.id)
	if p.Outcome != ReleaseReleased || p.AfterRelease != result || !strings.HasSuffix(p.Reason, "; after_release: "+result) {
		e.t.Errorf("release_settled = %+v, want released with after_release %q", p, result)
	}
	if row := e.str("SELECT after_release FROM releases WHERE id = ?", e.id); row != result {
		e.t.Errorf("row = %q, want %q", row, result)
	}
	if n := e.events("release_after"); n != 1 {
		e.t.Fatalf("%d release_after events, want 1", n)
	}
	var a eventPayload
	if err := json.Unmarshal([]byte(e.str("SELECT payload FROM events WHERE kind = 'release_after' AND json_extract(payload, '$.release') = ?", e.id)), &a); err != nil {
		e.t.Fatal(err)
	}
	if a.AfterRelease != result || a.SHA != releaseFull {
		e.t.Errorf("release_after = %+v, want %q", a, result)
	}
	for kind, ev := range map[string]eventPayload{"release_after": a, "release_settled": p} {
		if ev.Commit != releaseM || ev.LandTarget != "staging" || ev.DefaultBranch != "main" {
			e.t.Errorf("%s names %s, %s and %s; want M and the recorded branches", kind, ev.Commit, ev.LandTarget, ev.DefaultBranch)
		}
	}
	if n := e.events("release_merged"); n != 1 {
		e.t.Errorf("%d release_merged events, want the one move", n)
	}
}

// TestReleaseAfterGrant: the job goes only to a runner that offers
// after_release_label and knows release jobs. Its grant names the command,
// M, the check timeout and the recorded branches, though the project's own
// changed after the push.
func TestReleaseAfterGrant(t *testing.T) {
	e := newCIEnv(t)
	e.setting("after_release_label", `"deploy-box"`)
	e.setting("check_timeout_minutes", "7")
	job := e.pushedWith("./deploy")
	e.setting("land_target", `"next"`)
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	if g := e.leaseGit(e.runner1); g != nil {
		t.Fatalf("a runner without the label got %+v", g)
	}
	if g := e.lease(e.runner2, nil, []string{"git", "deploy-box"}); g != nil {
		t.Fatalf("a runner that does not know release jobs got %+v", g)
	}
	g := e.lease(e.runner1, nil, []string{"git", "deploy-box"})
	if g == nil || g.JobID != job || g.Release == nil {
		t.Fatalf("grant = %+v, want job %d", g, job)
	}
	if g.Release.Phase != ReleasePhaseAfter || g.Release.AfterRelease != "./deploy" || g.Release.Commit != releaseM ||
		g.LandTarget != "staging" || g.DefaultBranch != "main" || g.CheckTimeoutMinutes != 7 {
		t.Errorf("grant = %+v, release %+v", g, g.Release)
	}
	if ans := e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, ReleaseAfterPassed, ""))); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	e.wantAfter("passed")
}

// TestReleaseAfterResults: a success, a failure and a timeout are recorded
// and settle the release as released; only the last two need the user.
func TestReleaseAfterResults(t *testing.T) {
	for _, c := range []struct{ ended, reason, want string }{
		{ReleaseAfterPassed, "", "passed"},
		{ReleaseAfterFailed, "exit 3: no\nroute", "failed: exit 3: no route"},
		{ReleaseAfterTimedOut, "timed out after 10m", "failed: timed out after 10m"},
		{ReleaseAfterTimedOut, "", "failed: timed out"},
	} {
		t.Run(c.want, func(t *testing.T) {
			e := newCIEnv(t)
			e.pushedWith("./deploy")
			g := e.leaseAfter()
			if ans := e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, c.ended, c.reason))); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			e.wantAfter(c.want)
			it := e.entry()
			if failed := c.ended != ReleaseAfterPassed; (it != nil) != failed {
				t.Errorf("entry = %+v, want one %v", it, failed)
			} else if failed && it.Reason != fmt.Sprintf("release %d: after_release %s", e.id, c.want) {
				t.Errorf("entry = %q", it.Reason)
			}
			if n := e.liveReleaseJobs(); n != 0 {
				t.Errorf("%d live jobs", n)
			}
			e.mustRequest()
		})
	}
}

// TestReleaseAfterWordsAreBounded: a long failure leaves room for the
// branch and M in the settlement's reason.
func TestReleaseAfterWordsAreBounded(t *testing.T) {
	e := newCIEnv(t)
	e.pushedWith("./deploy")
	g := e.leaseAfter()
	e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, ReleaseAfterFailed, "exit 1: "+strings.Repeat("long words ", 1000))))
	p := e.settled(e.id)
	if len(p.AfterRelease) > maxReleaseAfter || len(p.Reason) > maxReleaseReason || !strings.HasSuffix(p.Reason, p.AfterRelease) || !strings.Contains(p.Reason, releaseM) {
		t.Errorf("result of %d and reason of %d bytes: %q", len(p.AfterRelease), len(p.Reason), p.Reason)
	}
}

// remove removes the project with cancel.
func (e *ciEnv) remove() {
	e.t.Helper()
	if ans, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil || ans != AnsOK {
		e.t.Fatalf("remove = %s, %v", ans, err)
	}
}

// TestReleaseAfterLostResult: on every path that ends a leased after job
// without a result the job is never leased again, the release settles once
// as released with the result unknown, and a late answer of any sort
// changes nothing.
func TestReleaseAfterLostResult(t *testing.T) {
	ok := func(e *ciEnv, what string, ans Answer, err error) {
		e.t.Helper()
		if err != nil || ans != AnsOK {
			e.t.Fatalf("%s = %s, %v", what, ans, err)
		}
	}
	for name, lose := range map[string]func(e *ciEnv, g *LeaseGrant){
		"expired lease": func(e *ciEnv, _ *LeaseGrant) { e.expireLease() },
		"expired lease, met by a late completion": func(e *ciEnv, g *LeaseGrant) {
			e.clock.Advance(e.eng.cfg.LeaseTTL + time.Second)
			if ans := e.complete(g, afterCompletion(e.t, releaseAfterRecordFor(g, ReleaseAfterPassed, ""))); ans != AnsGone {
				e.t.Fatalf("the completion that met the lapse = %s", ans)
			}
		},
		"expired lease, met by a poll": func(e *ciEnv, _ *LeaseGrant) {
			e.clock.Advance(e.eng.cfg.LeaseTTL + time.Second)
			if next := e.leaseGit(e.runner1); next != nil {
				e.t.Fatalf("the poll got %+v", next)
			}
		},
		"Release": func(e *ciEnv, g *LeaseGrant) {
			ans, err := e.eng.Release(e.ctx, e.runner1, g.JobID, g.LeaseID, "cannot run it")
			ok(e, "release", ans, err)
			if again := e.release(e.runner1, g, "cannot run it"); again != AnsAlready {
				e.t.Errorf("the repeated release = %s", again)
			}
		},
		"ReleaseCut": func(e *ciEnv, g *LeaseGrant) {
			ans, err := e.eng.ReleaseCut(e.ctx, e.runner1, g.JobID, g.LeaseID, "runner shutting down")
			ok(e, "release", ans, err)
		},
		"cancel": func(e *ciEnv, g *LeaseGrant) { ok(e, "cancel", e.cancel(g.JobID), nil) },
		"epoch fence": func(e *ciEnv, g *LeaseGrant) {
			if _, err := e.eng.BumpFenceEpoch(e.ctx); err != nil {
				e.t.Fatal(err)
			}
			if ans := e.complete(g, afterCompletion(e.t, releaseAfterRecordFor(g, ReleaseAfterPassed, ""))); ans != AnsStaleEpoch {
				e.t.Fatalf("the fenced completion = %s", ans)
			}
			e.expireLease()
		},
		"error completion": func(e *ciEnv, g *LeaseGrant) {
			ok(e, "complete", e.complete(g, Completion{Error: "names no after_release command; nothing ran", ErrorKind: ErrorKindInfra}), nil)
		},
		"unreadable completion": func(e *ciEnv, g *LeaseGrant) {
			ok(e, "complete", e.complete(g, Completion{Result: "passed"}), nil)
		},
		"completion that does not say it ran": func(e *ciEnv, g *LeaseGrant) {
			rec := releaseAfterRecordFor(g, ReleaseAfterPassed, "")
			rec.Ran = false
			ok(e, "complete", e.complete(g, afterCompletion(e.t, rec)), nil)
		},
		"completion without an ending": func(e *ciEnv, g *LeaseGrant) {
			ok(e, "complete", e.complete(g, afterCompletion(e.t, releaseAfterRecordFor(g, "", ""))), nil)
		},
		"completion of another commit": func(e *ciEnv, g *LeaseGrant) {
			rec := releaseAfterRecordFor(g, ReleaseAfterPassed, "")
			rec.Commit = releaseOld
			ok(e, "complete", e.complete(g, afterCompletion(e.t, rec)), nil)
		},
		"queued again by a store of unknown make": func(e *ciEnv, g *LeaseGrant) {
			e.exec("UPDATE jobs SET status = 'queued', lease_id = NULL, lease_owner = NULL, lease_expires_at = NULL, attempts = 0 WHERE id = ?", g.JobID)
			if next := e.leaseGit(e.runner1); next != nil {
				e.t.Fatalf("the job was leased twice: %+v", next)
			}
		},
		"project removed": func(e *ciEnv, _ *LeaseGrant) { e.remove() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newCIEnv(t)
			job := e.pushedWith("./deploy")
			g := e.leaseAfter()
			lose(e, g)
			result := e.str("SELECT after_release FROM releases WHERE id = ?", e.id)
			if !strings.HasPrefix(result, fmt.Sprintf("unknown (job %d ended without a result)", job)) {
				t.Errorf("result = %q", result)
			}
			e.wantAfter(result)

			events := e.int("SELECT COUNT(*) FROM events WHERE kind LIKE 'release%'")
			if ans := e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, ReleaseAfterPassed, ""))); ans == AnsOK {
				t.Error("a late completion was accepted")
			}
			if ans, _, err := e.eng.Heartbeat(e.ctx, e.runner1, g.JobID, g.LeaseID, Progress{}); err != nil || ans == AnsOK {
				t.Errorf("a late heartbeat = %s, %v", ans, err)
			}
			if ans := e.release(e.runner1, g, "late"); ans == AnsOK {
				t.Error("a late release was accepted")
			}
			// Past the recovery's hold and the release's exclusion.
			e.elapse(e.eng.cfg.LeaseTTL + e.eng.cfg.ReleaseExclude + time.Minute)
			for _, runner := range []int64{e.runner1, e.runner2} {
				if next := e.leaseGit(runner); next != nil {
					t.Errorf("runner %d got %+v", runner, next)
				}
			}
			e.wantAfter(result)
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind LIKE 'release%'"); n != events {
				t.Errorf("%d release events, %d before the late answers", n, events)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'job_leased' AND job_id = ?", job); n != 1 {
				t.Errorf("the job was leased %d times", n)
			}
			if name == "project removed" {
				if it := e.entry(); it != nil {
					t.Errorf("a removed project has the entry %+v", it)
				}
				e.exec("UPDATE projects SET archived_at = NULL WHERE id = ?", e.project) // what a registration does to the row
			} else if it := e.entry(); it == nil || !strings.HasPrefix(it.Reason, fmt.Sprintf("release %d: after_release unknown", e.id)) {
				t.Errorf("entry = %+v", it)
			}
			e.mustRequest()
		})
	}
}

// TestReleaseAfterNeverLeased: an after job that ends before any runner
// took it settles its release as released too, with words that say that the
// command never ran.
func TestReleaseAfterNeverLeased(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(e *ciEnv, job int64)
		want string
	}{
		"queue TTL": {func(e *ciEnv, _ int64) {
			e.eng.cfg.QueueTTL = 10 * time.Minute
			e.elapse(9 * time.Minute)
			if got := e.row(); got != "after_release|green" {
				e.t.Fatalf("release = %s before the TTL", got)
			}
			e.elapse(5 * time.Minute)
		}, "queue TTL exceeded"},
		"cancel":          {func(e *ciEnv, job int64) { e.cancel(job) }, "cancelled"},
		"project removed": {func(e *ciEnv, _ int64) { e.remove() }, "project removed"},
		"release in another phase": {func(e *ciEnv, _ int64) {
			e.exec("UPDATE releases SET state = 'held' WHERE id = ?", e.id)
			if g := e.leaseGit(e.runner1); g != nil {
				e.t.Fatalf("the poll got %+v", g)
			}
		}, "not in the phase"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCIEnv(t)
			job := e.pushedWith("./deploy")
			c.end(e, job)
			e.mustSweep()
			result := e.str("SELECT after_release FROM releases WHERE id = ?", e.id)
			if !strings.HasPrefix(result, fmt.Sprintf("unknown (job %d never ran): ", job)) || !strings.Contains(result, c.want) {
				t.Errorf("result = %q, want it never ran: %s", result, c.want)
			}
			e.wantAfter(result)
			if name == "project removed" {
				if it := e.entry(); it != nil {
					t.Errorf("a removed project has the entry %+v", it)
				}
				e.exec("UPDATE projects SET archived_at = NULL WHERE id = ?", e.project) // what a registration does to the row
			}
			e.mustRequest()
		})
	}
}

// TestReleaseAfterJobOfASettledRelease: a queued after job whose release is
// settled already is ended by the poll, which fails for nobody and hands
// out the next project's job.
func TestReleaseAfterJobOfASettledRelease(t *testing.T) {
	e := newCIEnv(t)
	job := e.pushedWith("./deploy")
	e.exec("UPDATE releases SET state = 'settled', outcome = 'released', settled_at = created_at WHERE id = ?", e.id)
	second := e.secondProjectJob()
	if g := e.leaseGit(e.runner1); g == nil || g.JobID != second {
		t.Errorf("the poll = %+v, want job %d", g, second)
	}
	if s := e.str("SELECT status FROM jobs WHERE id = ?", job); s != statusCancelled {
		t.Errorf("the dead job is %s", s)
	}
	if n := e.events("release_settled") + e.events("release_after"); n != 0 {
		t.Errorf("%d events for a release settled before", n)
	}
}

// TestReleaseAfterEngineRestart: a new engine on the same store takes the
// result of a command that ran through the restart, and ends the release
// as unknown only when the lease runs out.
func TestReleaseAfterEngineRestart(t *testing.T) {
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprint("answered ", answered), func(t *testing.T) {
			e := newCIEnv(t)
			job := e.pushedWith("./deploy")
			g := e.leaseAfter()
			e.eng = New(e.st, e.eng.cfg)
			e.mustSweep()
			if got := e.row(); got != "after_release|green" || e.events("release_merged") != 1 {
				t.Fatalf("release = %s after the restart", got)
			}
			if !answered {
				e.expireLease()
				e.wantAfter(fmt.Sprintf("unknown (job %d ended without a result): the lease expired", job))
				return
			}
			if ans := e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, ReleaseAfterPassed, ""))); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			e.wantAfter("passed")
		})
	}
}

// TestReleaseAfterCommandCleared: with after_release cleared between the
// push and the lease the poll hands out no job for it and goes on to the
// next project's. The release settles once as not run, which needs nobody.
func TestReleaseAfterCommandCleared(t *testing.T) {
	e := newCIEnv(t)
	job := e.pushedWith("./deploy")
	if _, err := e.eng.SetProjectSettings(e.ctx, issueRepoGH, map[string]string{SettingAfterRelease: ""}); err != nil {
		t.Fatal(err)
	}
	second := e.secondProjectJob()
	if g := e.leaseGit(e.runner1); g == nil || g.JobID != second {
		t.Fatalf("the poll = %+v, want job %d", g, second)
	}
	e.wantAfter("not run (after_release is no longer set)")
	if s := e.str("SELECT status FROM jobs WHERE id = ?", job); s != statusCancelled {
		t.Errorf("the after job is %s", s)
	}
	events := e.int("SELECT COUNT(*) FROM events")
	e.mustSweep()
	e.wantAfter("not run (after_release is no longer set)")
	if n := e.int("SELECT COUNT(*) FROM events"); n != events {
		t.Errorf("the sweep after it recorded %d events", n-events)
	}
	if it := e.entry(); it != nil {
		t.Errorf("entry = %+v, want none", it)
	}
	e.mustRequest()
}

// TestReleaseAfterCommandChanged: a command changed between the push and
// the lease runs in its new form, at the recorded M.
func TestReleaseAfterCommandChanged(t *testing.T) {
	e := newCIEnv(t)
	e.pushedWith("./deploy")
	e.setting("after_release", `"./deploy-fixed"`)
	if g := e.leaseAfter(); g.Release.AfterRelease != "./deploy-fixed" || g.Release.Commit != releaseM {
		t.Errorf("grant = %+v", g.Release)
	}
}

// TestReleaseAfterEntryClears: the needs-you entry goes when the project's
// next release settles, whatever its outcome, and 7 days after it was
// raised; a next release that is still live leaves it.
func TestReleaseAfterEntryClears(t *testing.T) {
	failed := func() *ciEnv {
		e := newCIEnv(t)
		e.pushedWith("./deploy")
		g := e.leaseAfter()
		e.complete(g, afterCompletion(t, releaseAfterRecordFor(g, ReleaseAfterFailed, "exit 1")))
		if e.entry() == nil {
			t.Fatal("a failed after_release raised no entry")
		}
		return e
	}
	e := failed()
	next := e.mustRequest()
	if e.entry() == nil {
		t.Error("a live release took the entry down")
	}
	e.answerMerge(next, ReleaseMergeRecord{Outcome: ReleaseAlreadyReleased, ResolvedSHA: releaseFull, Reason: "released before"})
	if it := e.entry(); it != nil {
		t.Errorf("the next settled release left %+v", it)
	}

	e = failed()
	e.clock.Advance(releaseAfterKeep - time.Minute)
	if e.entry() == nil {
		t.Error("the entry went before 7 days")
	}
	e.clock.Advance(2 * time.Minute)
	if it := e.entry(); it != nil {
		t.Errorf("after 7 days there is still %+v", it)
	}
}
