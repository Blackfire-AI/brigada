package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type stubReset struct {
	harness, model string
	n              int
	err            error
}

func (s *stubReset) ResetAgent(_ context.Context, harness, model string) (int, error) {
	s.harness, s.model = harness, model
	return s.n, s.err
}

func TestAgentResetPrintsWhatMatched(t *testing.T) {
	stub := &stubReset{n: 2}
	var out, errb bytes.Buffer
	if code := printAgentReset(context.Background(), stub, "claude", "sonnet", &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if stub.harness != "claude" || stub.model != "sonnet" {
		t.Errorf("client called with %s/%s, want claude/sonnet", stub.harness, stub.model)
	}
	if !strings.Contains(out.String(), "claude/sonnet: reset (2 matched)") {
		t.Errorf("stdout = %q", out.String())
	}
	stub.err = errors.New("no such agent")
	if code := printAgentReset(context.Background(), stub, "x", "y", &out, &errb); code != 1 {
		t.Errorf("exit %d on a client error, want 1", code)
	}
}

func TestAgentResetUsage(t *testing.T) {
	for _, args := range [][]string{{"agent"}, {"agent", "frob"}, {"agent", "reset"}, {"agent", "reset", "claude"}, {"agent", "reset", "/x"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr %q", args, code, errb.String())
		}
	}
}

func TestAgentsResetUsageAndSpelling(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"agents", "reset"}, "usage: brigada agents reset <harness>/<model>"},
		{[]string{"agents", "reset", "claude"}, "agent must be <harness>/<model>"},
		{[]string{"agents", "reset", "/x"}, "agent must be <harness>/<model>"},
		{[]string{"agent", "reset"}, "usage: brigada agent reset <harness>/<model>"},
		{[]string{"agent", "remove"}, `unknown agent subcommand "remove"; want reset (adding, removing and updating are brigada agents add|remove|update)`},
	} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), tc.args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr %q", tc.args, code, errb.String())
		}
		if !strings.Contains(errb.String(), tc.want) {
			t.Errorf("%v: stderr %q, want %q", tc.args, errb.String(), tc.want)
		}
	}
	for _, args := range [][]string{{"agents", "reset", "--help"}, {"agent", "reset", "--help"}} {
		var out, errb bytes.Buffer
		run(context.Background(), args, &out, &errb)
		got := out.String() + errb.String()
		if !strings.Contains(got, "brigada "+args[0]+" reset") {
			t.Errorf("%v: help %q", args, got)
		}
		if args[0] == "agent" && !strings.Contains(got, "Old spelling of brigada agents reset") {
			t.Errorf("%v: help lacks old-spelling note: %q", args, got)
		}
	}
}
