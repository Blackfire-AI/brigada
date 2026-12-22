package runner

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestMain moves the home directory to a throwaway one first (see
// testsupport.IsolateHome): the real adapters' commands this package's
// tests build create their directories under the user cache dir, and a
// test must never write the user's real one. It then turns off git's
// automatic garbage collection and background maintenance for every git
// command the tests and the code under test spawn: its writes into .git
// race the TempDir cleanup (see testsupport.DisableGitAutoMaintenance).
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	testsupport.DisableGitAutoMaintenance()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
