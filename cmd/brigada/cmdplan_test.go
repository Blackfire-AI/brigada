package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
)

type stubPlan struct {
	approved, rejected int64
	stopAsking         bool
	res                api.PlanDecisionResult
	err                error
}

func (s *stubPlan) ApprovePlan(_ context.Context, id int64, andStopAsking bool) (api.PlanDecisionResult, error) {
	s.approved = id
	s.stopAsking = andStopAsking
	return s.res, s.err
}

func (s *stubPlan) RejectPlan(_ context.Context, id int64) (api.PlanDecisionResult, error) {
	s.rejected = id
	return s.res, s.err
}

func TestPlanApproveAndReject(t *testing.T) {
	stub := &stubPlan{res: api.PlanDecisionResult{PlanID: 4, State: "active",
		Tasks: []api.PlanCreatedTask{{TaskID: 7, JobID: 11}}}}
	var out, errb bytes.Buffer
	if code := printPlanDecision(context.Background(), stub, "approve", 4, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if stub.approved != 4 || !strings.Contains(out.String(), "plan #4 approved: 1 tasks queued") || !strings.Contains(out.String(), "task #7: work job 11") {
		t.Errorf("approve: called with %d, stdout %q", stub.approved, out.String())
	}
	if stub.stopAsking {
		t.Error("approve without the flag asked the client to stop asking")
	}
	out.Reset()
	if code := printPlanDecision(context.Background(), stub, "reject", 4, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if stub.rejected != 4 || !strings.Contains(out.String(), "plan #4 rejected") {
		t.Errorf("reject: called with %d, stdout %q", stub.rejected, out.String())
	}
	stub.err = errors.New("plan is not awaiting approval")
	if code := printPlanDecision(context.Background(), stub, "approve", 4, false, &out, &errb); code != 1 {
		t.Errorf("exit %d on a client error, want 1", code)
	}
}

// TestPlanApproveStopAsking: the flag reaches the client and the changed
// rules print, one line each (§6.3).
func TestPlanApproveStopAsking(t *testing.T) {
	stub := &stubPlan{res: api.PlanDecisionResult{PlanID: 9, State: "active",
		Settings: []string{"approval_classes=implement+review+answer", "gate_plan=auto"},
		Unchanged: []string{"class spike is not a task class: the hold is released, approval_classes is unchanged",
			"default_check is unchanged: one task's check never becomes every task's"}}}
	var out, errb bytes.Buffer
	if code := printPlanDecision(context.Background(), stub, "approve", 9, true, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if !stub.stopAsking {
		t.Error("the flag did not reach the client")
	}
	for _, want := range []string{"rule changed: approval_classes=", "rule changed: gate_plan=auto"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout %q lacks %q", out.String(), want)
		}
	}
	// The unchanged lines follow the settings lines, one line each.
	if want := "rule changed: gate_plan=auto\n" +
		"class spike is not a task class: the hold is released, approval_classes is unchanged\n" +
		"default_check is unchanged: one task's check never becomes every task's\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("stdout %q, want it to end with %q", out.String(), want)
	}
}

// TestPlanApproveStopAskingPrintsUnchangedGrowth: a growth hold's answer
// reaches the CLI — the approval with --and-stop-asking prints the
// engine's unchanged line for amendment_growth_max_pct, and no rule
// changed line, as the coordinator's plan_approve returns it (§6.3).
func TestPlanApproveStopAskingPrintsUnchangedGrowth(t *testing.T) {
	const line = "amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance"
	const plan = 11
	stub := &stubPlan{res: api.PlanDecisionResult{PlanID: plan, State: "active", Unchanged: []string{line}}}
	var out, errb bytes.Buffer
	if code := printPlanDecision(context.Background(), stub, "approve", plan, true, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if !stub.stopAsking {
		t.Error("the flag did not reach the client")
	}
	// The approval's line, then the growth line alone.
	want := fmt.Sprintf("plan #%d approved: 0 tasks queued\n", plan) + line + "\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("stdout %q, want it to end with %q", out.String(), want)
	}
	if strings.Contains(out.String(), "rule changed:") {
		t.Errorf("stdout %q prints a changed rule for a growth hold", out.String())
	}
}

func TestPlanUsage(t *testing.T) {
	for _, args := range [][]string{{"plan"}, {"plan", "frob"}, {"plan", "approve"}, {"plan", "reject", "x"}, {"plan", "approve", "0"}, {"plan", "approve", "1", "2"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr %q", args, code, errb.String())
		}
	}
}
