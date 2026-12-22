package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// newFlagSet is the shared factory, replaceable in tests to inspect each
// command's actual registrations without maintaining a second flag list.
var newFlagSet = makeFlagSet

// makeFlagSet keeps flag diagnostics muted; parse chooses the output stream.
func makeFlagSet(name, synopsis, description string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s\n\n%s\n\nFlags:\n", synopsis, description)
		fs.PrintDefaults()
	}
	return fs
}

// commonFlags are the flags every command shares (§2): where the state
// lives and which config file tunes it. Resolution order is defaults,
// then the config file, then the flag.
type commonFlags struct {
	fs       *flag.FlagSet
	stateDir string
	config   string
}

// addCommon registers the common flags on fs and keeps them by its side.
func addCommon(fs *flag.FlagSet) *commonFlags {
	c := &commonFlags{fs: fs}
	fs.StringVar(&c.stateDir, "state-dir", "", "state directory (default: $XDG_STATE_HOME/brigada, else ~/.local/state/brigada)")
	fs.StringVar(&c.config, "config", "", "config file (default: $XDG_CONFIG_HOME/brigada/config, else ~/.config/brigada/config)")
	return c
}

// parse reports help on stdout and errors on stderr. stop tells the caller
// to return code, including when help successfully exits with code zero.
func (c *commonFlags) parse(stdout, stderr io.Writer, args []string) (code int, stop bool) {
	if err := c.fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			c.fs.SetOutput(stdout)
			c.fs.Usage()
			c.fs.SetOutput(io.Discard)
			return 0, true
		}
		return usagef(commandStderr(stderr, c.fs.Name()), "%v", err), true
	}
	return 0, false
}

// runtime is one command's resolved context: the state directory, the
// engine's paths inside it, and the config file that tuned them.
type runtime struct {
	stateDir    string
	paths       lifecycle.Paths
	configPath  string // the config file consulted; "" when none was
	explicitCfg bool   // the config file was named explicitly
	file        lifecycle.FileConfig
}

// resolveRuntime folds defaults, the config file and the flags into one
// runtime. A config file named explicitly must exist; the default one is
// consulted only when it does. The job guard refuses a write command here,
// once the state directory is known and before the command does anything.
func resolveRuntime(c *commonFlags, stderr io.Writer) (*runtime, int) {
	path := c.config
	explicit := path != ""
	if path == "" {
		path = lifecycle.DefaultConfigPath()
	}
	loadConfig := lifecycle.LoadConfigFile
	if explicit {
		loadConfig = lifecycle.LoadRequiredConfigFile
	}
	file, err := loadConfig(path)
	if err != nil {
		return nil, fail(stderr, err)
	}
	stateDir := c.stateDir
	if stateDir == "" {
		stateDir = file.StateDir
	}
	if stateDir == "" {
		stateDir = lifecycle.DefaultStateDir()
	}
	if err := guardCommand(classOf(c.fs), stateDir); err != nil {
		return nil, fail(stderr, err)
	}
	rt := &runtime{
		stateDir:    stateDir,
		paths:       lifecycle.PathsOf(stateDir),
		configPath:  path,
		explicitCfg: explicit,
		file:        file,
	}
	if err := lifecycle.CheckSocketPath(rt.paths.Socket); err != nil {
		return nil, fail(stderr, err)
	}
	return rt, 0
}

// moveToStateDir makes the state directory the process's working
// directory, creating it (0700) when it does not exist yet. A daemon
// and its children must not sit in a launcher's directory that can be
// removed; the state directory is home from the moment the runtime
// resolves (§13). A relative state directory is made absolute first, so
// the paths derived from it still point at it.
func moveToStateDir(rt *runtime, stderr io.Writer) int {
	abs, err := filepath.Abs(rt.stateDir)
	if err == nil {
		err = os.MkdirAll(abs, 0o700)
	}
	if err == nil {
		err = os.Chdir(abs)
	}
	if err != nil {
		return fail(stderr, fmt.Errorf("move to the state directory: %w", err))
	}
	rt.stateDir = abs
	rt.paths = lifecycle.PathsOf(abs)
	return 0
}

// configForStart is the config path to hand an engine started on demand
// (§13): the file the client named, so the engine reads what the client
// read; a default file the engine finds on its own.
func (rt *runtime) configForStart() string {
	if rt.explicitCfg {
		return rt.configPath
	}
	return ""
}

// ensureEngine makes sure an engine answers on the runtime's socket
// (§13): started on demand unless noStart or the job guard (§5.8)
// refuses. Client commands and the runner share it.
func ensureEngine(ctx context.Context, rt *runtime, noStart bool, stderr io.Writer) int {
	if start, why := engineStart(rt.stateDir, noStart); !start {
		if !lifecycle.EngineRunning(ctx, rt.paths.Socket) {
			return fail(stderr, fmt.Errorf("no engine is answering on %s; %s", rt.paths.Socket, why))
		}
		return 0
	}
	if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{
		Socket:     rt.paths.Socket,
		StateDir:   rt.stateDir,
		ConfigPath: rt.configForStart(),
	}); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// connect ensures an engine answers and returns a client speaking with
// the given role's token (§13). On the state directory a job's environment
// marks, the client refuses every call that is not a GET (§5.8), whatever
// the command's class.
func connect(ctx context.Context, rt *runtime, role string, noStart bool, stderr io.Writer) (*api.Client, int) {
	if code := ensureEngine(ctx, rt, noStart, stderr); code != 0 {
		return nil, code
	}
	_, secret, err := lifecycle.TokenForRole(rt.paths.Tokens, role)
	if err != nil {
		return nil, fail(stderr, err)
	}
	client := api.NewClient(rt.paths.Socket, secret)
	if marked, ok := jobStateDir(rt.stateDir); ok {
		client = client.RefuseWrites(jobRefusal(marked))
	}
	return client, 0
}

// formatUptime renders an uptime: whole seconds, nothing sub-second, so
// a status taken twice in one second reads the same twice.
func formatUptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

// parseStartedAt reads the engine's started_at into a time, for the
// uptime; a zero time means "not recorded".
func parseStartedAt(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// runnerStateDir is where the runner role keeps its own workspace —
// mirrors, worktrees, records — inside the shared state directory.
func runnerStateDir(rt *runtime) string {
	return filepath.Join(rt.stateDir, "runner")
}
