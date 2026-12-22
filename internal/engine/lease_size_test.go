package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The size guard of the lease write: leaseTx is the short orchestration of
// leasePass's phases, and each phase, helper and neighbour of lease.go and
// its lease_*.go siblings stays small enough to read at once. Sizes use the
// package's funcSize counting, from the func keyword to the closing brace.

const (
	leaseTxMaxLines   = 120
	leaseFuncMaxLines = 300
)

// leaseSource reports whether the guard reads the file: lease.go and its
// lease_*.go siblings, never a test or the look-alike leasetoken.go.
func leaseSource(path string) bool {
	if strings.HasSuffix(path, "_test.go") {
		return false
	}
	base := filepath.Base(path)
	return base == "lease.go" || strings.HasPrefix(base, "lease_")
}

// scanLeaseFuncLines counts every function of the lease sources in dir, in
// source order, reusing the plan-amend guard's funcSize representation.
func scanLeaseFuncLines(t *testing.T, dir string) []funcSize {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "lease*.go"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	var out []funcSize
	fset := token.NewFileSet()
	for _, path := range files {
		if !leaseSource(path) {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			out = append(out, funcSize{filepath.Base(path), fd.Name.Name,
				fset.Position(fd.End()).Line - fset.Position(fd.Pos()).Line + 1})
		}
	}
	return out
}

// leaseSizeViolations compares a scan with the orchestration and helper
// ceilings and requires leaseTx to remain present.
func leaseSizeViolations(sizes []funcSize) []string {
	var out []string
	var orchestration bool
	for _, f := range sizes {
		switch {
		case f.fn == "leaseTx":
			orchestration = true
			if f.lines > leaseTxMaxLines {
				out = append(out, fmt.Sprintf("%s: leaseTx runs to %d lines, want at most %d: it stays the orchestration of leasePass's phases",
					f.file, f.lines, leaseTxMaxLines))
			}
		case f.lines > leaseFuncMaxLines:
			out = append(out, fmt.Sprintf("%s: %s runs to %d lines, want at most %d: split it into named phases",
				f.file, f.fn, f.lines, leaseFuncMaxLines))
		}
	}
	if !orchestration {
		out = append(out, "no leaseTx among the lease sources: the write's orchestration is gone or renamed")
	}
	sort.Strings(out)
	return out
}

// TestLeaseFunctionsStaySmall keeps leaseTx at its orchestration ceiling and
// every function of lease.go and its lease_*.go siblings at the helper one.
func TestLeaseFunctionsStaySmall(t *testing.T) {
	for _, v := range leaseSizeViolations(scanLeaseFuncLines(t, ".")) {
		t.Error(v)
	}
}

// TestLeaseSizeScanReadsPlantedSources reads a planted sibling from the func
// keyword to the closing brace, skips test and look-alike files, and applies
// the ceilings to the planted functions.
func TestLeaseSizeScanReadsPlantedSources(t *testing.T) {
	dir := t.TempDir()
	// leaseTx: six lines. edge: 300, at the ceiling. big: 301, over.
	src := "package engine\n\n// The doc comment is not counted.\nfunc (e *Engine) leaseTx(\n\ttx int,\n) error {\n\t_ = func() {}\n\treturn nil\n}\n\n" +
		"func edge() {\n" + strings.Repeat("\t_ = 0\n", 298) + "}\n\n" +
		"func big() {\n" + strings.Repeat("\t_ = 0\n", 299) + "}\n"
	if err := os.WriteFile(filepath.Join(dir, "lease_planted.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	long := "package engine\n\nfunc planted() {\n" + strings.Repeat("\t_ = 0\n", 400) + "}\n"
	for _, name := range []string{"lease_planted_test.go", "leasetoken.go", "leasing.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(long), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sizes := scanLeaseFuncLines(t, dir)
	want := []funcSize{{"lease_planted.go", "leaseTx", 6}, {"lease_planted.go", "edge", 300}, {"lease_planted.go", "big", 301}}
	if len(sizes) != len(want) {
		t.Fatalf("the scan read %+v, want %+v", sizes, want)
	}
	for i := range want {
		if sizes[i] != want[i] {
			t.Errorf("function %d = %+v, want %+v", i, sizes[i], want[i])
		}
	}
	if got, want := leaseSizeViolations(sizes), []string{
		"lease_planted.go: big runs to 301 lines, want at most 300: split it into named phases",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("violations = %q, want %q", got, want)
	}
}

// TestLeaseSizeCeilings passes both functions at their ceilings, fails each
// one line over, and fails when the orchestration is gone or renamed.
func TestLeaseSizeCeilings(t *testing.T) {
	atLease, overLease := leaseTxMaxLines, leaseTxMaxLines+1
	atFunc, overFunc := leaseFuncMaxLines, leaseFuncMaxLines+1
	for _, c := range []struct {
		name  string
		sizes []funcSize
		want  []string
	}{
		{"at both ceilings", []funcSize{{"lease.go", "leaseTx", atLease}, {"lease_grant.go", "workerLeaseGrantTx", atFunc}}, nil},
		{"the orchestration over", []funcSize{{"lease.go", "leaseTx", overLease}}, []string{
			"lease.go: leaseTx runs to 121 lines, want at most 120: it stays the orchestration of leasePass's phases",
		}},
		{"a phase over, wherever it sits", []funcSize{{"lease.go", "leaseTx", 1}, {"lease.go", "qualifyingAgentRowsTx", overFunc}, {"lease_grant.go", "workerLeaseGrantTx", overFunc}}, []string{
			"lease.go: qualifyingAgentRowsTx runs to 301 lines, want at most 300: split it into named phases",
			"lease_grant.go: workerLeaseGrantTx runs to 301 lines, want at most 300: split it into named phases",
		}},
		{"the orchestration gone", []funcSize{{"lease.go", "lease", 1}}, []string{
			"no leaseTx among the lease sources: the write's orchestration is gone or renamed",
		}},
	} {
		if got := strings.Join(leaseSizeViolations(c.sizes), "\n"); got != strings.Join(c.want, "\n") {
			t.Errorf("%s: violations = %q, want %q", c.name, got, c.want)
		}
	}
}
