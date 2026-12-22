package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token" // token is the package's own type (auth.go)
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The plans and tasks tables are engine's and store's: the API takes a
// plan's or a task's project from engine, as projectOfRepo and
// releaseProject take a repo's, and holds no SQL of its own against
// them. This reads the package's source with go/parser, as the engine's
// park scan reads its own (internal/engine/taskparkscan_test.go): a
// statement is found whether or not a test makes it run. Test files are
// not read, since the tests seed with SQL.

// planTaskSQLRE matches the SQL that reads or writes the plans or tasks
// tables, in either letter case and across a literal's line breaks.
var planTaskSQLRE = regexp.MustCompile(`(?i)\b(from|join|update|into)\s+(plans|tasks)\b`)

// planTaskSQLLit is one string literal of the package's source that
// reads or writes the plans or tasks tables.
type planTaskSQLLit struct {
	file string
	line int
	text string
}

// String names the file, the line and the literal.
func (l planTaskSQLLit) String() string {
	return fmt.Sprintf("%s:%d: %q", l.file, l.line, l.text)
}

// describe joins what a scan found, one finding after the other.
func describe(found []planTaskSQLLit) string {
	var out []string
	for _, l := range found {
		out = append(out, l.String())
	}
	return strings.Join(out, "; ")
}

// sourceNames lists a source set's names in order, so a scan reports
// the same on every run.
func sourceNames[V any](sources map[string]V) []string {
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// packageSources reads the non-test Go files of dir as name → source.
func packageSources(t *testing.T, dir string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sources[filepath.Base(path)] = string(src)
	}
	return sources
}

// parsePackage parses sources, name → text, as the files of one
// package.
func parsePackage(t *testing.T, sources map[string]string) (*gotoken.FileSet, map[string]*ast.File) {
	t.Helper()
	fset := gotoken.NewFileSet()
	files := make(map[string]*ast.File, len(sources))
	for _, name := range sourceNames(sources) {
		f, err := parser.ParseFile(fset, name, sources[name], parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	return fset, files
}

// scanPlanTaskSQL returns every string literal, basic or raw, of the
// files that reads or writes the plans or tasks tables, each with its
// file and line.
func scanPlanTaskSQL(fset *gotoken.FileSet, files map[string]*ast.File) []planTaskSQLLit {
	var found []planTaskSQLLit
	for _, name := range sourceNames(files) {
		ast.Inspect(files[name], func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != gotoken.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil || !planTaskSQLRE.MatchString(text) {
				return true
			}
			found = append(found, planTaskSQLLit{name, fset.Position(lit.Pos()).Line, text})
			return true
		})
	}
	return found
}

// selectorCalls counts, inside node, the calls of the selector
// recv.name, as engine.PlanProjectIDTx is; of any receiver's name when
// recv is empty, as tx.QueryRow is.
func selectorCalls(node ast.Node, recv, name string) int {
	n := 0
	ast.Inspect(node, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return true
		}
		if recv != "" {
			id, ok := sel.X.(*ast.Ident)
			if !ok || id.Name != recv {
				return true
			}
		}
		n++
		return true
	})
	return n
}

// funcDecl returns file's top-level function or method of that name,
// nil when there is none.
func funcDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name {
			return fd
		}
	}
	return nil
}

// TestAPINoPlanOrTaskSQL: the package's own source holds no SQL that
// reads or writes the plans or tasks tables, and the three sites that
// resolve a caller's reach by a plan's or a task's id take the project
// from engine: plans.go's handlePlanAmend and handlePlanAccept through
// engine.PlanProjectIDTx, tasks.go's taskProject through
// engine.TaskProjectIDTx, none with a QueryRow of its own.
func TestAPINoPlanOrTaskSQL(t *testing.T) {
	fset, files := parsePackage(t, packageSources(t, "."))
	for _, lit := range scanPlanTaskSQL(fset, files) {
		t.Errorf("%s: the API reads or writes the plans or tasks tables itself; engine owns that SQL", lit)
	}
	for _, name := range []string{"plans.go", "tasks.go"} {
		if files[name] == nil {
			t.Fatalf("no %s among the package's sources to read", name)
		}
	}
	if n := selectorCalls(files["plans.go"], "engine", "PlanProjectIDTx"); n != 2 {
		t.Errorf("plans.go calls engine.PlanProjectIDTx %d times, want handlePlanAmend's and handlePlanAccept's 2", n)
	}
	if n := selectorCalls(files["tasks.go"], "engine", "TaskProjectIDTx"); n != 1 {
		t.Errorf("tasks.go calls engine.TaskProjectIDTx %d times, want taskProject's 1", n)
	}
	for _, c := range []struct{ file, fn string }{
		{"plans.go", "handlePlanAmend"},
		{"plans.go", "handlePlanAccept"},
		{"tasks.go", "taskProject"},
	} {
		fd := funcDecl(files[c.file], c.fn)
		if fd == nil {
			t.Errorf("%s: no function %s to read", c.file, c.fn)
			continue
		}
		if n := selectorCalls(fd, "", "QueryRow"); n != 0 {
			t.Errorf("%s: %s holds %d QueryRow calls, want none: a plan's or a task's project comes from engine", c.file, c.fn, n)
		}
	}
}

// TestPlanTaskSQLScanFindsPlantedSQL: the scan's rule on planted
// sources, which it reads as it is given them. A literal is found in
// either letter case and with a line break and tabs between the keyword
// and the table, as a basic or a raw literal; another table, or prose
// and a route that only name a plan or a task, is not. A finding names
// the file, the line and the literal.
func TestPlanTaskSQLScanFindsPlantedSQL(t *testing.T) {
	for _, c := range []struct {
		name  string
		sql   string // the statement as the literal spells it
		raw   bool   // planted as a raw literal, else a basic one
		found bool
	}{
		{"a plan read", "SELECT project_id FROM plans WHERE id = ?", false, true},
		{"a task join", "SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id\n\t\t\tWHERE t.id = ?", true, true},
		{"upper case", "SELECT project_id FROM PLANS WHERE id = ?", false, true},
		{"lower case", "select project_id from plans where id = ?", false, true},
		{"an update", "UPDATE tasks SET state = ? WHERE id = ?", false, true},
		{"an insert", "INSERT INTO tasks (plan_id, title) VALUES (?, ?)", false, true},
		{"a line break and tabs before the table", "SELECT p.project_id FROM tasks t JOIN\n\t\tplans p ON p.id = t.plan_id", true, true},
		{"an escaped line break and tabs", "SELECT project_id FROM\n\t\tplans\n\t\tWHERE id = ?", false, true},
		{"another table", "SELECT id FROM projects WHERE repo_url = ?", false, false},
		{"prose naming a plan", "no such plan 5", false, false},
		{"a route", "/v1/tasks/{id}", false, false},
	} {
		lit := strconv.Quote(c.sql)
		if c.raw {
			lit = "`" + c.sql + "`"
		}
		src := "package api\n\nfunc planted() {\n\tq := " + lit + "\n\t_ = q\n}\n"
		fset, files := parsePackage(t, map[string]string{"planted.go": src})
		want := ""
		if c.found {
			want = "planted.go:4: " + strconv.Quote(c.sql)
		}
		if got := describe(scanPlanTaskSQL(fset, files)); got != want {
			t.Errorf("%s: the scan reports %q, want %q", c.name, got, want)
		}
	}
}
