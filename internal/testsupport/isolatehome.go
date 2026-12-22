package testsupport

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// IsolatedHomeVar marks a process whose home IsolateHome has moved; its
// value is the directory the home was moved into. The processes a test
// starts inherit it, so a re-run of the test binary knows its home is
// already a throwaway one. The name does not start with BRIGADA_: the
// agent adapters strip that prefix from the CLIs they start, and a
// re-run below one would lose the marker.
const IsolatedHomeVar = "TESTSUPPORT_ISOLATED_HOME"

// defaultSocket is the engine's default socket below a home directory,
// the longest path the home must leave room for.
var defaultSocket = filepath.Join(".local", "state", "brigada", "brigada.sock")

// goPlaces are the go command's directories and settings file that
// default to places below the home or the user's config directory.
var goPlaces = []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"}

// IsolateHome points HOME, XDG_STATE_HOME, XDG_CONFIG_HOME,
// XDG_CACHE_HOME and XDG_DATA_HOME into one fresh temporary directory,
// the cache at its .cache and the data at its .local/share, so a
// command that resolves the default state directory, the default config
// file, the user cache directory or the user data directory never finds
// the user's: a test that forgets --state-dir must not reach a live
// engine, a harness home a test makes must not land in the user's real
// cache directory with the user's credentials linked into it, and a
// stand-in sign-in a test plants for opencode must not land in the
// user's real data directory. The go command keeps its real caches and
// settings.
//
// The two XDG directories move with the rest because Go's
// os.UserCacheDir reads XDG_CACHE_HOME first and falls back to
// $HOME/.cache: with only HOME moved, a host whose environment sets it
// to an absolute path keeps the user's real cache directory under every
// test. XDG_DATA_HOME moves for the same reason: the opencode CLI keeps
// its sign-in under the data directory it names.
//
// A package whose tests can run the CLI or resolve a default path calls
// it first in TestMain, before any helper-process branch, and calls the
// returned cleanup before os.Exit, which skips defers. If the home
// cannot be moved, the process exits non-zero and no test runs.
//
// A test binary whose first argument is exactly "engine" is refused
// before anything else, whatever IsolatedHomeVar holds: a client command
// run in-process can start an engine on demand from os.Executable(), and
// that is the test binary, so `<test binary> engine --state-dir ...`
// would run the whole suite again, detached. The process prints why and
// exits non-zero, and no test runs.
//
// A process that inherits IsolatedHomeVar keeps its environment as it
// is, which may hold a test's own HOME, and its cleanup removes
// nothing: the directory belongs to the process that made it. A marker
// naming no directory is stale and counts as none.
func IsolateHome() (cleanup func()) {
	refuseEngineStart(os.Args, os.Stderr, os.Exit)
	if dir := os.Getenv(IsolatedHomeVar); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return func() {}
		}
	}
	dir, err := isolateHome()
	if err != nil {
		if dir != "" {
			os.RemoveAll(dir)
		}
		fmt.Fprintln(os.Stderr, "testsupport: no test runs, the home directory cannot be isolated:", err)
		os.Exit(1)
	}
	return func() { removeIsolatedHome(dir) }
}

// refuseEngineStart exits non-zero when args, a process's arguments,
// start with exactly "engine".
func refuseEngineStart(args []string, stderr io.Writer, exit func(int)) {
	if len(args) > 1 && args[1] == "engine" {
		fmt.Fprintln(stderr, "testsupport: no test runs, this is a test binary started as `engine`: a test started an engine from os.Executable(); give the start a Binary of its own")
		exit(1)
	}
}

func isolateHome() (dir string, err error) {
	if err := keepGoPlaces(); err != nil {
		return "", err
	}
	dir, err = shortTempDir(defaultSocket)
	if err != nil {
		return "", err
	}
	state, config := filepath.Join(dir, ".local", "state"), filepath.Join(dir, ".config")
	cache, data := filepath.Join(dir, ".cache"), filepath.Join(dir, ".local", "share")
	for _, d := range []string{state, config, cache, data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return dir, err
		}
	}
	for _, kv := range [][2]string{
		{"HOME", dir},
		{"XDG_STATE_HOME", state},
		{"XDG_CONFIG_HOME", config},
		{"XDG_CACHE_HOME", cache},
		{"XDG_DATA_HOME", data},
		{IsolatedHomeVar, dir},
	} {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			return dir, err
		}
	}
	userConfig, err := os.UserConfigDir()
	if err != nil {
		return dir, err
	}
	return dir, turnOffGoTelemetry(userConfig)
}

// turnOffGoTelemetry writes the setting `go telemetry off` writes into
// the user config directory config. The go command otherwise leaves
// counters there, some from a process that outlives it, and they race
// the directory's removal.
func turnOffGoTelemetry(config string) error {
	dir := filepath.Join(config, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o600)
}

// keepGoPlaces exports the go command's places as they resolve now,
// before the home moves: under a new home every build would start from
// an empty cache and download its modules again. Without a go command
// there is nothing to keep, and one that cannot answer costs time, not
// safety, so neither stops the tests. Places the environment names all
// of already need no answer.
func keepGoPlaces() error {
	if !slices.ContainsFunc(goPlaces, func(name string) bool { return os.Getenv(name) == "" }) {
		return nil
	}
	gotool, err := exec.LookPath("go")
	if err != nil {
		return nil
	}
	out, err := exec.Command(gotool, append([]string{"env"}, goPlaces...)...).Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testsupport: go env failed, the go caches are not kept:", err)
		return nil
	}
	// One line per name, in order; an unset one is an empty line.
	values := strings.Split(string(out), "\n")
	for i, name := range goPlaces {
		if i >= len(values) || values[i] == "" {
			continue
		}
		if err := os.Setenv(name, values[i]); err != nil {
			return err
		}
	}
	return nil
}

// removeIsolatedHome removes the directory, trying again for a moment
// when a process that is still exiting writes into it meanwhile.
func removeIsolatedHome(dir string) {
	var err error
	for range 50 {
		if err = os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "testsupport: the isolated home is left behind:", err)
}
