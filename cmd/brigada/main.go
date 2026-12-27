// Command brigada is the one binary of the brigada engine: the client,
// the engine, the runner and the foreman's MCP bridge are all roles of
// this same binary (design §2). Every role shares the state directory —
// the store, the socket, the tokens — so a plain `brigada status` can
// start the engine it asks (§13).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/Blackfire-AI/brigada"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/logo"
	"github.com/Blackfire-AI/brigada/internal/version"
)

const usage = `brigada is the single binary of the brigada engine: client,
engine, runner and foreman are all this binary in different roles.

Usage:

	brigada            With no subcommand, attach to this repo's foreman
	                   and chat.
	brigada <command> [arguments]

Commands:

	init            Set up this repository, or, in a folder that is not
	                one, the repositories under it: probe, plan, confirm.
	                (init --take-default <role|skill> resets one default
	                role file or skill to the new default.)
	doctor          Check this repository's pre-flight facts: git identity,
	                remote, push probe, harness sign-in (experimental).
	remove          Remove brigada from this repository; keep its history.
	instructions convert [--yes] <role>
	                Turn a role's full copy of a default into a rules file
	                on base: default; asks before it writes.
	instructions diff <role|skill>
	                Compare a role file or skill with the default it was
	                generated from and with the new default.
	instructions show [role]
	                Print a role's effective text: its base, then the
	                project's rules.
	attach          Attach to this repo's foreman and chat (what a bare
	                brigada runs).
	ask <message>   Send the foreman a message without attaching.
	review --branch <x>
	                Review a branch, with an agent from another model
	                family when one is available; no plan or task.
	engine          Run the engine: store and API on the Unix socket.
	runner          Run a runner: lease jobs, run workers, run checks.
	start           Start the engine and detached runner with saved agents.
	pause           Pause dispatch: the whole engine, or one project
	                with --repo.
	resume          Lift a dispatch pause of the engine or of one
	                project with --repo.
	config          Show every setting, where it lives and how to change it.
	stop            Stop the detached runner (--engine: the engine too;
	                --engine --drain: pause and wait out running jobs
	                first).
	mcp             Serve brigada's tools over stdio: the coordinator's
	                (--coordinator), the client's (--client), or the
	                foreman's for a turn or an attached chat (--socket).
	status          Show the engine, its jobs by status, plans and what
	                needs you (--line: one short line; --json, with
	                --reports-since ID the whole reports after an id).
	wait            Wait until something needs the operator, print one
	                JSON line and exit: for a coding agent's background
	                watcher; never starts the engine (--plan, --task,
	                --for, --cursor, --timeout).
	report          Print a foreman report whole (--job N, --latest).
	task submit     Submit one task directly, without the foreman (a
	                debugging path).
	task restart <task-id> [--note TEXT] [--continue-stopped]
	                Restart a parked task as a fresh attempt; with
	                --continue-stopped from the pushed branch of its
	                time-capped or stalled run, or of a run whose check
	                could not run, instead of the base.
	task retire <task-id>... --reason TEXT
	                Retire tasks that will not land: their jobs stop,
	                their branches stay, a plan closes once nothing
	                else holds it open.
	project foreman Show or set a repo's foreman harness, model and effort
	                (--repo defaults to this repo's origin).
	project list    List the projects: repo, foreman, active plans,
	                needs-you.
	project set     Set project settings: key=value ... (approval limit,
	                default_check, setup, extra_repos, instructions and
	                the rest).
	project show    Show a project's settings and where each comes from
	                (default, set locally, or imported).
	project import  Import this repo's .brigada/project.yaml; --yes
	                accepts replacing hand-set values on a first import.
	history         Show the timeline.
	diff <task-id>  Show what a task changed: git diff base...branch, run
	                inside the repo (--stat, --repo URL).
	land <task-id>...
	                Squash approved tasks onto this branch, one commit each,
	                rerun the default check, print the push command; never
	                pushes (--onto, --repo, --landed, --no-check).
	land approve <task>
	                Release a task's land-gate hold and queue its landing
	                (--and-stop-asking changes the rule that held it).
	land reject <task>
	                Cancel a task's landing; its branch is left as it is.
	push approve [--repo URL]
	                Release the push gate and queue the waiting landings'
	                pushes.
	release request [--issue N]... <sha>
	                Ask for a release of the land target at <sha> to the
	                default branch (--repo URL; experimental).
	release approve <id>
	                Approve a held release, whose push is then queued
	                (experimental).
	release reject <id>
	                Reject a held release, which settles it (experimental).
	logs <job-id>   Show what a job's worker did: the transcript as
	                readable lines (--check, --tail N, --follow, --task N).
	stats           Show attempts, successes, rate and confidence per
	                agent, class and repo.
	retro [<task-id>]
	                Show a project's retro offers and how each ended, or
	                one retro whole (--repo URL, --json; experimental).
	capacity        Show the agents' caps, quota and queues, and each
	                cap layer's use (--project URL).
	top             Watch the engine full-screen: agents, jobs, queue,
	                plans and events (--interval, --project URL).
	agents          Show every model the harnesses offer, marked registered,
	                not registered or superseded, and registered models a
	                CLI no longer lists; read-only.
	agents add <harness>/<model>
	                Register one such model as an agent (--classes,
	                --effort); restart the runner to serve it.
	agents remove <harness>/<model>
	                Remove one agent: delete the lines that register it
	                from the agents file; restart the runner to stop
	                serving it (--now).
	agents update   Move registered agents to the newer model of their
	                line the CLIs list (--yes, --dry-run, --foremen, --now);
	                restart the runner to serve the new models. Skips an
	                agent already on the newer model: see agents remove.
	agents reset <harness>/<model>
	                Clear a broken or cooling agent (old spelling:
	                agent reset).
	plan approve <id>
	                Approve a plan waiting at the plan gate, or release
	                the tasks a rule holds in a running plan
	                (--and-stop-asking changes the rule that held it).
	plan reject <id>
	                Reject such a plan and cancel its tasks.
	budget [--repo URL] [--wakes N]
	                Show the project's foreman wake budget: today's use
	                and the reset time; --wakes sets it.
	cancel <job-id> Cancel a live job.
	recover         Rebuild a lost store from the newest snapshot and the
	                plan files; the engine must be stopped.
	hold yield|confirm
	                Kept for old hooks; does nothing, exits 0.
	licenses        Print the licence files this binary ships (LICENSE,
	                NOTICE, THIRD_PARTY_NOTICES.md) and exit.
	version         Print the brigada version and exit.
	help [command [subcommand]]
	                Print top-level or command usage and exit.

Common flags, after the command name and before its arguments:

	--state-dir DIR   State directory (default: $XDG_STATE_HOME/brigada,
	                  else ~/.local/state/brigada).
	--config PATH     Config file (default: $XDG_CONFIG_HOME/brigada/config,
	                  else ~/.config/brigada/config).

Exit codes: 0 ok, 1 error, 2 usage; wait also exits 3 when the engine
is not answering and 4 when its --timeout passed.

Use brigada <command> --help for its flags and arguments, or
brigada <command> <subcommand> --help for a subcommand.
`

