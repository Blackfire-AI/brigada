package adapter_test

// The layering guard: an adapter builds its CLI's command and parses its
// stream, and links none of the engine. The packages are found by
// walking internal/adapter, and what each one links is go list's word,
// read for every adapter package on its own. The same guard keeps terminal
// styling out of the engine's production closure: neither internal/engine
// nor internal/history links internal/term or internal/logo.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// listTimeout bounds one go list: a go command that has not answered by
// then is killed and reported, never waited on.
const listTimeout = 60 * time.Second

// heavyPackages are, by their path under the module, the packages an
// adapter must not link: the engine, its store and its API. An adapter
// that links one of them links the engine into every harness's command
// line, and the engine (and the bridge, which imports it) can then never
// import an adapter.
var heavyPackages = []string{"internal/engine", "internal/store", "internal/api"}

// bridgePackage is the MCP bridge, which imports the three heavy
// packages: it is the import that carries all of them into an adapter.
const bridgePackage = "internal/mcp"

// TestLayering guards what the adapter packages link.
//
// production: go list -deps of every adapter package names none of the
// heavy packages.
//
// tests: go list -deps -test of every adapter package, under the default
// build tags, names no internal/mcp — the import that drags the three in
// behind it. The heavy packages are not guarded on the test closure:
// internal/testsupport's store fixture (storefixture.go) imports
// internal/store, and every adapter subpackage's tests import
// testsupport, so that guard would fail on every adapter today. The
// qwenlive-tagged live test (internal/adapter/qwencode, run by hand)
// stands up a real bridge and engine and is outside the default build.
func TestLayering(t *testing.T) {
	root, module := moduleRoot(t)
	packages := adapterPackages(t, root, module)

	t.Run("production", func(t *testing.T) {
		for _, pkg := range packages {
			name := strings.TrimPrefix(pkg, module+"/")
			t.Run(name, func(t *testing.T) {
				deps := goList(t, pkg)
				var linked []string
				for _, heavy := range heavyPackages {
					if slices.Contains(deps, module+"/"+heavy) {
						linked = append(linked, heavy)
					}
				}
				if len(linked) > 0 {
					t.Errorf("%s links %s: an adapter imports none of the engine, the store and the API", name, strings.Join(linked, ", "))
				}
			})
		}
	})

	t.Run("tests", func(t *testing.T) {
		for _, pkg := range packages {
			name := strings.TrimPrefix(pkg, module+"/")
			t.Run(name, func(t *testing.T) {
				if slices.Contains(goList(t, "-test", pkg), module+"/"+bridgePackage) {
					t.Errorf("the tests of %s link %s: the bridge imports the engine, the store and the API behind it", name, bridgePackage)
				}
			})
		}
	})
}

// TestEngineDepsNoTerminalStyling guards the engine's production closure:
// go list -deps of internal/engine and of internal/history names neither
// internal/term nor internal/logo.
func TestEngineDepsNoTerminalStyling(t *testing.T) {
	_, module := moduleRoot(t)
	styling := []string{"internal/term", "internal/logo"}
	for _, pkg := range []string{"internal/engine", "internal/history"} {
		t.Run(strings.TrimPrefix(pkg, "internal/"), func(t *testing.T) {
			path := module + "/" + pkg
			deps := goList(t, path)
			for _, dep := range styling {
				if slices.Contains(deps, module+"/"+dep) {
					t.Errorf("%s links %s: the engine and history keep terminal styling out of their production closure", path, module+"/"+dep)
				}
			}
		})
	}
}

// moduleRoot finds the module root by walking up from the test's working
// directory to go.mod — go test runs a package's tests in the package's
// directory, but a compiled test binary can be started from anywhere —
// and reads the module path from that file.
func moduleRoot(t *testing.T) (root, module string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("the working directory: %v", err)
	}
	for {
		goMod := filepath.Join(dir, "go.mod")
		data, err := os.ReadFile(goMod)
		if err == nil {
			if module := modulePath(data); module != "" {
				return dir, module
			}
			t.Fatalf("%s names no module path", goMod)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("read %s: %v", goMod, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above the working directory: the module root is not found")
		}
		dir = parent
	}
}

// modulePath reads the module path out of a go.mod: its one `module`
// line, without a trailing comment.
func modulePath(data []byte) string {
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			return fields[1]
		}
	}
	return ""
}

// adapterPackages lists the adapter packages by import path: the root
// internal/adapter and every directory under it holding at least one
// non-test .go file. No package name is written here, so an adapter added
// later is guarded the day it lands. The walk fails when it finds no
// package, or not the root among them.
func adapterPackages(t *testing.T, root, module string) []string {
	t.Helper()
	base := filepath.Join(root, "internal", "adapter")
	var packages []string
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		holds := false
		for _, e := range entries {
			name := e.Name()
			switch {
			case e.IsDir():
				// A testdata directory is never a package to the go
				// tool, whatever sits in it.
				if name == "testdata" {
					continue
				}
				if err := walk(filepath.Join(dir, name)); err != nil {
					return err
				}
			case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go"):
				holds = true
			}
		}
		if holds {
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				return err
			}
			packages = append(packages, module+"/"+filepath.ToSlash(rel))
		}
		return nil
	}
	if err := walk(base); err != nil {
		t.Fatalf("walk %s: %v", base, err)
	}
	slices.Sort(packages)
	if len(packages) == 0 {
		t.Fatalf("no Go package under %s", base)
	}
	if !slices.Contains(packages, module+"/internal/adapter") {
		t.Fatalf("no Go package at %s: found %v", base, packages)
	}
	return packages
}

// goList runs go list -deps under the default build tags for one
// package and returns the import paths it names, one per line of its
// output — args lead the package, as -test does for the test closure. A
// go list that fails, or has not answered within listTimeout, fails the
// test with its output: nothing is skipped.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()
	all := append([]string{"list", "-deps", "-f", "{{.ImportPath}}"}, args...)
	out, err := exec.CommandContext(ctx, "go", all...).CombinedOutput()
	if err == nil {
		var deps []string
		for _, line := range strings.Split(string(out), "\n") {
			// A package a test binary compiles for itself — one that
			// imports the package under test — prints with the binary
			// in brackets: internal/mcp [internal/adapter.test].
			if path, _, found := strings.Cut(line, " ["); found {
				line = path
			}
			if line = strings.TrimSpace(line); line != "" {
				deps = append(deps, line)
			}
		}
		return deps
	}
	if cause := ctx.Err(); cause != nil {
		err = cause
	}
	t.Fatalf("go %s: %v\n%s", strings.Join(all, " "), err, out)
	return nil
}
