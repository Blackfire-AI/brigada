package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

const runnerUnknownHarnessRefusal = "unknown harness %q; want claude, kimi, codex, opencode, dsh, qwen-code or fake"

func TestHarnessGuardInitHarnessesAndAccountDefaults(t *testing.T) {
	if !slices.Equal(initHarnesses, adapter.HarnessNames()) {
		t.Errorf("initHarnesses = %v; want HarnessNames() %v", initHarnesses, adapter.HarnessNames())
	}
	keys := slices.Collect(maps.Keys(initAccountDefaults))
	missing, extra := testsupport.SetDiff(keys, adapter.HarnessNames())
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("initAccountDefaults keys = %v; missing %v, extra %v", keys, missing, extra)
	}
}

func TestHarnessGuardResolveRunnerAgents(t *testing.T) {
	const workerScript = "scripted worker placeholder"
	for _, h := range append(adapter.HarnessNames(), "fake") {
		t.Run(h, func(t *testing.T) {
			ads, adverts, err := resolveRunnerAgents(&runtime{}, []agentSpec{{harness: h}}, workerScript)
			if err != nil {
				t.Fatalf("resolveRunnerAgents(%q): %v", h, err)
			}
			if len(ads) != 1 || len(adverts) != 1 || ads[0].Name() != h {
				t.Fatalf("resolveRunnerAgents(%q) = %d adapters, %d adverts; want one adapter named %q", h, len(ads), len(adverts), h)
			}
		})
	}
	for _, h := range []string{"bogus", "qwen", ""} {
		_, _, err := resolveRunnerAgents(&runtime{}, []agentSpec{{harness: h}}, workerScript)
		want := fmt.Sprintf(runnerUnknownHarnessRefusal, h)
		if err == nil || err.Error() != want {
			t.Errorf("resolveRunnerAgents(%q) error = %v; want %q", h, err, want)
		}
	}
}

func TestHarnessGuardRunnerRefusalNames(t *testing.T) {
	_, _, err := resolveRunnerAgents(&runtime{}, []agentSpec{{harness: "bogus"}}, "scripted worker placeholder")
	if err == nil {
		t.Fatal("resolveRunnerAgents accepted bogus harness")
	}
	_, list, ok := strings.Cut(err.Error(), "want ")
	if !ok {
		t.Fatalf("refusal %q has no want list", err)
	}
	got := strings.Split(strings.ReplaceAll(list, " or ", ", "), ", ")
	want := append(adapter.HarnessNames(), "fake")
	missing, extra := testsupport.SetDiff(got, want)
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("runner refusal names %v; missing %v, extra %v", got, missing, extra)
	}
}

func TestHarnessGuardRunnerDefaultModel(t *testing.T) {
	for _, h := range append(adapter.HarnessNames(), "fake") {
		if model := runnerDefaultModel(h); model == "" {
			t.Errorf("runnerDefaultModel(%q) is empty; want a default model", h)
		}
	}
	if model := runnerDefaultModel("bogus"); model != "" {
		t.Errorf("runnerDefaultModel(%q) = %q; want empty", "bogus", model)
	}
}

func TestHarnessGuardForemanHelp(t *testing.T) {
	out := helpOutput(t, "init", "--help")
	_, rest, ok := strings.Cut(out, "\n  -foreman ")
	if !ok {
		t.Fatalf("init --help has no -foreman flag:\n%s", out)
	}
	usage := rest
	if i := strings.Index(usage, "\n  -"); i >= 0 {
		usage = usage[:i]
	}
	if !strings.Contains(usage, "claude, codex, opencode or qwen-code") {
		t.Errorf("--foreman help does not name claude, codex, opencode or qwen-code in order:\n%s", usage)
	}
	for _, absent := range []string{"kimi", "dsh", "fake"} {
		if strings.Contains(usage, absent) {
			t.Errorf("--foreman help names %q:\n%s", absent, usage)
		}
	}
}

