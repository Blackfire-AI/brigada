package main

// TestInitSize guards the split of runInit (cmdinit.go) into phase
// functions: every function of cmdinit.go and of the non-test cmdinit_*.go
// files beside it stays within a line ceiling, measured with go/parser
// over the function declarations' source extent (Pos line to End line).
// runInit, the orchestration alone, has a ceiling of its own below the
// general one; no function is exempt.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// initSizeCeiling is the maximum line count of any function in init's
// implementation files.
const initSizeCeiling = 300

// initSizeRunInitCeiling is runInit's own ceiling: the split leaves it the
// orchestration, so it is held tighter than every other function.
const initSizeRunInitCeiling = 120

// initSizeSources returns the files the guard measures: cmdinit.go and the
// non-test cmdinit_*.go files that exist beside it.
func initSizeSources(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read working directory: %v", err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "cmdinit.go" || strings.HasPrefix(name, "cmdinit_") {
			files = append(files, name)
		}
	}
	if !slices.Contains(files, "cmdinit.go") {
		t.Fatal("cmdinit.go not found among the working directory sources")
	}
	return files
}

func TestInitSize(t *testing.T) {
	fset := token.NewFileSet()
	for _, file := range initSizeSources(t) {
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			lines := fset.Position(fn.End()).Line - fset.Position(fn.Pos()).Line + 1
			limit := initSizeCeiling
			if fn.Name.Name == "runInit" {
				limit = initSizeRunInitCeiling
			}
			if lines > limit {
				t.Errorf("%s: %s is %d lines, want at most %d", file, fn.Name.Name, lines, limit)
			}
		}
	}
}
