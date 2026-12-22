package codex

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestMain moves the home directory to a throwaway one: Command makes
// the harness home of a headless job below the user cache directory
// (internal/adapter/harnesshome), which the default check must never
// write (see testsupport.IsolateHome).
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
