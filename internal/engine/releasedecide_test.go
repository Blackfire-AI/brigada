package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// held writes a release row of the project in state, past the engine.
func (ie *issueEnv) held(state string) int64 {
	ie.t.Helper()
	outcome, settled := "", any(nil)
	if state == releaseStateSettled {
		outcome, settled = "red", "2026-11-09T00:00:00Z"
	}
	ie.exec(`INSERT INTO releases (project_id, requester, sha, land_target, default_branch, state, outcome, created_at, updated_at, settled_at)
		VALUES (?, 'user', ?, 'staging', 'main', ?, ?, '2026-11-09T00:00:00Z', '2026-11-09T00:00:00Z', ?)`,
		ie.project, releaseSHAAsked, state, outcome, settled)
	return ie.int("SELECT MAX(id) FROM releases")
}

// TestReleaseDecisionsNeedAHeldRelease: approve and reject are refused in
// every state but held, naming it, and on an unknown id, with nothing
// written.
func TestReleaseDecisionsNeedAHeldRelease(t *testing.T) {
	for _, state := range []string{"requested", "ci_wait", "pushing", "after_release", "settled"} {
		t.Run(state, func(t *testing.T) {
			e := newReleaseEnv(t)
			id := e.held(state)
			events := e.int("SELECT COUNT(*) FROM events")
			for name, decide := range map[string]func() (ReleaseDecided, error){
				"approve": func() (ReleaseDecided, error) { return e.eng.ApproveRelease(e.ctx, id) },
				"reject":  func() (ReleaseDecided, error) { return e.eng.RejectRelease(e.ctx, id) },
			} {
				_, err := decide()
				if !errors.Is(err, ErrReleaseNotHeld) || !strings.Contains(fmt.Sprint(err), "it is "+state) {
					t.Errorf("%s of a %s release: err = %v, want a refusal naming the state", name, state, err)
				}
			}
			if n := e.int(fmt.Sprintf("SELECT COUNT(*) FROM releases WHERE state = '%s' AND approved_gate IS NULL AND outcome <> 'rejected'", state)); n != 1 {
				t.Errorf("the %s release changed", state)
			}
			if got := e.int("SELECT COUNT(*) FROM events"); got != events {
				t.Errorf("%d events, want %d", got, events)
			}
		})
	}
	e := newReleaseEnv(t)
	for name, decide := range map[string]func() (ReleaseDecided, error){
		"approve": func() (ReleaseDecided, error) { return e.eng.ApproveRelease(e.ctx, 99) },
		"reject":  func() (ReleaseDecided, error) { return e.eng.RejectRelease(e.ctx, 99) },
	} {
		if _, err := decide(); !errors.Is(err, ErrNoRelease) || !strings.Contains(fmt.Sprint(err), "there is no release 99") {
			t.Errorf("%s of an unknown release: err = %v", name, err)
		}
	}
}

// TestReleaseDecisions: a held release approved has its push queued and the
// gate recorded; one rejected settles as rejected and stays; each records
// its event, and the rejection a release_settled after it.
func TestReleaseDecisions(t *testing.T) {
	e := newReleaseEnv(t)
	e.setting("gate_release", `"ask"`)
	id := e.held("held")
	res, err := e.eng.ApproveRelease(e.ctx, id)
	if err != nil || res != (ReleaseDecided{ReleaseID: id, State: "pushing"}) {
		t.Fatalf("approve = %+v, %v", res, err)
	}
	if n := e.int("SELECT COUNT(*) FROM releases WHERE state = 'pushing' AND approved_gate = 'ask' AND outcome = '' AND settled_at IS NULL"); n != 1 {
		t.Error("the approval is not recorded on the row")
	}
	if e.liveReleaseJobs() != 1 {
		t.Errorf("%d live jobs after the approval, want its push", e.liveReleaseJobs())
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_approved'"); n != 1 {
		t.Errorf("release_approved events = %d, want 1", n)
	}

	e = newReleaseEnv(t)
	id = e.held("held")
	res, err = e.eng.RejectRelease(e.ctx, id)
	if err != nil || res != (ReleaseDecided{ReleaseID: id, State: "settled", Outcome: "rejected"}) {
		t.Fatalf("reject = %+v, %v", res, err)
	}
	if n := e.int("SELECT COUNT(*) FROM releases WHERE state = 'settled' AND outcome = 'rejected' AND approved_gate IS NULL AND settled_at IS NOT NULL"); n != 1 {
		t.Error("the rejected release is not kept as settled")
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_rejected'"); n != 1 {
		t.Errorf("release_rejected events = %d, want 1", n)
	}
	if got := e.str("SELECT group_concat(kind) FROM (SELECT kind FROM events WHERE kind LIKE 'release_%' ORDER BY id)"); got != "release_rejected,release_settled" {
		t.Errorf("events = %s, want release_rejected and then release_settled, each once", got)
	}
	if p := e.settled(id); p.Outcome != "rejected" || p.Reason != "rejected by the user" || p.Caller != "user" || p.SHA != releaseSHAAsked {
		t.Errorf("release_settled = %+v", p)
	}
}
