package testsupport

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// homeOptOut names one test that needs the user's real home directory.
type homeOptOut struct {
	dir    string // the package's directory, slash-separated from the root
	test   string
	reason string
}

// homeOptOuts is the one list of tests that run under the user's real
// home. Their packages must not call IsolateHome; a use of a default
// path inside one of them is not reported.
var homeOptOuts = []homeOptOut{
	{"internal/adapter/qwencode", "TestLive", "runs the signed-in qwen CLI, whose login is in the user's home (build tag qwenlive)"},
	{"internal/adapter/qwencode", "TestLiveForemanBridge", "runs the signed-in qwen CLI, whose login is in the user's home (build tag qwenlive)"},
	{"internal/adapter/qwencode", "TestLiveForkSession", "runs the signed-in qwen CLI and reads its transcripts in the user's ~/.qwen/projects (build tag qwenlive)"},
}

const (
	modulePath     = "github.com/Blackfire-AI/brigada/"
	lifecycleDir   = "internal/lifecycle"
	testsupportDir = "internal/testsupport"
	harnesshomeDir = "internal/adapter/harnesshome"
)

// guardedCalls are the functions, by package directory, whose users must
// isolate the home directory.
var guardedCalls = map[string][]string{
	lifecycleDir:   {"DefaultStateDir", "DefaultConfigPath"},
	testsupportDir: {"BuildBrigada"},
	harnesshomeDir: {"Ensure"},
}

// homePackage is what the scan learns about one directory.
type homePackage struct {
	uses      []string // "lifecycle.DefaultStateDir (file:line)"
	tests     map[string]bool
	testMains int
	isolated  int // the TestMains that start with IsolateHome
}

func (p *homePackage) isolates() bool { return p.testMains > 0 && p.isolated == p.testMains }

// scanHomeIsolation parses every Go file below root, whatever its build
// tags, and returns the directories that use a guarded call and what is
// wrong: a user whose TestMain does not start with IsolateHome, and an
// opt-out that matches nothing. testdata and dot directories are
// skipped, as the go command skips them.
func scanHomeIsolation(root string, optOuts []homeOptOut) (users, problems []string, err error) {
	packages := map[string]*homePackage{}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != root && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := path.Dir(rel)
		p := packages[dir]
		if p == nil {
			p = &homePackage{tests: map[string]bool{}}
			packages[dir] = p
		}
		p.addFile(fset, dir, file, optOuts)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for dir, p := range packages {
		if len(p.uses) == 0 {
			continue
		}
		users = append(users, dir)
		if !p.isolates() {
			problems = append(problems, fmt.Sprintf("%s uses %s, but its TestMain does not start with testsupport.IsolateHome",
				dir, strings.Join(p.uses, ", ")))
		}
	}
	for _, o := range optOuts {
		p := packages[o.dir]
		switch {
		case o.reason == "":
			problems = append(problems, fmt.Sprintf("the opt-out of %s in %s gives no reason", o.test, o.dir))
		case p == nil || !p.tests[o.test]:
			problems = append(problems, fmt.Sprintf("the opt-out of %s in %s matches no test", o.test, o.dir))
		case p.isolates():
			problems = append(problems, fmt.Sprintf("the opt-out of %s in %s has no effect: the package's TestMain isolates the home", o.test, o.dir))
		}
	}
	slices.Sort(users)
	slices.Sort(problems)
	return users, problems, nil
}

