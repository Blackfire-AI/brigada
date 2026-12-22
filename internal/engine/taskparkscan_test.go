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

// The source scan behind parkTaskTx: no statement of the package's
// non-test code writes tasks.state, or inserts a task, outside the park
// function unless its site is listed here with the reason it is no park.
// It reads the SQL, not the Go value bound to it, so a state bound from
// a variable is found as a literal one is.

// taskStateSite is one function of one file that writes tasks.state or
// inserts a task.
type taskStateSite struct {
	file, fn string
}

// taskStateWrites lists every allowed site with how many such statements
// it holds and the one-line reason none of them parks a task.
var taskStateWrites = map[taskStateSite]struct {
	n   int
	why string
}{
	{"taskstate.go", "taskRunningTx"}:        {2, "never writes needs_foreman: binds running, at a lease"},
	{"taskstate.go", "taskConflictRoundTx"}:  {1, "never writes needs_foreman: binds running, for a conflict round"},
	{"taskstate.go", "queueReviewTx"}:        {1, "never writes needs_foreman: binds reviewing"},
	{"taskstate.go", "taskDoneTx"}:           {1, "never writes needs_foreman: binds done"},
	{"commitmessage.go", "SetCommitMessage"}: {1, "never writes needs_foreman: binds done, the message the foreman wrote"},
	{"landretry.go", "retryLandingTx"}:       {1, "never writes needs_foreman: binds done, the retry leaving the park"},
	{"landdetect.go", "settleLandedTx"}:      {1, "never writes needs_foreman: binds done, a hand landing leaving the park"},
	{"approval.go", "cancelPlanTx"}:          {1, "never writes needs_foreman: binds cancelled, the plan's cancel"},
	{"answer.go", "answerTx"}:                {1, "never writes needs_foreman: binds ready, the answer leaving the park"},
	{"answer.go", "queueSeededRestartTx"}:    {1, "never writes needs_foreman: binds ready, the restart leaving the park"},
	{"planamend.go", "amendPlanTx"}:          {3, "never writes needs_foreman: binds cancelled, a respecified task's pending and an added task's pending; a held one parks through parkTaskTx after it"},
	{"planamend.go", "readyPlanTasksTx"}:     {1, "never writes needs_foreman: binds ready"},
	{"planrecover.go", "applyPlanFileTx"}:    {2, "a rebuild, not a park (V3)"},
	{"taskretire.go", "retireTx"}:            {1, "never writes needs_foreman: binds retired"},
	{"plans.go", "createPlanTx"}:             {1, "never writes needs_foreman: inserts pending, always, at plan create"},
	{"plans.go", "releaseDependentsTx"}:      {1, "never writes needs_foreman: binds ready"},
	{"planrelease.go", "releaseHeldTasksTx"}: {1, "never writes needs_foreman: binds pending, the release of a plan hold"},
	{"tasks.go", "submitTaskTx"}:             {1, "never writes needs_foreman: inserts state 'ready', the debug submit"},
}

var (
	taskUpdateRE = regexp.MustCompile(`(?is)\bUPDATE\s+(?:OR\s+\w+\s+)?tasks\b(.*)`)
	taskInsertRE = regexp.MustCompile(`(?i)\b(?:INSERT(?:\s+OR\s+\w+)?|REPLACE)\s+INTO\s+tasks\b`)
	taskWhereRE  = regexp.MustCompile(`(?i)\bWHERE\b`)
	taskStateRE  = regexp.MustCompile(`(?i)(?:^|[\s,.])state\s*=`)
)

// writesTaskState reports whether the SQL text sets tasks.state or
// inserts a task. An UPDATE's SET list runs to its WHERE, or to the end
// of the literal when the statement goes on in another.
func writesTaskState(sql string) bool {
	if taskInsertRE.MatchString(sql) {
		return true
	}
	m := taskUpdateRE.FindStringSubmatch(sql)
	if m == nil {
		return false
	}
	set := m[1]
	if loc := taskWhereRE.FindStringIndex(set); loc != nil {
		set = set[:loc[0]]
	}
	return taskStateRE.MatchString(set)
}

// scanTaskStateWrites counts the task-state statements of each function
// of the Go sources in dir, test files left out, and the lines they
// stand on.
func scanTaskStateWrites(t *testing.T, dir string) (map[taskStateSite]int, map[taskStateSite][]int) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	counts, lines := map[taskStateSite]int{}, map[taskStateSite][]int{}
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		note := func(fn string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				text, err := strconv.Unquote(lit.Value)
				if err != nil || !writesTaskState(text) {
					return true
				}
				site := taskStateSite{filepath.Base(path), fn}
				counts[site]++
				lines[site] = append(lines[site], fset.Position(lit.Pos()).Line)
				return true
			})
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				note(fd.Name.Name, fd)
			} else {
				note("", d)
			}
		}
	}
	return counts, lines
}

