package harnesshome

import (
	"os"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestMain moves the home directory to a throwaway one: Ensure writes
// below the user cache directory (see testsupport.IsolateHome).
func TestMain(m *testing.M) {
	cleanup := testsupport.IsolateHome()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
