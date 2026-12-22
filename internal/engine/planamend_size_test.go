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

// The size guard of the plan_amend write: amendPlanTx is the short
// orchestration of amendPlanState's phases, and each phase, helper and
// neighbour of planamend.go and its planamend_*.go siblings stays a
// function small enough to read at once. It reads the sources with
// go/parser, as the park scan does (taskparkscan_test.go). A function's
// size is its lines from the func keyword to its closing brace, its doc
// comment left out: the lines a reader scrolls.

const (
	// amendPlanTxMaxLines is what the orchestration may run to.
	amendPlanTxMaxLines = 120
	// planAmendFuncMaxLines is what any function of planamend.go and
	// planamend_*.go may run to.
	planAmendFuncMaxLines = 300
)

// funcSize is one function of one file with its lines.
type funcSize struct {
	file, fn string
	lines    int
}

// planAmendSource reports whether the guard reads the file: planamend.go
// and its planamend_*.go siblings, test files never.
func planAmendSource(path string) bool {
	if strings.HasSuffix(path, "_test.go") {
		return false
	}
	base := filepath.Base(path)
	return base == "planamend.go" || strings.HasPrefix(base, "planamend_")
}

// scanPlanAmendFuncLines counts the lines of every function of the
// plan_amend sources in dir, in source order, a function named by its
// name alone as the park scan reads it.
func scanPlanAmendFuncLines(t *testing.T, dir string) []funcSize {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "planamend*.go"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	var out []funcSize
	fset := token.NewFileSet()
	for _, path := range files {
		if !planAmendSource(path) {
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

// planAmendSizeViolations compares a scan with the ceilings: amendPlanTx
// over its own, any other function over the files' own, and an
// orchestration gone or renamed.
func planAmendSizeViolations(sizes []funcSize) []string {
	var out []string
	var orchestration bool
	for _, f := range sizes {
		switch {
		case f.fn == "amendPlanTx":
			orchestration = true
			if f.lines > amendPlanTxMaxLines {
				out = append(out, fmt.Sprintf("%s: amendPlanTx runs to %d lines, want at most %d: it stays the orchestration of amendPlanState's phases",
					f.file, f.lines, amendPlanTxMaxLines))
			}
		case f.lines > planAmendFuncMaxLines:
			out = append(out, fmt.Sprintf("%s: %s runs to %d lines, want at most %d: split it into named phases",
				f.file, f.fn, f.lines, planAmendFuncMaxLines))
		}
	}
	if !orchestration {
		out = append(out, "no amendPlanTx among the plan_amend sources: the write's orchestration is gone or renamed")
	}
	sort.Strings(out)
	return out
}

// TestPlanAmendFunctionsStaySmall: amendPlanTx runs to at most 120 lines
// and no function of planamend.go or planamend_*.go to more than 300.
func TestPlanAmendFunctionsStaySmall(t *testing.T) {
	for _, v := range planAmendSizeViolations(scanPlanAmendFuncLines(t, ".")) {
		t.Error(v)
	}
}

// TestPlanAmendSizeScanReadsPlantedSources: the scan counts a planted
// function from its func keyword to its closing brace — a method's doc
// comment left out, the function literal inside it counted where it
// sits — never reads a test file, and the ceilings fail the one planted
// over them and pass the one at them.
func TestPlanAmendSizeScanReadsPlantedSources(t *testing.T) {
	dir := t.TempDir()
	// amendPlanTx: six lines. edge: 300, at the ceiling. big: 301, over.
	src := "package engine\n\n// The doc comment is not counted.\nfunc (e *Engine) amendPlanTx(\n\ttx int,\n) error {\n\t_ = func() {}\n\treturn nil\n}\n\n" +
		"func edge() {\n" + strings.Repeat("\t_ = 0\n", 298) + "}\n\n" +
		"func big() {\n" + strings.Repeat("\t_ = 0\n", 299) + "}\n"
	if err := os.WriteFile(filepath.Join(dir, "planamend_planted.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	// A test file is not the package's code and is never read; nor is a
	// file that only starts like the sources.
	long := "package engine\n\nfunc planted() {\n" + strings.Repeat("\t_ = 0\n", 400) + "}\n"
	for _, name := range []string{"planamend_planted_test.go", "planamending.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(long), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sizes := scanPlanAmendFuncLines(t, dir)
	want := []funcSize{{"planamend_planted.go", "amendPlanTx", 6}, {"planamend_planted.go", "edge", 300}, {"planamend_planted.go", "big", 301}}
	if len(sizes) != len(want) {
		t.Fatalf("the scan read %+v, want %+v", sizes, want)
	}
	for i := range want {
		if sizes[i] != want[i] {
			t.Errorf("function %d = %+v, want %+v", i, sizes[i], want[i])
		}
	}
	if got, want := planAmendSizeViolations(sizes), []string{
		"planamend_planted.go: big runs to 301 lines, want at most 300: split it into named phases",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("violations = %q, want %q", got, want)
	}
}

// TestPlanAmendSizeCeilings: the violations follow the two ceilings and
// the one function each is written for.
func TestPlanAmendSizeCeilings(t *testing.T) {
	atAmend, overAmend := amendPlanTxMaxLines, amendPlanTxMaxLines+1
	atFunc, overFunc := planAmendFuncMaxLines, planAmendFuncMaxLines+1
	for _, c := range []struct {
		name  string
		sizes []funcSize
		want  []string
	}{
		{"at both ceilings", []funcSize{{"planamend.go", "amendPlanTx", atAmend}, {"planamend_phases.go", "writeTasksTx", atFunc}}, nil},
		{"the orchestration over", []funcSize{{"planamend.go", "amendPlanTx", overAmend}}, []string{
			"planamend.go: amendPlanTx runs to 121 lines, want at most 120: it stays the orchestration of amendPlanState's phases",
		}},
		{"a phase over, wherever it sits", []funcSize{{"planamend.go", "amendPlanTx", 1}, {"planamend.go", "loadAmendNodesTx", overFunc}, {"planamend_phases.go", "writeTasksTx", overFunc}}, []string{
			"planamend.go: loadAmendNodesTx runs to 301 lines, want at most 300: split it into named phases",
			"planamend_phases.go: writeTasksTx runs to 301 lines, want at most 300: split it into named phases",
		}},
		{"the orchestration gone", []funcSize{{"planamend.go", "amend", 1}}, []string{
			"no amendPlanTx among the plan_amend sources: the write's orchestration is gone or renamed",
		}},
	} {
		if got := strings.Join(planAmendSizeViolations(c.sizes), "\n"); got != strings.Join(c.want, "\n") {
			t.Errorf("%s: violations = %q, want %q", c.name, got, c.want)
		}
	}
}
