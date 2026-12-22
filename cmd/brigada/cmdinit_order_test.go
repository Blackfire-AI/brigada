package main

// TestInitOrchestrationOrder pins the phases runInit calls on the flow, in
// order: the split of runInit must keep the order of init's steps and of
// the abort points between them. The flag phases and runTakeDefault are
// plain functions before the first of these; TestInitFlagPhaseRefusals and
// the differential tests pin them.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

func TestInitOrchestrationOrder(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "cmdinit.go", nil, 0)
	if err != nil {
		t.Fatalf("parse cmdinit.go: %v", err)
	}
	var runInit *ast.FuncDecl
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runInit" {
			runInit = fn
		}
	}
	if runInit == nil {
		t.Fatal("cmdinit.go: function runInit not found")
	}
	var got []string
	ast.Inspect(runInit.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); ok && x.Name == "f" {
			got = append(got, sel.Sel.Name)
		}
		return true
	})
	want := []string{
		"selectRepository", "printHeader", "loadRuntime", "loadForemanDefaults",
		"loadSavedAgents", "printIntro", "detectTerminal", "detectModels",
		"selectWorkers", "selectAgents", "keepSavedAgents", "selectParallel",
		"planCaps", "readProjectConfig", "selectCheck", "proposeConfig",
		"selectPermissions", "printSelection", "planFiles", "printPlan",
		"confirmPlan", "probePush", "writePlan", "registerProject",
		"startRunner", "printSummary",
	}
	if !slices.Equal(got, want) {
		t.Errorf("runInit's phases on the flow = %v, want %v", got, want)
	}
}
