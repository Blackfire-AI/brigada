package engine

import (
	"database/sql"
	"strings"
	"testing"
)

const retroNoneNamedGH = `task 1 "": require_issue is on for this project: a retro names its change's issue in refs, or in commit_lines as the exact line "Refs acme/widget#n" for this project's repository acme/widget; a retro takes no closes, and a "Closes ..." line does not count. If the change has no issue, ask the user with ask_user to have one opened. Then call again.`

// TestRetroRefsSettingOn: with require_issue on, a retro naming an open
// issue through refs or a qualified Refs line is accepted and binds the
// offer; none named, a closes field, and a Closes line alone are refused,
// each with one issue_check_refused event or the plain retro refusal, and
// the offer stays open.
func TestRetroRefsSettingOn(t *testing.T) {
	ie := newIssueEnv(t, false)
	ie.offerOpen(2)
	ie.setRequireIssue(true)
	open := func(when string) {
		t.Helper()
		if _, ok := ie.openOffer(); !ok {
			t.Errorf("%s: the offer is no longer open", when)
		}
	}
	// None named: the retro wording, which suggests no closes.
	ie.refused([]PlanTask{retroTask()}, retroNoneNamedGH, 0)
	if strings.Contains(retroNoneNamedGH, "or closes") {
		t.Error("the retro wording suggests closes")
	}
	open("none named")
	// A Closes commit line alone.
	rt := retroTask()
	rt.CommitLines = []string{"Closes acme/widget#4"}
	ie.refused([]PlanTask{rt}, retroNoneNamedGH, 0)
	open("closes line")
	// A bare-number Refs line (built from parts) names nothing.
	rt.CommitLines = []string{"Refs " + "#" + "4"}
	ie.refused([]PlanTask{rt}, retroNoneNamedGH, 0)
	open("bare line")
	if n := len(ie.refusedEvents()); n != 3 {
		t.Errorf("issue_check_refused events = %d, want 3 (one per refusal)", n)
	}
	// closes stays refused, setting on: the retro refusal, no forge read.
	rt = retroTask()
	rt.Closes = []int64{4}
	ie.calls.Store(0)
	if _, err := ie.eng.CreatePlan(ie.ctx, ie.project, "retro", []PlanTask{rt}); err == nil || !strings.Contains(err.Error(), "names closes") {
		t.Errorf("retro with closes = %v", err)
	}
	if n := ie.calls.Load(); n != 0 {
		t.Errorf("%d forge reads for a retro with closes, want 0", n)
	}
	open("closes field")
	// A qualified Refs line only: accepted, one read, binds the offer.
	rt = retroTask()
	rt.CommitLines = []string{"Refs acme/widget#4"}
	res := ie.accepted([]PlanTask{rt}, 1)
	if _, ok := ie.openOffer(); ok {
		t.Error("the accepted retro left the offer open")
	}
	if got := ie.int("SELECT COALESCE(retro_task_id, 0) FROM retro_offers WHERE project_id = ?", ie.project); got != res.Tasks[0].TaskID {
		t.Errorf("offer bound to %d, want %d", got, res.Tasks[0].TaskID)
	}
}

// TestRetroRefsField: refs on a retro naming an open issue is accepted
// with the setting on (one read) and off (none), binds the offer, and
// the landed commit message data carries its Refs number.
func TestRetroRefsField(t *testing.T) {
	for _, on := range []bool{true, false} {
		ie := newIssueEnv(t, false)
		ie.offerOpen(2)
		ie.setRequireIssue(on)
		rt := retroTask()
		rt.Refs = []int64{5}
		reads := int32(0)
		if on {
			reads = 1
		}
		res := ie.accepted([]PlanTask{rt}, reads)
		if _, ok := ie.openOffer(); ok {
			t.Errorf("on=%v: the offer stayed open", on)
		}
		var m *LandMessage
		if err := ie.st.View(ie.ctx, func(tx *sql.Tx) (err error) {
			m, err = landMessageTx(tx, res.Tasks[0].TaskID)
			return err
		}); err != nil {
			t.Fatalf("landMessageTx: %v", err)
		}
		if len(m.Refs) != 1 || m.Refs[0] != 5 || len(m.Closes) != 0 {
			t.Errorf("on=%v: landed issue lines = closes %v refs %v", on, m.Closes, m.Refs)
		}
	}
}

// TestRetroSettingOffNoRefs: with the setting off a retro naming no
// issue is accepted with no read and no event.
func TestRetroSettingOffNoRefs(t *testing.T) {
	ie := newIssueEnv(t, false)
	ie.offerOpen(2)
	ie.accepted([]PlanTask{retroTask()}, 0)
	if n := len(ie.refusedEvents()); n != 0 {
		t.Errorf("events = %d", n)
	}
}

// TestRetroRespecClosesRefused: a respec giving a pending retro closes is
// refused with the setting off and on, before any forge read and with
// nothing written; refs naming an open issue is accepted with it on.
func TestRetroRespecClosesRefused(t *testing.T) {
	for _, on := range []bool{false, true} {
		ie := newIssueEnv(t, on)
		plan, b := ie.seedPlan(func(p *PlanTask) { p.Refs = []int64{3} })
		ie.exec("UPDATE tasks SET retro = 1 WHERE id = ?", b)
		before := ie.rows()
		ie.calls.Store(0)
		_, err := ie.eng.AmendPlan(ie.ctx, ie.project, plan, respecB(func(rs *PlanRespec) { rs.Closes = []int64{9} }))
		if err == nil || !strings.Contains(err.Error(), "the retro task names closes") {
			t.Errorf("on=%v: respec with closes = %v", on, err)
		}
		if n := ie.calls.Load(); n != 0 {
			t.Errorf("on=%v: %d forge reads, want 0", on, n)
		}
		if after := ie.rows(); after != before {
			t.Errorf("on=%v: the refused respec changed rows", on)
		}
		reads := int32(0)
		if on {
			reads = 1
		}
		ie.amended(plan, respecB(func(rs *PlanRespec) { rs.Refs = []int64{3, 8} }), reads)
	}
}
