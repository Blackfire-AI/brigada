package main

import (
	"context"
	"fmt"
	"io"

	"github.com/Blackfire-AI/brigada/internal/api"
)

// planDecider is the two calls the plan commands need from the API
// client; tests stub it.
type planDecider interface {
	ApprovePlan(ctx context.Context, plan int64, andStopAsking bool) (api.PlanDecisionResult, error)
	RejectPlan(ctx context.Context, plan int64) (api.PlanDecisionResult, error)
}

// connectGate is how the decision commands (plan, land and push approve and
// reject) reach the engine; tests swap it to serve them over an in-process
// API, as connectPause does.
var connectGate = connect

const planUsage = "usage: brigada plan approve [--and-stop-asking] <id> | brigada plan reject <id>"

func runPlan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return dispatch(ctx, args, stdout, stderr, "plan", planUsage, "approve or reject", planCommands)
}

// stopFlag is the synopsis part for --and-stop-asking, which only approve takes.
func stopFlag(verb string) string {
	if verb == "approve" {
		return " [--and-stop-asking]"
	}
	return ""
}

// runPlanDecision is the user's yes or no on a plan over the approval
// limit (§6.3). Only the client token can say it: the foreman has no
// way to confirm its own plans. --and-stop-asking (approve only) also
// changes the one setting each hold reason maps to, the way
// `brigada project set` does, so the same question is not asked twice.
func runPlanDecision(ctx context.Context, verb string, args []string, stdout, stderr io.Writer) int {
	description := "Approve a plan waiting at the plan gate and queue its tasks, or release the tasks a plan rule holds alone in a running plan."
	if verb == "reject" {
		description = "Reject a plan waiting at the plan gate, or the tasks a plan rule holds alone in a running plan, and cancel its tasks."
	}
	fs := newFlagSet("plan "+verb, "brigada plan "+verb+stopFlag(verb)+" [--no-start] <id>", description)
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	stopAsking := new(bool)
	if verb == "approve" {
		fs.BoolVar(stopAsking, "and-stop-asking", false, "also change the rule that held the plan, the way brigada project set does, so the same question is not asked twice")
	}
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return usagef(stderr, "usage: brigada plan %s <id>", verb)
	}
	id, ok := parseID(stderr, "plan id", rest[0])
	if !ok {
		return 2
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connectGate(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	return printPlanDecision(ctx, client, verb, id, *stopAsking, stdout, stderr)
}

func printPlanDecision(ctx context.Context, client planDecider, verb string, id int64, stopAsking bool, stdout, stderr io.Writer) int {
	var res api.PlanDecisionResult
	var err error
	if verb == "approve" {
		res, err = client.ApprovePlan(ctx, id, stopAsking)
	} else {
		res, err = client.RejectPlan(ctx, id)
	}
	if err != nil {
		return fail(stderr, err)
	}
	if verb == "approve" {
		fmt.Fprintf(stdout, "plan #%d approved: %d tasks queued\n", res.PlanID, len(res.Tasks))
		for _, t := range res.Tasks {
			fmt.Fprintf(stdout, "task #%d: work job %d\n", t.TaskID, t.JobID)
		}
		for _, h := range res.Held {
			fmt.Fprintf(stdout, "task #%d held again: %s\n", h.TaskID, h.Reason)
		}
		for _, s := range res.Settings {
			fmt.Fprintf(stdout, "rule changed: %s\n", s)
		}
		for _, u := range res.Unchanged {
			fmt.Fprintln(stdout, u)
		}
		return 0
	}
	fmt.Fprintf(stdout, "plan #%d rejected: its tasks are cancelled\n", res.PlanID)
	return 0
}
