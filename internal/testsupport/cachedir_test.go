package testsupport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The directory is the one os.UserCacheDir names, made, below the home
// the test passed or the XDG_CACHE_HOME the helper set.
func TestOwnCacheDir(t *testing.T) {
	home := t.TempDir()
	cache := OwnCacheDir(t, home)
	if got := os.Getenv("HOME"); got != home {
		t.Errorf("HOME = %q, want %q", got, home)
	}
	if got, err := os.UserCacheDir(); err != nil || got != cache {
		t.Errorf("os.UserCacheDir() = %q, %v; want %q", got, err, cache)
	}
	if info, err := os.Stat(cache); err != nil || !info.IsDir() {
		t.Errorf("the cache directory %s is not there: %v", cache, err)
	}
	xdg := os.Getenv("XDG_CACHE_HOME")
	if cache != xdg && !strings.HasPrefix(cache, home+string(filepath.Separator)) {
		t.Errorf("the cache directory %s is neither XDG_CACHE_HOME %s nor below %s", cache, xdg, home)
	}
}
