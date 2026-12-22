package main

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// runAsHelperProcess serves the helper programs of the test binary named
// by its first argument, and returns when it is neither.
func runAsHelperProcess() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp":
			os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
		case fakeGuardClaudeArg:
			if err := fakeGuardClaude(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "fake guard claude:", err)
				os.Exit(1)
			}
			os.Exit(0)
		case fakeOperatorClaudeArg:
			if err := fakeOperatorClaude(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "fake operator claude:", err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
}

// TestMain moves the home directory to a throwaway one, before the
// helper processes too (see testsupport.IsolateHome). It turns off git's
// automatic garbage collection and background maintenance for every git
// command the tests and the code under test spawn: its writes into .git
// race the TempDir cleanup (see testsupport.DisableGitAutoMaintenance),
// and removes the brigada binary the tests built.
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	runAsHelperProcess()
	testsupport.DisableGitAutoMaintenance()
	code := m.Run()
	testsupport.RemoveBuiltBrigada()
	cleanup()
	os.Exit(code)
}
