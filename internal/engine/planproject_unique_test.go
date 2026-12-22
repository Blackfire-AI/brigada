package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The source scan behind planproject.go's helpers: no statement of the
// package's non-test code restates the plan or task project lookup the
// two helpers hold. It reads the SQL, not the Go value bound to it, and
// collapses each literal's whitespace first, so a statement written
// across lines matches the one-line form.

var (
	planLookupOnceRE = regexp.MustCompile(`(?i)^SELECT project_id FROM plans WHERE id = \?$`)
	// The tasks-plans join names one alias three times; RE2 holds no
	// backreference, so the regexp captures each and the caller compares.
	taskLookupOnceRE = regexp.MustCompile(`(?i)^SELECT ([A-Za-z_][A-Za-z0-9_]*)\.project_id FROM tasks t JOIN plans ([A-Za-z_][A-Za-z0-9_]*) ON ([A-Za-z_][A-Za-z0-9_]*)\.id = t\.plan_id WHERE t\.id = \?$`)
)

func isPlanProjectLookupOnce(s string) bool {
	return planLookupOnceRE.MatchString(s)
}

func isTaskProjectLookupOnce(s string) bool {
	m := taskLookupOnceRE.FindStringSubmatch(s)
	return m != nil && strings.EqualFold(m[1], m[2]) && strings.EqualFold(m[2], m[3])
}

// projectLookupHit is one string literal of one file that restates a
// project lookup the helpers hold.
type projectLookupHit struct {
	file, literal string
	line          int
}

// scanProjectLookupLiterals collects the lookup literals of the Go
// sources in dir, test files left out.
func scanProjectLookupLiterals(t *testing.T, dir string) []projectLookupHit {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var hits []projectLookupHit
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			text = strings.Join(strings.Fields(text), " ")
			if isPlanProjectLookupOnce(text) || isTaskProjectLookupOnce(text) {
				hits = append(hits, projectLookupHit{filepath.Base(path), text, fset.Position(lit.Pos()).Line})
			}
			return true
		})
	}
	return hits
}

// projectLookupViolations names every hit outside planproject.go, where
// the lookup belongs to the helpers alone.
func projectLookupViolations(hits []projectLookupHit) []string {
	var out []string
	for _, h := range hits {
		if h.file == "planproject.go" {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%d: %q restates a project lookup PlanProjectIDTx and TaskProjectIDTx hold; call the helper instead", h.file, h.line, h.literal))
	}
	sort.Strings(out)
	return out
}

// TestEngineProjectLookupsExistOnce: the two project lookups live once,
// in planproject.go — one copy of each statement there, and no copy in
// any other non-test file of the package.
func TestEngineProjectLookupsExistOnce(t *testing.T) {
	hits := scanProjectLookupLiterals(t, ".")
	planN, taskN := 0, 0
	for _, h := range hits {
		if h.file != "planproject.go" {
			continue
		}
		if isPlanProjectLookupOnce(h.literal) {
			planN++
		} else {
			taskN++
		}
	}
	if planN != 1 {
		t.Errorf("planproject.go holds %d copies of %q, want 1", planN, "SELECT project_id FROM plans WHERE id = ?")
	}
	if taskN != 1 {
		t.Errorf("planproject.go holds %d copies of the task project lookup, want 1", taskN)
	}
	for _, v := range projectLookupViolations(hits) {
		t.Error(v)
	}
}

// TestProjectLookupScanFindsPlantedCopies: the scan fails on a lookup
// planted beside the package's sources — either alias on one line, the
// two-line form, an upper-case copy, the plan statement — and passes the
// statements that read another or more columns or are no SQL at all.
func TestProjectLookupScanFindsPlantedCopies(t *testing.T) {
	for _, c := range []struct {
		name, body string
		found      bool
	}{
		{"p alias", "tx.QueryRow(`SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, id)", true},
		{"pl alias", "tx.QueryRow(`SELECT pl.project_id FROM tasks t JOIN plans pl ON pl.id = t.plan_id WHERE t.id = ?`, id)", true},
		{"two-line tab", "tx.QueryRow(`SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id\n\t\t\tWHERE t.id = ?`, id)", true},
		{"upper case", "tx.QueryRow(`SELECT P.PROJECT_ID FROM TASKS T JOIN PLANS P ON P.ID = T.PLAN_ID WHERE T.ID = ?`, id)", true},
		{"plan statement", "tx.QueryRow(\"SELECT project_id FROM plans WHERE id = ?\", plan)", true},
		{"plan upper case", "tx.QueryRow(\"SELECT PROJECT_ID FROM PLANS WHERE ID = ?\", plan)", true},
		{"planamend", "tx.QueryRow(\"SELECT project_id FROM plans WHERE id = ?1 AND (?2 = 0 OR project_id = ?2)\", plan, project)", false},
		{"two columns", "tx.QueryRow(`SELECT p.project_id, t.state FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, id)", false},
		{"plan and updated_at", "tx.QueryRow(\"SELECT project_id, updated_at FROM plans WHERE id = ?\", plan)", false},
		{"no such plan 5", "return errors.New(\"no such plan 5\")", false},
	} {
		dir := t.TempDir()
		src := "package engine\n\nimport \"errors\"\n\nfunc planted() {\n\t" + c.body + "\n}\n"
		if err := os.WriteFile(filepath.Join(dir, "planted.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		// A test file is not the package's code and is never read.
		if err := os.WriteFile(filepath.Join(dir, "planted_test.go"), []byte("package engine\n\nfunc plantedTest() {\n\ttx.QueryRow(`SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, id)\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		hits := scanProjectLookupLiterals(t, dir)
		if got := len(hits) > 0; got != c.found {
			t.Errorf("%s: found = %v, want %v (hits %v)", c.name, got, c.found, hits)
		}
		var named bool
		for _, v := range projectLookupViolations(hits) {
			named = named || strings.HasPrefix(v, "planted.go:") && strings.Contains(v, "restates a project lookup")
		}
		if named != c.found {
			t.Errorf("%s: a violation names the plant = %v, want %v", c.name, named, c.found)
		}
	}
}