func TestHarnessGuardSwitches(t *testing.T) {
	src := parseGuardSources(t)
	canonical := adapter.HarnessNames()
	withFake := append(slices.Clone(canonical), "fake")
	for _, tc := range []struct {
		file, fn, tag, markerKind, marker string
		want                              []string
	}{
		{"cmdinit_detect.go", "detectModels", "h", "call", "initClaudeModels", canonical},
		{"cmdagents.go", "listOfferedAgents", "harness", "call", "initClaudeModels", canonical},
		{"cmdinit_summary.go", "printSelection", "a.Harness", "literal", "edit files; no commands", canonical},
		{"cmdrunner.go", "resolveRunnerAgents", "spec.harness", "literal", "--harness fake needs --worker-script: the scripted worker the fake adapter drives", withFake},
		{"cmdrunner.go", "runnerDefaultModel", "harness", "literal", "fake-1", withFake},
	} {
		sw := src.findSwitch(t, tc.file, tc.fn, tc.tag, tc.markerKind, tc.marker)
		missing, extra := testsupport.SetDiff(switchCaseNames(sw), tc.want)
		if len(missing) > 0 || len(extra) > 0 {
			t.Errorf("%s: %s switch on %s: missing %v, extra %v", tc.file, tc.fn, tc.tag, missing, extra)
		}
	}

	fn := src.function(t, "cmdinit_select.go", "selectWorkers")
	ifStmt := src.findIf(t, fn, "contains", "qwen-code runs with auto-approve")
	cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.EQL {
		t.Fatalf("cmdinit.go: runInit qwen-code if condition is %T, want ==", ifStmt.Cond)
	}
	ifName := ""
	for _, side := range []ast.Expr{cond.X, cond.Y} {
		if lit, ok := side.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			ifName = stringLiteral(t, src.fset, lit)
		}
	}
	if ifName == "" {
		t.Fatalf("cmdinit.go: runInit qwen-code if condition holds no string literal")
	}
	sw := src.findSwitch(t, "cmdinit_select.go", "selectWorkers", "h", "contains", "Let kimi write code too")
	ifNames := []string{ifName}
	switchNames := switchCaseNames(sw)
	for _, name := range ifNames {
		if slices.Contains(switchNames, name) {
			t.Errorf("cmdinit.go: runInit worker questions name %q in both the if block and the switch", name)
		}
	}
	missing, extra := testsupport.SetDiff(append(ifNames, switchNames...), canonical)
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("cmdinit.go: runInit worker questions (if %v, switch %v): missing %v, extra %v", ifNames, switchNames, missing, extra)
	}

	attach := src.findSwitch(t, "cmdattach.go", "defaultAdapterForAttach", "harness", "composite", "claude.Adapter")
	if _, extra := testsupport.SetDiff(switchCaseNames(attach), canonical); len(extra) > 0 {
		t.Errorf("cmdattach.go: defaultAdapterForAttach switch on harness holds non-canonical names %v", extra)
	}
	for _, h := range append(slices.Clone(canonical), "bogus", "") {
		ad, ok := defaultAdapterForAttach(h)
		if h == "bogus" || h == "" {
			if ok || ad != nil {
				t.Errorf("defaultAdapterForAttach(%q) = (%v, %v); want (nil, false)", h, ad, ok)
			}
			continue
		}
		if ok && ad.Name() != h {
			t.Errorf("defaultAdapterForAttach(%q) returned adapter named %q", h, ad.Name())
		}
	}
}

func TestHarnessGuardHarnessLiterals(t *testing.T) {
	src := parseGuardSources(t)
	allowed := func(lit string) bool {
		return lit == "" || lit == "fake" || slices.Contains(adapter.HarnessNames(), lit)
	}
	for _, parsed := range src.files {
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BinaryExpr:
				if node.Op != token.EQL && node.Op != token.NEQ {
					return true
				}
				for _, pair := range [][2]ast.Expr{{node.X, node.Y}, {node.Y, node.X}} {
					if !isHarnessName(pair[0]) {
						continue
					}
					if lit, ok := pair[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if value := stringLiteral(t, src.fset, lit); !allowed(value) {
							t.Errorf("%s: harness comparison holds %q, which is neither empty nor a known harness", src.fset.Position(lit.Pos()), value)
						}
					}
				}
			case *ast.SwitchStmt:
				if node.Tag == nil || !isHarnessName(node.Tag) {
					return true
				}
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					for _, expr := range cc.List {
						if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if value := stringLiteral(t, src.fset, lit); !allowed(value) {
								t.Errorf("%s: switch case holds %q, which is neither empty nor a known harness", src.fset.Position(lit.Pos()), value)
							}
						}
					}
				}
			}
			return true
		})
	}
}

type guardSources struct {
	fset  *token.FileSet
	files map[string]*ast.File
}

func parseGuardSources(t *testing.T) *guardSources {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read working directory: %v", err)
	}
	src := &guardSources{fset: token.NewFileSet(), files: map[string]*ast.File{}}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(src.fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		src.files[name] = parsed
	}
	for _, required := range []string{"cmdinit.go", "cmdagents.go", "cmdrunner.go", "cmdattach.go"} {
		if src.files[required] == nil {
			t.Fatalf("%s not found among parsed sources", required)
		}
	}
	return src
}

func (s *guardSources) function(t *testing.T, file, name string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range s.files[file].Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}
	t.Fatalf("%s: function %s not found", file, name)
	return nil
}

