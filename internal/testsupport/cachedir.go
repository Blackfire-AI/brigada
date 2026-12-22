package testsupport

import (
	"os"
	"testing"
)

// OwnCacheDir gives the test a user cache directory of its own and
// returns it. It sets HOME to home, a directory of the test's own, and
// XDG_CACHE_HOME to a fresh one, then asks os.UserCacheDir, which reads
// XDG_CACHE_HOME on Linux and $HOME/Library/Caches on macOS. The
// directory is made. A later change of HOME moves it on macOS, so a
// test that needs the user's home at a place of its own passes that
// place as home.
func OwnCacheDir(t testing.TB, home string) string {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	return cache
}