// command is one subcommand: its flags, parsed against args, and its
// body. Commands print their own usage errors (exit 2) and their own
// failures (exit 1); run only draws the map.
type command struct {
	name        string
	description string
	subcommands map[string]command
	// run parses args and executes. The ctx ends on SIGINT/SIGTERM.
	run func(ctx context.Context, args []string, stdout, stderr io.Writer) int
}

var commands = map[string]command{
	"init":         {name: "init", run: runInit},
	"doctor":       {name: "doctor", run: runDoctor},
	"remove":       {name: "remove", run: runRemove},
	"instructions": {name: "instructions", run: runInstructions, subcommands: instructionsCommands},
	"attach":       {name: "attach", run: runAttach},
	"ask":          {name: "ask", run: runAsk},
	"review":       {name: "review", run: runReview},
	"engine":       {name: "engine", run: runEngine},
	"runner":       {name: "runner", run: runRunner},
	"start":        {name: "start", run: runStart},
	"pause":        {name: "pause", run: runPause},
	"resume":       {name: "resume", run: runResume},
	"config":       {name: "config", run: runConfig},
	"stop":         {name: "stop", run: runStop},
	"mcp":          {name: "mcp", run: runMCP},
	"status":       {name: "status", run: runStatus},
	"wait":         {name: "wait", run: runWait},
	"report":       {name: "report", run: runReport},
	"task":         {name: "task", run: runTask, subcommands: taskCommands},
	"project":      {name: "project", run: runProject, subcommands: projectCommands},
	"history":      {name: "history", run: runHistory},
	"stats":        {name: "stats", run: runStats},
	"retro":        {name: "retro", run: runRetro},
	"capacity":     {name: "capacity", run: runCapacity},
	"top":          {name: "top", run: runTop},
	"cancel":       {name: "cancel", run: runCancel},
	"agent":        {name: "agent", run: runAgent, subcommands: agentCommands},
	"agents":       {name: "agents", run: runAgents},
	"plan":         {name: "plan", run: runPlan, subcommands: planCommands},
	"budget":       {name: "budget", run: runBudget},
	"recover":      {name: "recover", run: runRecover},
	"diff":         {name: "diff", run: runDiff},
	"land":         {name: "land", run: runLand},
	"push":         {name: "push", run: runPush, subcommands: pushCommands},
	"release":      {name: "release", run: runRelease, subcommands: releaseCommands},
	"logs":         {name: "logs", run: runLogs},
	"licenses":     {name: "licenses", run: runLicenses},
	"version":      {name: "version", run: runVersion},
}

