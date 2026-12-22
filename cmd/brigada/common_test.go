package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func TestResolveRuntimeRequiresExplicitConfig(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	missing := filepath.Join(t.TempDir(), "missing-config")
	common := addCommon(newFlagSet("test", "brigada test", "Test command."))
	common.config, common.stateDir = missing, state
	var stderr bytes.Buffer
	if rt, code := resolveRuntime(common, &stderr); code == 0 || rt != nil || !strings.Contains(stderr.String(), "read config "+missing) {
		t.Fatalf("missing explicit config: runtime=%v code=%d stderr=%q", rt, code, stderr.String())
	}
	// The unconfigured default remains optional.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	common.config = ""
	stderr.Reset()
	if rt, code := resolveRuntime(common, &stderr); code != 0 || rt == nil || rt.stateDir != state {
		t.Fatalf("missing default config: runtime=%v code=%d stderr=%q", rt, code, stderr.String())
	}
	// An explicit file is parsed normally once it exists.
	if err := os.WriteFile(missing, []byte("notify = none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	common.config = missing
	if rt, code := resolveRuntime(common, &stderr); code != 0 || rt == nil || rt.file.Notify != "none" {
		t.Fatalf("valid explicit config: runtime=%v code=%d stderr=%q", rt, code, stderr.String())
	}
}

// TestMoveToStateDirCreatesTheMissingDirectory: a state directory that
// does not exist yet is created 0700 before the move, and the runtime
// carries the absolute directory with its paths recomputed from it.
func TestMoveToStateDirCreatesTheMissingDirectory(t *testing.T) {
	keepWorkingDir(t)
	rt := &runtime{stateDir: "state", paths: lifecycle.PathsOf("state")}
	var stderr bytes.Buffer
	if code := moveToStateDir(rt, &stderr); code != 0 {
		t.Fatalf("moveToStateDir exit %d: %s", code, stderr.String())
	}
	if !filepath.IsAbs(rt.stateDir) {
		t.Errorf("stateDir = %q, want it absolute", rt.stateDir)
	}
	if rt.paths != lifecycle.PathsOf(rt.stateDir) {
		t.Errorf("paths = %+v, want them recomputed from %s", rt.paths, rt.stateDir)
	}
	fi, err := os.Stat(rt.stateDir)
	if err != nil {
		t.Fatalf("the state directory was not created: %v", err)
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("the state directory: dir=%t mode=%v, want a directory of mode 0700", fi.IsDir(), fi.Mode().Perm())
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(got, fi) {
		t.Errorf("working directory = %q, want the state directory %q", cwd, rt.stateDir)
	}
}

// TestMoveToStateDirKeepsAnExistingDirectory: an existing directory
// keeps its mode and its contents — the create is a no-op on it.
func TestMoveToStateDirKeepsAnExistingDirectory(t *testing.T) {
	keepWorkingDir(t)
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dir, "kept")
	if err := os.WriteFile(inside, []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := &runtime{stateDir: dir, paths: lifecycle.PathsOf(dir)}
	var stderr bytes.Buffer
	if code := moveToStateDir(rt, &stderr); code != 0 {
		t.Fatalf("moveToStateDir exit %d: %s", code, stderr.String())
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("the existing directory's mode = %v, want it unchanged at 0755", fi.Mode().Perm())
	}
	if data, err := os.ReadFile(inside); err != nil || string(data) != "contents" {
		t.Errorf("the file inside = %q, %v; want its contents unchanged", data, err)
	}
}

// TestMoveToStateDirRefusesAPathBelowAFile: a state directory below a
// regular file cannot be created; the move's error names the path the
// create refused — the file the directory would sit below.
func TestMoveToStateDirRefusesAPathBelowAFile(t *testing.T) {
	keepWorkingDir(t)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(notDir, "state")
	rt := &runtime{stateDir: dir, paths: lifecycle.PathsOf(dir)}
	var stderr bytes.Buffer
	if code := moveToStateDir(rt, &stderr); code != 1 {
		t.Fatalf("moveToStateDir exit %d, want 1; stderr %q", code, stderr.String())
	}
	if msg := stderr.String(); !strings.Contains(msg, "move to the state directory") || !strings.Contains(msg, notDir) {
		t.Errorf("stderr = %q, want the move's wrapper naming %s", msg, notDir)
	}
}