func (p *homePackage) addFile(fset *token.FileSet, dir string, file *ast.File, optOuts []homeOptOut) {
	// The names the file knows each package of interest by; "" stands
	// for no qualifier: the package itself, or a dot import.
	qualifiers := map[string][]string{}
	for _, pkg := range []string{lifecycleDir, testsupportDir, harnesshomeDir} {
		if dir == pkg && file.Name.Name == path.Base(pkg) {
			qualifiers[""] = append(qualifiers[""], pkg)
		}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, "`\"") != modulePath+pkg {
				continue
			}
			name := path.Base(pkg)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name == "." {
				name = ""
			}
			qualifiers[name] = append(qualifiers[name], pkg)
		}
	}
	isTest := strings.HasSuffix(fset.Position(file.Pos()).Filename, "_test.go")
	for _, decl := range file.Decls {
		fn, _ := decl.(*ast.FuncDecl)
		if fn != nil && fn.Recv == nil && isTest && strings.HasPrefix(fn.Name.Name, "Test") {
			if fn.Name.Name == "TestMain" {
				p.testMains++
				if startsWithIsolateHome(fn, qualifiers) {
					p.isolated++
				}
			} else {
				p.tests[fn.Name.Name] = true
			}
			if slices.ContainsFunc(optOuts, func(o homeOptOut) bool { return o.dir == dir && o.test == fn.Name.Name }) {
				continue
			}
		}
		eachReference(decl, qualifiers, func(pkg, name string, pos token.Pos) {
			if !slices.Contains(guardedCalls[pkg], name) {
				return
			}
			call := path.Base(pkg) + "." + name
			if !slices.ContainsFunc(p.uses, func(u string) bool { return strings.HasPrefix(u, call+" ") }) {
				p.uses = append(p.uses, fmt.Sprintf("%s (%s)", call, fset.Position(pos)))
			}
		})
	}
}

// startsWithIsolateHome reports whether TestMain's first statement calls
// testsupport.IsolateHome, so nothing runs before it.
func startsWithIsolateHome(fn *ast.FuncDecl, qualifiers map[string][]string) bool {
	if fn.Body == nil || len(fn.Body.List) == 0 {
		return false
	}
	found := false
	ast.Inspect(fn.Body.List[0], func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			eachReference(call.Fun, qualifiers, func(pkg, name string, _ token.Pos) {
				found = found || pkg == testsupportDir && name == "IsolateHome"
			})
		}
		return true
	})
	return found
}

// eachReference calls visit for each name below node that can belong to
// a package in qualifiers. A reference counts without a call: a function
// kept in a variable is called through it.
func eachReference(node ast.Node, qualifiers map[string][]string, visit func(pkg, name string, pos token.Pos)) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok {
				for _, pkg := range qualifiers[x.Name] {
					visit(pkg, n.Sel.Name, n.Pos())
				}
				return false
			}
			eachReference(n.X, qualifiers, visit)
			return false
		case *ast.FuncDecl:
			// The declared name is no use of the function.
			if n.Recv != nil {
				eachReference(n.Recv, qualifiers, visit)
			}
			eachReference(n.Type, qualifiers, visit)
			if n.Body != nil {
				eachReference(n.Body, qualifiers, visit)
			}
			return false
		case *ast.Ident:
			for _, pkg := range qualifiers[""] {
				visit(pkg, n.Name, n.Pos())
			}
		}
		return true
	})
}

// TestHomeIsolationGuard: every package of this repository that resolves
// a default path, makes a harness home or runs the built CLI isolates
// the home directory, and every opt-out still names a test.
func TestHomeIsolationGuard(t *testing.T) {
	users, problems, err := scanHomeIsolation(repoRoot(), homeOptOuts)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
	// A scan that finds nothing would pass too.
	for _, dir := range []string{"cmd/brigada", lifecycleDir, testsupportDir} {
		if !slices.Contains(users, dir) {
			t.Errorf("the scan does not list %s as a user of the default paths: %v", dir, users)
		}
	}
}

