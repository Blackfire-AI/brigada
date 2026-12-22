package release

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	ciCurlRunKey  = regexp.MustCompile(`^(\s*(?:- )?)run:(?:\s+(.*?))?\s*$`)
	ciCurlUsesKey = regexp.MustCompile(`^\s*(?:- )?uses:\s+['"]?\./([^'"\s#]+)`)
	ciCurlScript  = regexp.MustCompile(`[\w./-]*[\w-]\.sh\b`)
	ciCurlNumber  = regexp.MustCompile(`^[0-9]+$`)
	ciCurlAssign  = regexp.MustCompile(`^\w+=`)
)

// ciCurlRuns returns the shell text of every run step in a workflow or
// action file. A folded or plain multi-line value comes back as one line.
func ciCurlRuns(yaml string) []string {
	lines := strings.Split(yaml, "\n")
	var runs []string
	for i := 0; i < len(lines); i++ {
		m := ciCurlRunKey.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		column, value := len(m[1]), m[2]
		var more []string
		for i+1 < len(lines) {
			next := lines[i+1]
			text := strings.TrimLeft(next, " ")
			if text != "" && len(next)-len(text) <= column {
				break
			}
			more = append(more, text)
			i++
		}
		switch {
		case strings.HasPrefix(value, "|"):
			runs = append(runs, strings.Join(more, "\n"))
		case strings.HasPrefix(value, ">"):
			runs = append(runs, strings.Join(more, " "))
		default:
			if n := len(value); n > 1 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
				value = value[1 : n-1]
			}
			runs = append(runs, strings.TrimSpace(value+" "+strings.Join(more, " ")))
		}
	}
	return runs
}

// ciCurlCommands splits shell text into commands, each a list of words.
// A backslash at the end of a line continues it, a comment is dropped,
// and a command substitution is a command of its own. A quote ends with
// its line, so a stray one in a here-document hides nothing below it.
func ciCurlCommands(shell string) [][]string {
	type frame struct {
		words  []string
		word   strings.Builder
		quote  byte
		inWord bool
	}
	var commands [][]string
	stack := []*frame{{}}
	top := func() *frame { return stack[len(stack)-1] }
	endWord := func() {
		if f := top(); f.inWord {
			f.words = append(f.words, f.word.String())
			f.word.Reset()
			f.inWord = false
		}
	}
	endCommand := func() {
		endWord()
		if f := top(); len(f.words) > 0 {
			commands = append(commands, f.words)
			f.words = nil
		}
	}
	add := func(c byte) {
		top().word.WriteByte(c)
		top().inWord = true
	}
	endLine := func() {
		for len(stack) > 1 {
			endCommand()
			stack = stack[:len(stack)-1]
		}
		endCommand()
		top().quote = 0
	}
	for i := 0; i < len(shell); i++ {
		c, f := shell[i], top()
		var next byte
		if i+1 < len(shell) {
			next = shell[i+1]
		}
		switch {
		case c == '\n':
			endLine()
		case c == '\\' && f.quote != '\'':
			if next != '\n' && next != 0 {
				add(next)
			}
			i++
		case f.quote != 0 && c == f.quote:
			f.quote = 0
		case f.quote != '\'' && c == '$' && next == '(':
			stack = append(stack, &frame{})
			i++
		case f.quote != 0:
			add(c)
		case c == '\'' || c == '"':
			f.quote, f.inWord = c, true
		case c == '#' && !f.inWord:
			for i+1 < len(shell) && shell[i+1] != '\n' {
				i++
			}
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
		case c == ')' && len(stack) > 1:
			endCommand()
			stack = stack[:len(stack)-1]
		case c == '&' && (next == '>' || (i > 0 && shell[i-1] == '>')):
			add(c)
		case strings.IndexByte(";&|()`", c) >= 0:
			endCommand()
		default:
			add(c)
		}
	}
	endLine()
	return commands
}

// ciCurlName returns the word a command starts with, past shell
// keywords, assignments and sudo.
func ciCurlName(words []string) string {
	for _, w := range words {
		switch {
		case slices.Contains([]string{"if", "then", "elif", "else", "while", "until", "do", "!", "{", "time", "exec", "sudo"}, w):
		case ciCurlAssign.MatchString(w):
		default:
			return w
		}
	}
	return ""
}