// run is the entry point of the brigada command. It writes to stdout and
// stderr and returns the process exit code, so it can be tested without
// spawning a process.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		// A bare brigada is the chat (§4.2 item 1): the user's way in.
		return runAttach(ctx, nil, stdout, stderr)
	}
	switch args[0] {
	case "help":
		if len(args) > 1 {
			return run(ctx, append(append([]string{}, args[1:]...), "--help"), stdout, stderr)
		}
		fmt.Fprint(stdout, topHelp(stdout))
		return 0
	case "-h", "--help", "-help":
		fmt.Fprint(stdout, topHelp(stdout))
		return 0
	}
	if runKeptHold(args) {
		return 0
	}
	if args[0] == claude.ReadScopeSubcommand {
		// The foreman session's read-scope hook (§4.1): internal
		// plumbing the session's settings invoke, not a user command,
		// so it is dispatched here, outside the command table.
		return runReadScope(ctx, args[1:], os.Stdin, stdout, stderr)
	}
	cmd, ok := commands[args[0]]
	if !ok {
		if strings.HasPrefix(args[0], "-") {
			fmt.Fprintln(stderr, "brigada: flags go after the command, for example brigada status --state-dir DIR")
			return 2
		}
		fmt.Fprintf(stderr, "brigada: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	return cmd.run(ctx, args[1:], stdout, stderr)
}

func runVersion(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("version", "brigada version", "Print the brigada version and exit; on a terminal, under the logo.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) != 0 {
		return usagef(stderr, "version takes no positional arguments")
	}
	printBanner(stdout)
	fmt.Fprintf(stdout, "brigada %s\n", version.String())
	return 0
}

func runLicenses(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("licenses", "brigada licenses", "Print the licence files this binary ships (LICENSE, NOTICE, THIRD_PARTY_NOTICES.md), each under a === name === header, and exit.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) != 0 {
		return usagef(stderr, "licenses takes no positional arguments")
	}
	for _, f := range []struct{ name, text string }{
		{"LICENSE", brigada.License},
		{"NOTICE", brigada.Notice},
		{"THIRD_PARTY_NOTICES.md", brigada.ThirdPartyNotices},
	} {
		fmt.Fprintf(stdout, "=== %s ===\n", f.name)
		fmt.Fprint(stdout, f.text)
	}
	return 0
}

// printBanner prints the logo banner and a blank line when stdout is a
// terminal. Scripts reading stdout from a pipe or a file get nothing, so
// what they parse is unchanged.
func printBanner(stdout io.Writer) {
	if caps := detectCaps(stdout); caps.TTY {
		if banner := logo.String(logo.Banner, caps); banner != "" {
			fmt.Fprint(stdout, banner+"\n")
		}
	}
}

// detectCaps is logo.Detect; tests replace it to print as a terminal would.
var detectCaps = logo.Detect

// topHelp is the top-level usage, under the one-line logo when stdout is
// a terminal.
func topHelp(stdout io.Writer) string {
	if caps := detectCaps(stdout); caps.TTY {
		if mark := logo.String(logo.OneLine, caps); mark != "" {
			return mark + "\n" + usage
		}
	}
	return usage
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// usagef prints a usage error and returns exit code 2.
func usagef(stderr io.Writer, format string, args ...any) int {
	return usageLine(stderr, fmt.Sprintf("brigada: "+format, args...))
}

// usageLine prints a usage line as given, then the hint to the command's help.
func usageLine(stderr io.Writer, line string) int {
	fmt.Fprintln(stderr, line)
	name := ""
	if w, ok := stderr.(commandErrorWriter); ok {
		name = " " + w.name
	}
	fmt.Fprintf(stderr, "Run 'brigada%s --help' for usage.\n", name)
	return 2
}

// commandErrorWriter carries the command name to usagef, including errors
// reported by shared helpers such as parseID.
type commandErrorWriter struct {
	io.Writer
	name string
}

func commandStderr(stderr io.Writer, name string) io.Writer {
	return commandErrorWriter{Writer: stderr, name: name}
}

// fail prints an error and returns exit code 1.
func fail(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "brigada: %v\n", err)
	return 1
}

// jobStatusOrder is the statuses' print order (§13's status): live
// first, then terminal.
var jobStatusOrder = []string{
	"queued", "leased", "running", "done", "failed", "cancelled", "stalled",
}

// parseID reads a job id argument.
func parseID(stderr io.Writer, what, s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		usagef(stderr, "%s must be a positive integer, got %q", what, s)
		return 0, false
	}
	return id, true
}