// taskStateViolations compares a scan with the allowlist: a site that is
// not listed, one holding more statements than listed, and a listed site
// the scan no longer finds as listed.
func taskStateViolations(counts map[taskStateSite]int, lines map[taskStateSite][]int) []string {
	var out []string
	for site, n := range counts {
		if site == (taskStateSite{"taskpark.go", "parkTaskTx"}) {
			continue
		}
		allowed, ok := taskStateWrites[site]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s: %s writes tasks.state or inserts a task at line %v outside parkTaskTx and is not on the allowlist", site.file, site.fn, lines[site]))
		case n != allowed.n:
			out = append(out, fmt.Sprintf("%s: %s holds %d statements writing tasks.state or inserting a task (lines %v), the allowlist names %d", site.file, site.fn, n, lines[site], allowed.n))
		}
	}
	for site, allowed := range taskStateWrites {
		if _, ok := counts[site]; !ok {
			out = append(out, fmt.Sprintf("%s: %s is on the allowlist (%s) and writes nothing: drop the entry", site.file, site.fn, allowed.why))
		}
	}
	sort.Strings(out)
	return out
}

// TestTaskStateWritersGoThroughPark: the package's own sources hold no
// write of tasks.state and no task insert outside parkTaskTx and the
// allowlist, whose every entry gives its reason.
func TestTaskStateWritersGoThroughPark(t *testing.T) {
	counts, lines := scanTaskStateWrites(t, ".")
	if n := counts[taskStateSite{"taskpark.go", "parkTaskTx"}]; n != 2 {
		t.Errorf("parkTaskTx holds %d state writes, want its 2 (with and without a land cause)", n)
	}
	for _, v := range taskStateViolations(counts, lines) {
		t.Error(v)
	}
	for site, allowed := range taskStateWrites {
		if strings.TrimSpace(allowed.why) == "" || strings.Contains(allowed.why, "\n") {
			t.Errorf("%s: %s is on the allowlist without a one-line reason", site.file, site.fn)
		}
		if site.file == "planrecover.go" && allowed.why != "a rebuild, not a park (V3)" {
			t.Errorf("planrecover.go: %s has the reason %q; a rebuild can restore needs_foreman", site.fn, allowed.why)
		}
	}
}

// TestTaskStateScanFindsPlantedWrites: the scan fails on a direct write
// planted beside the package's sources — a literal needs_foreman, a
// state bound from a variable, an insert of a held task — and passes the
// statements that only read the state or write another column.
func TestTaskStateScanFindsPlantedWrites(t *testing.T) {
	for _, c := range []struct {
		name, body string
		found      bool
	}{
		{"constant", "tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`, taskNeedsForeman, now, id)", true},
		{"variable", "state := pick()\n\ttx.Exec(`UPDATE tasks SET spec = ?, state = ? WHERE id = ?`, spec, state, id)", true},
		{"literal", "tx.Exec(\"UPDATE tasks SET updated_at = ?,\\n\\t\\tstate = 'needs_foreman' WHERE id = ?\", now, id)", true},
		{"split", "q := `UPDATE tasks SET state = ?`\n\ttx.Exec(q+` WHERE id = ?`, state, id)", true},
		{"insert", "tx.Exec(`INSERT INTO tasks (plan_id, title, state) VALUES (?, ?, 'needs_foreman')`, plan, title)", true},
		{"insert variable", "tx.Exec(`INSERT OR REPLACE INTO tasks (id, state) VALUES (?, ?)`, id, state)", true},
		{"where only", "tx.Exec(`UPDATE tasks SET note = NULL WHERE id = ? AND state = ?`, id, state)", false},
		{"another column", "tx.Exec(`UPDATE tasks SET stop_pending = ?, land_skip_ready = 0 WHERE id = ?`, note, id)", false},
		{"another table", "tx.Exec(`UPDATE plans SET state = ? WHERE id = ?`, state, id)\n\ttx.Exec(`INSERT INTO task_deps (task_id) VALUES (?)`, id)", false},
		{"a read", "tx.QueryRow(`SELECT state FROM tasks WHERE state = ?`, state)", false},
	} {
		dir := t.TempDir()
		src := "package engine\n\nfunc planted() {\n\t" + c.body + "\n}\n"
		if err := os.WriteFile(filepath.Join(dir, "planted.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		// A test file is not the package's code and is never read.
		if err := os.WriteFile(filepath.Join(dir, "planted_test.go"), []byte("package engine\n\nfunc plantedTest() {\n\ttx.Exec(`UPDATE tasks SET state = ?`, s)\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		counts, lines := scanTaskStateWrites(t, dir)
		site := taskStateSite{"planted.go", "planted"}
		if got := counts[site] > 0; got != c.found {
			t.Errorf("%s: found = %v, want %v", c.name, got, c.found)
		}
		if len(counts) > 1 || (len(counts) == 1 && counts[site] == 0) {
			t.Errorf("%s: the scan read %v, want planted.go alone", c.name, counts)
		}
		var named bool
		for _, v := range taskStateViolations(counts, lines) {
			named = named || strings.HasPrefix(v, "planted.go: planted writes tasks.state or inserts a task")
		}
		if named != c.found {
			t.Errorf("%s: a violation names the plant = %v, want %v", c.name, named, c.found)
		}
	}
}