// ciCurlDownload returns the arguments of the curl a command runs. Any
// curl word counts, so that one behind a wrapper such as timeout is not
// missed, except where the command only looks curl up or installs it.
func ciCurlDownload(words []string) ([]string, bool) {
	switch ciCurlName(words) {
	case "which", "type", "hash", "apt", "apt-get", "apk", "dnf", "yum", "brew":
		return nil, false
	case "command":
		if slices.Contains(words, "-v") || slices.Contains(words, "-V") {
			return nil, false
		}
	}
	for i, w := range words {
		if path.Base(w) == "curl" {
			return words[i+1:], true
		}
	}
	return nil, false
}

// ciCurlProblems returns one message per way a curl download misses its
// retry options, in the workflow's run steps, in the local actions it
// uses and in the scripts those run, and the paths of those scripts. A
// script that is only an argument of shellcheck is linted, not run. An
// action or script that read cannot return is a problem, and so is
// finding no curl download anywhere. read takes a path from the
// repository root.
func ciCurlProblems(workflow string, read func(string) (string, error)) (problems, scripts []string) {
	downloads := 0
	seen := map[string]bool{}
	check := func(where, shell string) {
		for _, words := range ciCurlCommands(shell) {
			args, ok := ciCurlDownload(words)
			if !ok {
				continue
			}
			downloads++
			retry := false
			for i := 0; i+1 < len(args); i++ {
				retry = retry || args[i] == "--retry" && ciCurlNumber.MatchString(args[i+1])
			}
			call := where + ": curl " + strings.Join(args, " ")
			if !retry {
				problems = append(problems, call+": no --retry with a number")
			}
			if !slices.Contains(args, "--retry-all-errors") {
				problems = append(problems, call+": no --retry-all-errors")
			}
		}
	}
	var scan func(where, yaml string)
	scan = func(where, yaml string) {
		for _, l := range strings.Split(yaml, "\n") {
			m := ciCurlUsesKey.FindStringSubmatch(l)
			if m == nil || seen[m[1]] {
				continue
			}
			seen[m[1]] = true
			file := path.Join(m[1], "action.yml")
			action, err := read(file)
			if err != nil {
				problems = append(problems, fmt.Sprintf("cannot read the local action %s: %v", file, err))
				continue
			}
			scan(file, action)
		}
		for _, run := range ciCurlRuns(yaml) {
			check(where, run)
			for _, words := range ciCurlCommands(run) {
				if ciCurlName(words) == "shellcheck" {
					continue
				}
				for _, w := range words {
					if strings.Contains(w, "://") {
						continue
					}
					for _, name := range ciCurlScript.FindAllString(w, -1) {
						name = path.Clean(name)
						if seen[name] {
							continue
						}
						seen[name] = true
						scripts = append(scripts, name)
						script, err := read(name)
						if err != nil {
							problems = append(problems, fmt.Sprintf("cannot read the script %s: %v", name, err))
							continue
						}
						check(name, script)
					}
				}
			}
		}
	}
	scan("workflow", workflow)
	if downloads == 0 {
		problems = append(problems, "no curl download found in the workflow or the scripts it runs")
	}
	return problems, scripts
}

