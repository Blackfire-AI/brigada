package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/history/tableview"
	"github.com/Blackfire-AI/brigada/internal/logo"
	"github.com/Blackfire-AI/brigada/internal/term"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// Tests can exercise the real authenticated API handler without a listener.
var connectClient = connect

// runStatus is the client's status (§13, §10): the engine — which
// process, up how long, its version — the jobs by status, then the plans
// with their tasks and the "needs you" queue, plain text, one line each,
// the sections rendered by api.StatusSections like the foreman's MCP tool.
// When the engine or a connected runner is another build than this command
// (or reports no version), one extra line after the first names the
// versions and the way to run this build.
// The plans list keeps the newest finished plans only; --all lists
// every finished plan, the MCP tool's all=true.
func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("status",
		"brigada status [--line] [--all] [--plan ID] [--json] [--reports-since ID] [--no-start]",
		"Show the engine, jobs, plans and what needs your attention.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	line := fs.Bool("line", false, "print one short line for a terminal status bar; never starts the engine")
	all := fs.Bool("all", false, "list every finished plan, not only the three most recent")
	plan := fs.Int64("plan", 0, "show one plan's compact summary only: task counts, blockers, land head, spend, remaining shape and recent transitions")
	asJSON := fs.Bool("json", false, "print the status as JSON, plan-scoped with --plan, instead of text")
	reportsSince := fs.Int64("reports-since", -1, "with --json, add the whole foreman reports whose event id is above ID as reports, oldest first (0: from the first)")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "status takes no arguments, got %q", extra)
	}
	if *plan < 0 {
		return usagef(stderr, "--plan must be a non-negative id")
	}
	if *line && (*plan != 0 || *asJSON) {
		return usagef(stderr, "--line cannot be combined with --plan or --json")
	}
	if *plan != 0 && *all {
		return usagef(stderr, "--plan cannot be combined with --all")
	}
	if *reportsSince >= 0 && (!*asJSON || *plan != 0) {
		return usagef(stderr, "--reports-since needs --json and cannot be combined with --plan or --line")
	}
	if *reportsSince < -1 {
		return usagef(stderr, "--reports-since must be a non-negative id")
	}
	if *line {
		return statusLine(ctx, common, stdout)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connectClient(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	var st api.Status
	var err error
	switch {
	case *reportsSince >= 0:
		st, err = client.StatusSince(ctx, *all, *reportsSince)
	case *plan != 0:
		st, err = client.StatusPlan(ctx, *plan)
	case *all:
		st, err = client.StatusAll(ctx, false)
	default:
		st, err = client.Status(ctx)
	}
	if err != nil {
		return fail(stderr, err)
	}
	if *asJSON {
		out, err := json.MarshalIndent(st, "", "  ")
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	if *plan != 0 {
		fmt.Fprintln(stdout, api.PlanStatusSections(st, time.Now()))
		return 0
	}
	uptime := "0s"
	if started := parseStartedAt(st.StartedAt); !started.IsZero() {
		uptime = formatUptime(time.Since(started))
	}
	fmt.Fprintf(stdout, "engine pid %d up %s %s\n", st.Pid, uptime, api.EngineVersionNote(st))
	if line := api.AnotherBuildLine(st.EngineVersion, version.String(), st.RunnerVersions...); line != "" {
		fmt.Fprintln(stdout, line)
	}
	counts := make([]string, 0, len(jobStatusOrder))
	for _, s := range jobStatusOrder {
		counts = append(counts, fmt.Sprintf("%s %d", s, st.Jobs[s]))
	}
	fmt.Fprintf(stdout, "jobs: %s\n", strings.Join(counts, " "))
	fmt.Fprintln(stdout, api.StatusSections(st))
	if hint := agentsHint(ctx, rt, true); hint != "" {
		fmt.Fprintln(stdout, hint)
	}
	reportProjectConfigStatus(ctx, client, stdout)
	return 0
}

// statusLine is `brigada status --line` (§10): the status as one short
// line, for a terminal status bar that runs it every few seconds — the
// attached foreman's, above all. A status bar must never start an
// engine nor print an error page, so it never starts one, and anything
// that keeps it from reading the status becomes a one-line answer on
// stdout with exit 0: the bar shows it, and the next tick tries again.
// Every line starts with the one-line logo.
func statusLine(ctx context.Context, common *commonFlags, stdout io.Writer) int {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	say := func(line string) int {
		fmt.Fprintln(stdout, withLogo(stdout, line))
		return 0
	}
	rt, code := resolveRuntime(common, io.Discard)
	if code != 0 {
		return say("brigada: no state directory")
	}
	client, code := connect(ctx, rt, "client", true, io.Discard)
	if code != 0 {
		return say("brigada: engine not running")
	}
	st, err := client.Status(ctx)
	if err != nil {
		return say("brigada: status unavailable")
	}
	return say(api.StatusLine(st, time.Now()))
}

// withLogo turns the leading "brigada" of a status line into the one-line
// logo, "▙ brigada", when the locale can print it. A status bar reads the
// line from a pipe, so the ▙ is never colored.
func withLogo(stdout io.Writer, line string) string {
	caps := logo.Caps{UTF8: detectCaps(stdout).UTF8}
	mark := strings.TrimSuffix(logo.String(logo.OneLine, caps), "\n")
	rest, ok := strings.CutPrefix(line, "brigada")
	if mark == "" || !ok {
		return line
	}
	return mark + rest
}

// runTask is the task command's dispatch: `task submit`, the debugging
// path that submits a task without the foreman (§12.1), and `task
// retire`, the user's settle of tasks that will not land (§6.2).
func runTask(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return dispatch(ctx, args, stdout, stderr, "task", "usage: brigada task submit --repo URL --spec FILE|- [--base REF] [--check CMD] [--title TITLE] [--harness HARNESS] | brigada task restart [--note TEXT] [--continue-stopped] <task-id> | brigada task retire --reason TEXT <task-id>...", "submit, restart or retire", taskCommands)
}

// taskRestarter is what task restart asks of the API client; tests stub it.
type taskRestarter interface {
	RestartTask(ctx context.Context, task int64, note string, stopRunning, continueStopped bool, idemKey string) (api.TaskRestartResult, error)
}

// runTaskRestart is `brigada task restart [--note TEXT]
// [--continue-stopped] [--no-start] <task-id>` (§5.6): the foreman's
// task_restart for the user — a fresh attempt for a task parked at
// needs_foreman, the note handed to the worker verbatim. With
// --continue-stopped the attempt starts from the pushed branch of the
// time-capped or stalled run, or the check that could not run, that parked
// the task instead of the base; the engine refuses any other park. Task ids and flags
// may interleave, as retire's do.
func runTaskRestart(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("task restart",
		"brigada task restart [--note TEXT] [--continue-stopped] [--no-start] <task-id>",
		"Restart a parked task as a fresh attempt, optionally from the pushed branch of the run that parked it.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	note := fs.String("note", "", "the note for the fresh attempt, handed to the worker verbatim; empty = none")
	cont := fs.Bool("continue-stopped", false, "continue from the pushed branch of the time_capped or stalled run, or of the run whose check could not run, instead of the base; refused for any other park")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	var rest []string
	remaining := args
	for {
		if code, stop := common.parse(stdout, stderr, remaining); stop {
			return code
		}
		left := fs.Args()
		if len(left) == 0 {
			break
		}
		rest = append(rest, left[0])
		remaining = left[1:]
	}
	if len(rest) != 1 {
		return usagef(stderr, "usage: brigada task restart [--note TEXT] [--continue-stopped] <task-id>")
	}
	id, ok := parseID(stderr, "task id", rest[0])
	if !ok {
		return 2
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	return printTaskRestart(ctx, client, id, *note, *cont, stdout, stderr)
}

// printTaskRestart restarts through the client and says what it did, in
// the words the MCP task_restart tool uses.
func printTaskRestart(ctx context.Context, client taskRestarter, id int64, note string, cont bool, stdout, stderr io.Writer) int {
	res, err := client.RestartTask(ctx, id, note, false, cont, "")
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "task %d restarted: work job %d %s\n", id, res.JobID, res.Answer)
	return 0
}

// taskRetirer is what task retire asks of the API client; tests stub it.
type taskRetirer interface {
	RetireTasks(ctx context.Context, tasks []int64, reason, idemKey string) (engine.RetireResult, error)
}

// runTaskRetire is `brigada task retire --reason TEXT [--no-start]
// <task-id>...` (§6.2): the user settles tasks that will not land —
// their live jobs stop, their land holds drop, their branches stay
// untouched, and they never land by any path — with the reason recorded
// verbatim. Their plans close once nothing else holds them open. Task
// ids and flags may interleave, as `land`'s do.
func runTaskRetire(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("task retire",
		"brigada task retire --reason TEXT [--no-start] <task-id>...",
		"Retire tasks that will not land; their branches stay, and a plan closes once nothing else holds it open.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	reason := fs.String("reason", "", "why the tasks are retired, recorded verbatim with each")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	// Task ids and flags may interleave; the flag package stops at the
	// first positional, so parse again after each one.
	var rest []string
	remaining := args
	for {
		if code, stop := common.parse(stdout, stderr, remaining); stop {
			return code
		}
		left := fs.Args()
		if len(left) == 0 {
			break
		}
		rest = append(rest, left[0])
		remaining = left[1:]
	}
	if strings.TrimSpace(*reason) == "" {
		return usagef(stderr, "task retire needs --reason TEXT")
	}
	if len(rest) == 0 {
		return usagef(stderr, "usage: brigada task retire --reason TEXT <task-id>...")
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, s := range rest {
		id, ok := parseID(stderr, "task id", s)
		if !ok {
			return 2
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	return printTaskRetire(ctx, client, ids, *reason, stdout, stderr)
}

// printTaskRetire retires through the client and says what it did: each
// retired task, and the state each touched plan reached.
func printTaskRetire(ctx context.Context, client taskRetirer, ids []int64, reason string, stdout, stderr io.Writer) int {
	res, err := client.RetireTasks(ctx, ids, reason, "")
	if err != nil {
		return fail(stderr, err)
	}
	for _, id := range res.Retired {
		fmt.Fprintf(stdout, "task %d retired: %s\n", id, reason)
	}
	for _, p := range res.Plans {
		fmt.Fprintf(stdout, "plan %d is %s\n", p.PlanID, p.State)
	}
	return 0
}

// runTaskSubmit is the debug submit (§12.1): one task created whole —
// repo, base ref, spec, check — with its first work job queued, the
// worker prompt composed by the engine from the versioned template plus
// the spec verbatim (§1.4, §5.3).
func runTaskSubmit(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("task submit",
		"brigada task submit --repo URL --spec FILE|- [--base REF] [--check CMD] [--title TITLE] [--harness HARNESS] [--tool-grant PATTERN]... [--no-start]",
		"Submit one task directly, without the foreman.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var (
		repo    string
		base    string
		spec    string
		check   string
		title   string
		harness string
		grants  []string
		noStart bool
	)
	fs.StringVar(&repo, "repo", "", "the repository URL the task works in")
	fs.StringVar(&base, "base", "main", "the ref the worktree starts from")
	fs.StringVar(&spec, "spec", "", "the task spec file, passed to the worker verbatim; - reads stdin")
	fs.StringVar(&check, "check", "", "the check command the runner runs after the worker reports done; empty = none")
	fs.StringVar(&title, "title", "", "the task's title; default is the spec's first line")
	fs.StringVar(&harness, "harness", "", "the harness that must run the job (default: any)")
	fs.Func("tool-grant", "a Claude Code permission pattern the worker is granted, from the allowlist (PATTERN, e.g. 'Bash(git merge --no-commit:*)'); repeatable", func(v string) error {
		if v == "" {
			return errors.New("needs a pattern")
		}
		grants = append(grants, v)
		return nil
	})
	fs.BoolVar(&noStart, "no-start", false, "do not start the engine on demand; fail when none is running")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "task submit takes no positional arguments, got %q", extra)
	}
	if repo == "" {
		return usagef(stderr, "task submit needs --repo URL")
	}
	if spec == "" {
		return usagef(stderr, "task submit needs --spec FILE (or - for stdin)")
	}
	specBody, err := readSpec(spec)
	if err != nil {
		return fail(stderr, err)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "admin", noStart, stderr)
	if code != 0 {
		return code
	}
	res, err := client.SubmitTask(ctx, api.TaskSubmit{
		RepoURL:    repo,
		BaseRef:    base,
		Title:      title,
		Spec:       specBody,
		CheckCmd:   check,
		Harness:    harness,
		ToolGrants: grants,
	})
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "task %d job %d: %s (run %d)\n", res.TaskID, res.JobID, res.Answer, res.Run)
	return 0
}

// readSpec reads the task spec: a file, or stdin when the path is -.
func readSpec(path string) (string, error) {
	if path == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("read the spec from stdin: %w", err)
		}
		return string(data), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the spec %s: %w", path, err)
	}
	return string(data), nil
}

// runHistory is the §9 timeline as plain text, every page followed to the
// end. Bare, it is a table of the allowlisted events, oldest first: the last
// 50 rows once the final page is read, or every row as its page arrives with
// --all; it reads the status once for the titles. --task and --job print
// every item of that timeline in words, and --raw the raw items.
func runHistory(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("history",
		"brigada history [--plan ID] [--task ID] [--job ID] [--limit N] [--all] [--raw] [--no-start]",
		"Show the timeline in plain words, optionally filtered by plan, task or job.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var (
		plan    int64
		task    int64
		job     int64
		limit   int
		all     bool
		raw     bool
		noStart bool
	)
	fs.Int64Var(&plan, "plan", 0, "show one plan's timeline: its own events and its tasks' and jobs'")
	fs.Int64Var(&task, "task", 0, "show one task's timeline, every item")
	fs.Int64Var(&job, "job", 0, "show one job's timeline, every item")
	fs.IntVar(&limit, "limit", 100, "page size, 1..500; every page is fetched, so it does not count printed items")
	fs.BoolVar(&all, "all", false, "print every row of the bare view instead of the last 50")
	fs.BoolVar(&raw, "raw", false, "print internal event names, UTC stamps and raw payloads")
	fs.BoolVar(&noStart, "no-start", false, "do not start the engine on demand; fail when none is running")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "history takes no positional arguments, got %q", extra)
	}
	if plan < 0 || task < 0 || job < 0 {
		return usagef(stderr, "--plan, --task and --job must be non-negative ids")
	}
	if limit < 1 || limit > 500 {
		return usagef(stderr, "--limit must be between 1 and 500")
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connectClient(ctx, rt, "client", noStart, stderr)
	if code != 0 {
		return code
	}
	bare := !raw && task == 0 && job == 0
	var (
		titles history.Titles
		widths history.TableWidths
		style  term.Style
		rows   []history.TableRow
	)
	loc := time.Now().Location()
	if bare {
		st, err := client.StatusAll(ctx, false)
		if err != nil {
			return fail(stderr, err)
		}
		titles = history.Titles{Plans: map[int64]string{}, Tasks: map[int64]string{}}
		for _, p := range st.Plans {
			titles.Plans[p.ID] = p.Title
			for _, t := range p.Tasks {
				titles.Tasks[t.ID] = t.Title
			}
		}
		widths = tableview.StatusWidths(titles)
		style = term.New(detectCaps(stdout))
	}
	since := ""
	for {
		page, err := client.History(ctx, api.HistoryQuery{PlanID: plan, TaskID: task, JobID: job, Since: since, Limit: limit})
		if err != nil {
			return fail(stderr, err)
		}
		switch {
		case raw:
			err = history.Render(stdout, page.Items)
		case !bare:
			err = history.RenderReadable(stdout, page.Items, loc)
		default:
			var pageRows []history.TableRow
			for _, it := range page.Items {
				if row, ok := history.EventRow(it, loc, titles); ok {
					pageRows = append(pageRows, row)
				}
			}
			if all {
				err = tableview.WriteTable(stdout, pageRows, widths, style)
				break
			}
			rows = append(rows, pageRows...)
			if len(rows) > history.TableRows {
				rows = append(rows[:0], rows[len(rows)-history.TableRows:]...)
			}
		}
		if err != nil {
			return fail(stderr, err)
		}
		if page.NextCursor == "" {
			break
		}
		since = page.NextCursor
	}
	if bare && !all {
		if err := tableview.WriteTable(stdout, rows, tableview.FitWidths(rows), style); err != nil {
			return fail(stderr, err)
		}
	}
	return 0
}

// runCancel stops a live job (§12.1).
func runCancel(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("cancel",
		"brigada cancel [--no-start] <job-id>",
		"Cancel a live job.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return usagef(stderr, "usage: brigada cancel <job-id>")
	}
	id, ok := parseID(stderr, "job id", rest[0])
	if !ok {
		return 2
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	ans, err := client.CancelJob(ctx, id)
	if err != nil {
		return fail(stderr, err)
	}
	switch ans {
	case engine.AnsOK:
		fmt.Fprintf(stdout, "job %d: cancelled\n", id)
		return 0
	case engine.AnsAlready:
		fmt.Fprintf(stdout, "job %d: already cancelled\n", id)
		return 0
	case engine.AnsGone:
		fmt.Fprintf(stderr, "brigada: job %d: no such job\n", id)
		return 1
	default:
		fmt.Fprintf(stdout, "job %d: %s\n", id, ans)
		return 0
	}
}
