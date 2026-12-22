package kimi

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestMain moves the home directory to a throwaway one: Command makes a
// harness home below the user cache directory, with links to the
// sign-in directories of the kimi home (see testsupport.IsolateHome).
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
