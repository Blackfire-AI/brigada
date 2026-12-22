package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseCaller is the calls the release commands need from the API
// client; tests stub it.
type releaseCaller interface {
	RequestRelease(ctx context.Context, repoURL, sha string, issues []int, idemKey string) (engine.ReleaseRequested, error)
	ApproveRelease(ctx context.Context, release int64) (engine.ReleaseDecided, error)
	RejectRelease(ctx context.Context, release int64) (engine.ReleaseDecided, error)
}

var releaseCommands = map[string]command{
	"request": {name: "request", description: "Ask for a release of the land target to the default branch.", run: runReleaseRequest},
	"approve": {name: "approve", description: "Approve a held release, whose push is then queued.", run: func(ctx context.Context, args []string, stdout, stderr io.Writer) int {
		return runReleaseDecision(ctx, "approve", args, stdout, stderr)
	}},
	"reject": {name: "reject", description: "Reject a held release, which settles it.", run: func(ctx context.Context, args []string, stdout, stderr io.Writer) int {
		return runReleaseDecision(ctx, "reject", args, stdout, stderr)
	}},
}

const releaseRequestSynopsis = "brigada release request <sha> [--issue N]... [--repo URL] [--no-start]"

const releaseUsage = "usage: " + releaseRequestSynopsis + " | brigada release approve <id> | brigada release reject <id>"

func runRelease(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return dispatch(ctx, args, stdout, stderr, "release", releaseUsage, "request, approve or reject", releaseCommands)
}

// issueNumbers is the repeatable --issue flag. The engine judges the
// numbers themselves.
type issueNumbers []int

func (l *issueNumbers) String() string { return fmt.Sprint([]int(*l)) }
func (l *issueNumbers) Set(s string) error {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("an issue number must be an integer, got %q", s)
	}
	*l = append(*l, n)
	return nil
}

// runReleaseRequest is the user's own request for a release (§7.1), with
// the client token.
func runReleaseRequest(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("release request", releaseRequestSynopsis,
		"Ask for a release of the land target at <sha> to the default branch.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var issues issueNumbers
	fs.Var(&issues, "issue", "the number of an issue the release carries (repeatable)")
	repo := fs.String("repo", "", "the repository URL (default: the working directory's origin)")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	// The commit and the flags may interleave; the flag package stops at
	// the first positional, so parse again after each one.
	var rest []string
	for remaining := args; ; {
		if code, stop := common.parse(stdout, stderr, remaining); stop {
			return code
		}
		if len(fs.Args()) == 0 {
			break
		}
		rest = append(rest, fs.Arg(0))
		remaining = fs.Args()[1:]
	}
	if len(rest) != 1 {
		return usagef(stderr, "usage: %s", releaseRequestSynopsis)
	}
	if *repo == "" {
		dir, err := os.Getwd()
		if err != nil {
			return fail(stderr, fmt.Errorf("find the working directory: %w", err))
		}
		if *repo, err = gitOriginURL(dir); err != nil {
			return fail(stderr, err)
		}
	}
	client, code := releaseClient(ctx, common, *noStart, stderr)
	if code != 0 {
		return code
	}
	res, err := client.RequestRelease(ctx, *repo, rest[0], issues, "")
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "release %d: %s\n", res.ReleaseID, res.State)
	return 0
}

// runReleaseDecision is the user's yes or no on a held release (§7.1).
// Only the client token can say it: no role or foreman reaches the route.
func runReleaseDecision(ctx context.Context, verb string, args []string, stdout, stderr io.Writer) int {
	description := "Approve a held release, whose push is then queued."
	if verb == "reject" {
		description = "Reject a held release, which settles it; nothing is deleted."
	}
	fs := newFlagSet("release "+verb, "brigada release "+verb+" [--no-start] <id>", description)
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) != 1 {
		return usagef(stderr, "usage: brigada release %s <id>", verb)
	}
	id, ok := parseID(stderr, "release id", fs.Arg(0))
	if !ok {
		return 2
	}
	client, code := releaseClient(ctx, common, *noStart, stderr)
	if code != 0 {
		return code
	}
	decide := client.ApproveRelease
	if verb == "reject" {
		decide = client.RejectRelease
	}
	res, err := decide(ctx, id)
	if err != nil {
		return fail(stderr, err)
	}
	state := res.State
	if res.Outcome != "" {
		state += " (" + res.Outcome + ")"
	}
	fmt.Fprintf(stdout, "release %d: %s\n", res.ReleaseID, state)
	return 0
}

// releaseClient reaches the engine with the client token.
func releaseClient(ctx context.Context, common *commonFlags, noStart bool, stderr io.Writer) (releaseCaller, int) {
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return nil, code
	}
	client, code := connectGate(ctx, rt, "client", noStart, stderr)
	if code != 0 {
		return nil, code
	}
	return client, 0
}