func TestCICurlProblems(t *testing.T) {
	const good = "curl -fsSL --retry 5 --retry-all-errors -o f https://x/f"
	step := func(run string) string {
		return "jobs:\n  a:\n    steps:\n      - run: " + run + "\n"
	}
	block := func(lines ...string) string {
		return step("|\n          " + strings.Join(lines, "\n          "))
	}
	cases := []struct {
		name    string
		wf      string
		files   map[string]string
		bad     int
		scripts []string
	}{
		{name: "both options", wf: step(good)},
		{name: "retry missing", wf: step("curl --retry-all-errors https://x/f"), bad: 1},
		{name: "retry without a number", wf: step("curl --retry --retry-all-errors https://x/f"), bad: 1},
		{name: "retry-all-errors missing", wf: step("curl --retry 5 https://x/f"), bad: 1},
		{name: "both missing", wf: step("curl -fsSL https://x/f"), bad: 2},
		{name: "commented-out curl", wf: block("# curl https://x/f", good)},
		{name: "options in a comment", wf: step("curl https://x/f # --retry 5 --retry-all-errors"), bad: 2},
		{name: "only a commented-out curl", wf: block("# " + good), bad: 1},
		{name: "continued line", wf: block(`curl -fsS --retry 60 --retry-all-errors \`, "  http://x/")},
		{name: "options on a continued line", wf: block(`curl -fsS \`, "  --retry 60 --retry-all-errors http://x/")},
		{name: "options on the next command", wf: block("curl https://x/f", "echo --retry 5 --retry-all-errors"), bad: 2},
		{name: "quoted ampersand", wf: step(`curl "https://x/f?a=1&b=2" --retry 5 --retry-all-errors`)},
		{name: "curl in a substitution", wf: step(`v="$(curl https://x/f)" && ` + good), bad: 2},
		{name: "curl behind a wrapper", wf: step("timeout 60 curl https://x/f"), bad: 2},
		{name: "folded run", wf: step(">\n          curl\n          --retry 5 --retry-all-errors https://x/f")},
		{name: "curl looked up", wf: block("command -v curl >/dev/null", good)},
		{name: "only a lookup", wf: step("command -v curl"), bad: 1},
		{name: "script only linted", wf: block("shellcheck a.sh scripts/b.sh", good)},
		{
			name:    "script linted and another run on one line",
			wf:      step("scripts/i.sh shellcheck && shellcheck a.sh scripts/i.sh"),
			files:   map[string]string{"scripts/i.sh": good},
			scripts: []string{"scripts/i.sh"},
		},
		{
			name:    "script run in a condition",
			wf:      block("shellcheck scripts/c.sh", "if ! ./scripts/c.sh; then exit 0; fi", good),
			files:   map[string]string{"scripts/c.sh": "curl https://x/f\n"},
			bad:     2,
			scripts: []string{"scripts/c.sh"},
		},
		{
			name:    "script run without curl",
			wf:      block("scripts/n.sh", good),
			files:   map[string]string{"scripts/n.sh": "echo hi\n"},
			scripts: []string{"scripts/n.sh"},
		},
		{
			name:    "stray quote in a here-document",
			wf:      step("scripts/h.sh"),
			files:   map[string]string{"scripts/h.sh": "cat <<EOF\ndon't\nEOF\ncurl https://x/f\n"},
			bad:     2,
			scripts: []string{"scripts/h.sh"},
		},
		{
			name: "script run by a local action",
			wf:   "jobs:\n  a:\n    steps:\n      - uses: ./.github/actions/w\n",
			files: map[string]string{
				".github/actions/w/action.yml": "runs:\n  steps:\n    - run: scripts/w.sh\n      shell: bash\n",
				"scripts/w.sh":                 good,
			},
			scripts: []string{"scripts/w.sh"},
		},
		{name: "unreadable script", wf: block("scripts/gone.sh", good), bad: 1, scripts: []string{"scripts/gone.sh"}},
		{name: "unreadable local action", wf: block(good) + "      - uses: ./.github/actions/gone\n", bad: 1},
		{name: "no curl anywhere", wf: step("go vet ./..."), bad: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			read := func(name string) (string, error) {
				if s, ok := c.files[name]; ok {
					return s, nil
				}
				return "", os.ErrNotExist
			}
			got, scripts := ciCurlProblems(c.wf, read)
			if len(got) != c.bad {
				t.Errorf("problems = %q, want %d", got, c.bad)
			}
			if !slices.Equal(scripts, c.scripts) {
				t.Errorf("scripts = %q, want %q", scripts, c.scripts)
			}
		})
	}
}

// TestCICurlDownloadsRetry checks the real ci.yml and what it runs.
func TestCICurlDownloadsRetry(t *testing.T) {
	read := func(name string) (string, error) {
		raw, err := os.ReadFile("../../" + name)
		return string(raw), err
	}
	workflow, err := read(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	problems, scripts := ciCurlProblems(workflow, read)
	t.Logf("scripts ci.yml runs: %q", scripts)
	for _, p := range problems {
		t.Error(p)
	}
}
