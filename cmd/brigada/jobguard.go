package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Blackfire-AI/brigada/internal/runner"
)

// The job guard (design §5.8): a command run by a job must not drive the
// engine that job runs under. The runner marks a job's environment with
// the state directory (runner.JobStateDirVar), and a command on that
// directory is judged here; a second mark (runner.JobConfigVar) names the
// engine's config file, which init must not write. It guards against accidents, not against a
// process that unsets the mark.

// commandClass says what a command does to the engine, its processes and
// the state directory's files.
type commandClass string

const (
	// classRead changes none of them; refreshing a cache file is a read.
	classRead commandClass = "read"
	// classWrite changes one of them, with or without the API.
	classWrite commandClass = "write"
	// classBridge acts for the job under the job's own token.
	classBridge commandClass = "bridge"
)

// commandClasses is the class of every command, keyed by the name its
// flag set is made with; a test fails for a command that has none. mcp is
// one flag set with three forms: --client and --coordinator bear the
// user's client token, so they are reads whose client refuses the writes,
// and the bare name is the --socket bridge. hold makes no flag set.
var commandClasses = map[string]commandClass{
	"mcp":       classBridge,
	"readscope": classBridge,

	"agent reset":     classWrite,
	"agents add":      classWrite,
	"agents remove":   classWrite,
	"agents reset":    classWrite,
	"agents update":   classWrite,
	"ask":             classWrite,
	"attach":          classWrite,
	"cancel":          classWrite,
	"engine":          classWrite,
	"init":            classWrite,
	"land approve":    classWrite,
	"land reject":     classWrite,
	"pause":           classWrite,
	"plan approve":    classWrite,
	"plan reject":     classWrite,
	"project import":  classWrite,
	"project set":     classWrite,
	"push approve":    classWrite,
	"release approve": classWrite,
	"release reject":  classWrite,
	"release request": classWrite,
	"recover":         classWrite,
	"remove":          classWrite,
	"resume":          classWrite,
	"review":          classWrite,
	"runner":          classWrite,
	"start":           classWrite,
	"stop":            classWrite,
	"task restart":    classWrite,
	"task retire":     classWrite,
	"task submit":     classWrite,

	"agents":               classRead,
	"budget":               classRead, // --wakes is refused by the client
	"capacity":             classRead,
	"config":               classRead,
	"diff":                 classRead,
	"doctor":               classRead,
	"history":              classRead,
	"hold":                 classRead,
	"instructions convert": classRead,
	"instructions diff":    classRead,
	"instructions show":    classRead,
	"land":                 classRead, // by hand: it changes the user's checkout alone
	"licenses":             classRead,
	"logs":                 classRead,
	"mcp --client":         classRead,
	"mcp --coordinator":    classRead,
	"project foreman":      classRead, // --harness is refused by the client
	"project list":         classRead,
	"project show":         classRead,
	"report":               classRead,
	"retro":                classRead,
	"stats":                classRead,
	"status":               classRead,
	"top":                  classRead,
	"version":              classRead,
	"wait":                 classRead,
}

// classOf is the class of the command that made the parsed flag set. A
// command without one counts as a write, so a forgotten entry refuses
// too much rather than too little.
func classOf(fs *flag.FlagSet) commandClass {
	name := fs.Name()
	if name == "mcp" {
		for _, form := range []string{"client", "coordinator"} {
			if f := fs.Lookup(form); f != nil && f.Value.String() == "true" {
				name = "mcp --" + form
			}
		}
	}
	if class, ok := commandClasses[name]; ok {
		return class
	}
	return classWrite
}

// jobStateDir returns the state directory the job's environment marks,
// when stateDir is that directory; ok is false with no mark or on any
// other directory.
func jobStateDir(stateDir string) (marked string, ok bool) {
	marked = os.Getenv(runner.JobStateDirVar)
	if marked == "" || !sameStateDir(stateDir, marked) {
		return "", false
	}
	return marked, true
}

// sameStateDir compares two directories, both absolute with symlinks resolved.
// The file system's own answer counts too: a relative path under a
// symlinked working directory reads differently as text.
func sameStateDir(a, b string) bool {
	if resolveStateDir(a) == resolveStateDir(b) {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// resolveStateDir is dir made absolute with its symlinks resolved. Of a path
// that does not exist yet, the nearest existing parent is resolved and
// the rest is kept.
func resolveStateDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	rest := ""
	for p := abs; ; p = filepath.Dir(p) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, rest)
		}
		if p == filepath.Dir(p) {
			return abs
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// jobPrivate ends the texts of the guard: a private engine needs both.
const jobPrivate = "for a private engine, name another directory with --state-dir DIR and its own config file with --config FILE"

// jobRefusal is the one text of every refusal of the guard on the state
// directory.
func jobRefusal(marked string) error {
	return fmt.Errorf("a command run by a job cannot change the engine that job runs under (state directory %s); %s", marked, jobPrivate)
}

// absJobConfig is the config file path made absolute, the value of the
// second mark; it is called before the working directory changes.
func absJobConfig(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return filepath.Abs(path)
}

// jobConfigRefusal is the text of the refusal on the marked config file.
func jobConfigRefusal(marked string) error {
	return fmt.Errorf("a command run by a job cannot change the config file of the engine that job runs under (config file %s); for a private engine, name another directory with --state-dir DIR and its own config file with --config FILE", marked)
}

// guardConfigWrite refuses a write of configPath, the config file init
// resolved, when the second mark names it. Both paths are compared with
// symlinks resolved, one that does not exist yet by its nearest existing
// parent; the state directory does not matter. Every writer of the
// config file calls it before it writes or asks anything further.
func guardConfigWrite(configPath string) error {
	marked := os.Getenv(runner.JobConfigVar)
	if marked == "" || !sameStateDir(configPath, marked) {
		return nil
	}
	return jobConfigRefusal(marked)
}

// guardCommand refuses a write command on the marked state directory. A
// read passes: the client connect returns refuses what it would change.
func guardCommand(class commandClass, stateDir string) error {
	if class != classWrite {
		return nil
	}
	if marked, ok := jobStateDir(stateDir); ok {
		return jobRefusal(marked)
	}
	return nil
}

// engineStart decides whether a command may start an engine on demand in
// stateDir; when it may not, why ends the message that none is answering.
func engineStart(stateDir string, noStart bool) (start bool, why string) {
	if marked, ok := jobStateDir(stateDir); ok {
		return false, fmt.Sprintf("a command run by a job does not start the engine that job runs under (state directory %s), so it was not started; %s", marked, jobPrivate)
	}
	if noStart {
		return false, "--no-start is set, so it was not started"
	}
	return true, ""
}