func (s *guardSources) findSwitch(t *testing.T, file, fnName, tag, markerKind, marker string) *ast.SwitchStmt {
	t.Helper()
	fn := s.function(t, file, fnName)
	var candidates []*ast.SwitchStmt
	for _, sw := range outermostNodes(fn.Body) {
		stmt, ok := sw.(*ast.SwitchStmt)
		if !ok {
			continue
		}
		if tag != "" && (stmt.Tag == nil || renderNode(t, s.fset, stmt.Tag) != tag) {
			continue
		}
		if holdsMarker(stmt.Body, markerKind, marker, false) {
			candidates = append(candidates, stmt)
		}
	}
	if len(candidates) != 1 {
		var lines []string
		for _, sw := range candidates {
			lines = append(lines, s.fset.Position(sw.Pos()).String())
		}
		t.Fatalf("%s: %s switch on %s with %s %q matched %d candidates %v; want exactly one", file, fnName, tag, markerKind, marker, len(candidates), lines)
	}
	return candidates[0]
}

func (s *guardSources) findIf(t *testing.T, fn *ast.FuncDecl, markerKind, marker string) *ast.IfStmt {
	t.Helper()
	var candidates []*ast.IfStmt
	for _, node := range outermostNodes(fn.Body) {
		if stmt, ok := node.(*ast.IfStmt); ok && holdsMarker(stmt.Body, markerKind, marker, true) {
			candidates = append(candidates, stmt)
		}
	}
	if len(candidates) != 1 {
		var lines []string
		for _, stmt := range candidates {
			lines = append(lines, s.fset.Position(stmt.Pos()).String())
		}
		t.Fatalf("%s: if with %s %q matched %d candidates %v; want exactly one", s.fset.Position(fn.Pos()), markerKind, marker, len(candidates), lines)
	}
	return candidates[0]
}

// outermostNodes walks a function body without descending into closures or
// into a switch statement's body, so a switch nested in a case is never
// taken for one of the function's own switches.
func outermostNodes(body *ast.BlockStmt) []ast.Node {
	var out []ast.Node
	ast.Inspect(body, func(n ast.Node) bool {
		switch n.(type) {
		case nil:
			return false
		case *ast.FuncLit:
			return false
		case *ast.SwitchStmt:
			out = append(out, n)
			return false
		case *ast.IfStmt:
			out = append(out, n)
		}
		return true
	})
	return out
}

func holdsMarker(body *ast.BlockStmt, kind, marker string, skipNested bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if skipNested {
			switch n.(type) {
			case *ast.IfStmt, *ast.SwitchStmt, *ast.FuncLit:
				return false
			}
		}
		switch kind {
		case "call":
			if call, ok := n.(*ast.CallExpr); ok {
				var buf bytes.Buffer
				if format.Node(&buf, token.NewFileSet(), call.Fun) == nil && buf.String() == marker {
					found = true
				}
			}
		case "composite":
			if comp, ok := n.(*ast.CompositeLit); ok {
				var buf bytes.Buffer
				if format.Node(&buf, token.NewFileSet(), comp.Type) == nil && buf.String() == marker {
					found = true
				}
			}
		case "literal", "contains":
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if value, err := strconv.Unquote(lit.Value); err == nil {
					if kind == "literal" && value == marker || kind == "contains" && strings.Contains(value, marker) {
						found = true
					}
				}
			}
		}
		return true
	})
	return found
}

func renderNode(t *testing.T, fset *token.FileSet, node any) string {
	t.Helper()
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		t.Fatalf("render %T: %v", node, err)
	}
	return buf.String()
}

func stringLiteral(t *testing.T, fset *token.FileSet, expr ast.Expr) string {
	t.Helper()
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		t.Fatalf("%s: expression %T is not a string literal", fset.Position(expr.Pos()), expr)
	}
	value, err := strconv.Unquote(lit.Value)
	if err != nil {
		t.Fatalf("%s: unquote %s: %v", fset.Position(lit.Pos()), lit.Value, err)
	}
	return value
}

func switchCaseNames(sw *ast.SwitchStmt) []string {
	var names []string
	for _, stmt := range sw.Body.List {
		cc, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, expr := range cc.List {
			if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if value, err := strconv.Unquote(lit.Value); err == nil {
					names = append(names, value)
				}
			}
		}
	}
	return names
}

func isHarnessName(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isHarnessName(e.X)
	case *ast.Ident:
		return e.Name == "h" || e.Name == "harness"
	case *ast.SelectorExpr:
		return e.Sel.Name == "harness" || e.Sel.Name == "Harness"
	}
	return false
}