// TestHomeIsolationScan runs the scan on fixture trees.
func TestHomeIsolationScan(t *testing.T) {
	const (
		lifecycleImport   = "import \"" + modulePath + lifecycleDir + "\"\n"
		testsupportImport = "import \"" + modulePath + testsupportDir + "\"\n"
		harnesshomeImport = "import \"" + modulePath + harnesshomeDir + "\"\n"
		isolatingMain     = "package p\n" + testsupportImport + "func TestMain(m *testing.M) { cleanup := testsupport.IsolateHome(); m.Run(); cleanup() }\n"
		stateUser         = "package p\n" + lifecycleImport + "func f() string { return lifecycle.DefaultStateDir() }\n"
		homeUser          = "package p\n" + harnesshomeImport + "func f() (string, error) { return harnesshome.Ensure(\"kimi\", nil) }\n"
		liveTest          = "//go:build live\n\npackage p\n" + lifecycleImport + "func TestLive(t *testing.T) { lifecycle.DefaultStateDir() }\n"
	)
	live := []homeOptOut{{"p", "TestLive", "needs the login"}}
	for _, c := range []struct {
		name    string
		files   map[string]string
		optOuts []homeOptOut
		want    []string // a substring of each problem, in order
	}{
		{"isolated", map[string]string{"p/a.go": stateUser, "p/main_test.go": isolatingMain}, nil, nil},
		{"no TestMain", map[string]string{"p/a.go": stateUser}, nil,
			[]string{"p uses lifecycle.DefaultStateDir (p/a.go:3:"}},
		{"TestMain without the helper", map[string]string{"p/a.go": stateUser,
			"p/main_test.go": "package p\nfunc TestMain(m *testing.M) { m.Run() }\n"}, nil,
			[]string{"p uses lifecycle.DefaultStateDir"}},
		{"helper after another statement", map[string]string{"p/a.go": stateUser,
			"p/main_test.go": "package p\n" + testsupportImport + "func TestMain(m *testing.M) { m.Run(); testsupport.IsolateHome() }\n"}, nil,
			[]string{"p uses lifecycle.DefaultStateDir"}},
		{"one of two tagged TestMains without the helper", map[string]string{"p/a.go": stateUser, "p/main_test.go": isolatingMain,
			"p/other_test.go": "//go:build other\n\npackage p\nfunc TestMain(m *testing.M) { m.Run() }\n"}, nil,
			[]string{"p uses lifecycle.DefaultStateDir"}},
		{"the built CLI in a tagged test", map[string]string{
			"p/a_test.go": "//go:build never\n\npackage p_test\n" + testsupportImport + "func TestA(t *testing.T) { testsupport.BuildBrigada(t) }\n"}, nil,
			[]string{"p uses testsupport.BuildBrigada (p/a_test.go:5:"}},
		{"harness home without the helper", map[string]string{"p/a.go": homeUser}, nil,
			[]string{"p uses harnesshome.Ensure (p/a.go:3:"}},
		{"harness home with the helper", map[string]string{"p/a.go": homeUser, "p/main_test.go": isolatingMain}, nil, nil},
		{"renamed import, value kept in a variable", map[string]string{
			"p/a.go": "package p\nimport lc \"" + modulePath + lifecycleDir + "\"\nvar path = lc.DefaultConfigPath\n"}, nil,
			[]string{"p uses lifecycle.DefaultConfigPath"}},
		{"dot import", map[string]string{
			"p/a.go": "package p\nimport . \"" + modulePath + lifecycleDir + "\"\nvar path = DefaultConfigPath()\n"}, nil,
			[]string{"p uses lifecycle.DefaultConfigPath"}},
		{"the package itself", map[string]string{
			lifecycleDir + "/a.go": "package lifecycle\nfunc DefaultStateDir() string { return \"\" }\nfunc f() { DefaultStateDir() }\n"}, nil,
			[]string{lifecycleDir + " uses lifecycle.DefaultStateDir (" + lifecycleDir + "/a.go:3:"}},
		{"a declaration and a namesake are no use", map[string]string{
			lifecycleDir + "/a.go": "package lifecycle\nfunc DefaultStateDir() string { return \"\" }\n",
			"p/a.go":               "package p\nfunc DefaultStateDir() {}\nfunc f() { DefaultStateDir() }\n"}, nil, nil},
		{"testdata is skipped", map[string]string{"p/testdata/a.go": stateUser}, nil, nil},
		{"opted out", map[string]string{"p/live_test.go": liveTest}, live, nil},
		{"opted out beside another use", map[string]string{"p/live_test.go": liveTest, "p/a.go": stateUser}, live,
			[]string{"p uses lifecycle.DefaultStateDir (p/a.go:3:"}},
		{"stale opt-out", map[string]string{"p/a.go": "package p\n"}, live,
			[]string{"the opt-out of TestLive in p matches no test"}},
		{"opt-out in an isolated package", map[string]string{"p/live_test.go": liveTest, "p/main_test.go": isolatingMain}, live,
			[]string{"the opt-out of TestLive in p has no effect"}},
		{"opt-out without a reason", map[string]string{"p/live_test.go": liveTest}, []homeOptOut{{"p", "TestLive", ""}},
			[]string{"gives no reason"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			for name, src := range c.files {
				file := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, problems, err := scanHomeIsolation(root, c.optOuts)
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != len(c.want) {
				t.Fatalf("problems = %q, want %d", problems, len(c.want))
			}
			for i, want := range c.want {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %q does not contain %q", problems[i], want)
				}
			}
		})
	}
}
