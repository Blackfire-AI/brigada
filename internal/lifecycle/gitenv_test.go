package lifecycle

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestMain moves the home directory to a throwaway one (see
// testsupport.IsolateHome). It turns off git's automatic garbage
// collection and background maintenance for every git command the tests
// and the code under test spawn: its writes into .git race the TempDir
// cleanup (see testsupport.DisableGitAutoMaintenance), and removes the
// brigada binary the tests built. It serves the external _test package's tests too: a
// directory runs one TestMain.
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	testsupport.DisableGitAutoMaintenance()
	code := m.Run()
	testsupport.RemoveBuiltBrigada()
	cleanup()
	os.Exit(code)
}
