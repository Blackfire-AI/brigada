package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// runRetro is `brigada retro [<task-id>]` (§14.5): a project's retro
// offers, newest first, with how each ended, or one retro whole. It only
// reads.
func runRetro(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("retro",
		"brigada retro [--repo URL] [--json] [--no-start] [<task-id>]",
		"Show a project’s retro offers and how each ended, or one retro whole (experimental).")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	repo := fs.String("repo", "", "the project's repo URL; empty takes the working directory's origin; not with a task id")
	asJSON := fs.Bool("json", false, "print the offers, or the one retro, as JSON")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	// Flags may stand on either side of the task id.
	var ids []string
	for rest := args; ; {
		if code, stop := common.parse(stdout, stderr, rest); stop {
			return code
		}
		if rest = fs.Args(); len(rest) == 0 {
			break
		}
		ids, rest = append(ids, rest[0]), rest[1:]
	}
	if len(ids) > 1 {
		return usagef(stderr, "retro takes at most one task id, got %q", ids)
	}
	var task int64
	if len(ids) == 1 {
		var ok bool
		if task, ok = parseID(stderr, "task id", ids[0]); !ok {
			return 2
		}
		repoSet := false
		fs.Visit(func(f *flag.Flag) { repoSet = repoSet || f.Name == "repo" })
		if repoSet {
			return usagef(stderr, "--repo cannot be combined with a task id: the task names its project")
		}
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connectClient(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	var (
		view any
		text func(io.Writer)
	)
	if task != 0 {
		d, err := client.Retro(ctx, task)
		if err != nil {
			return fail(stderr, err)
		}
		view, text = d, func(w io.Writer) { renderRetro(w, d) }
	} else {
		url, err := askRepo(*repo)
		if err != nil {
			return fail(stderr, err)
		}
		list, err := client.Retros(ctx, url)
		if err != nil {
			return fail(stderr, err)
		}
		view, text = list, func(w io.Writer) { renderRetroList(w, list) }
	}
	if *asJSON {
		out, err := json.Marshal(view)
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	text(stdout)
	return 0
}

// renderRetroList prints a project's offers, newest first.
func renderRetroList(w io.Writer, l engine.RetroList) {
	if len(l.Offers) == 0 {
		fmt.Fprintf(w, "no retro offers: %s (project #%d)\n", retroLine(l.RepoURL), l.ProjectID)
		return
	}
	fmt.Fprintf(w, "retro offers: %s (project #%d)\n", retroLine(l.RepoURL), l.ProjectID)
	for _, o := range l.Offers {
		ended := o.Outcome
		switch o.Outcome {
		case engine.RetroOfferLapsed:
			ended += " " + o.LapsedAt
		case engine.RetroOfferDeclined:
			ended += " " + o.DeclinedAt + ": " + retroLine(o.Reason)
		case engine.RetroOfferBound:
			ended = fmt.Sprintf("retro task #%d %s", o.RetroTask, o.TaskState)
		}
		fmt.Fprintf(w, "\noffered %s — %s\n", o.OfferedAt, ended)
		renderRetroTasks(w, o.Tasks)
		if o.Outcome == engine.RetroOfferBound {
			renderRetroOutsideCount(w, o.Outside)
		}
		renderRetroApplied(w, o.Applied)
	}
}

// renderRetro prints one retro whole.
func renderRetro(w io.Writer, d engine.RetroDetail) {
	fmt.Fprintf(w, "retro task #%d %s (project #%d): %s\n", d.TaskID, d.TaskState, d.ProjectID, retroLine(d.Title))
	if d.OfferedAt != "" {
		fmt.Fprintf(w, "\noffered %s\n", d.OfferedAt)
		renderRetroTasks(w, d.Tasks)
	}
	retroBlock(w, "spec", d.Spec)
	if d.Commit != "" {
		fmt.Fprintf(w, "\ncommit: %s\n", retroLine(d.Commit))
	}
	retroBlock(w, "commit message", d.CommitMessage)
	for _, r := range d.Reviews {
		retroBlock(w, fmt.Sprintf("review job %d, %s", r.JobID, retroLine(r.Verdict)), r.Findings)
	}
	renderRetroOutside(w, d.Outside)
	if d.Applied == nil {
		fmt.Fprintln(w, "\nnot applied")
		return
	}
	fmt.Fprintln(w)
	renderRetroApplied(w, d.Applied)
}

// renderRetroOutsideCount prints a retro's count of outside findings.
func renderRetroOutsideCount(w io.Writer, o *engine.RetroViewOutside) {
	count, mark := 0, ""
	if o != nil {
		count = len(o.Findings)
		if o.NotReviewed {
			mark = " (not reviewed)"
		}
	}
	fmt.Fprintf(w, "  outside findings: %d%s\n", count, mark)
}

// renderRetroOutside prints a retro's outside findings with the tasks
// each names. Nil prints nothing.
func renderRetroOutside(w io.Writer, o *engine.RetroViewOutside) {
	if o == nil {
		return
	}
	mark := ""
	if o.NotReviewed {
		mark = " (not reviewed)"
	}
	fmt.Fprintf(w, "\noutside findings%s:\n", mark)
	for _, f := range o.Findings {
		ids := make([]string, len(f.Tasks))
		for i, id := range f.Tasks {
			ids[i] = fmt.Sprintf("#%d", id)
		}
		fmt.Fprintf(w, "  about %s; tasks %s: %s\n", retroLine(f.About), strings.Join(ids, ", "), retroLine(f.Text))
	}
	if o.Dropped > 0 {
		fmt.Fprintf(w, "  dropped by the engine: %d\n", o.Dropped)
	}
}

// renderRetroTasks prints an offer's tasks with their flags.
func renderRetroTasks(w io.Writer, tasks []engine.StatusRetroOfferTask) {
	for _, t := range tasks {
		skills := ""
		if len(t.Skills) > 0 {
			skills = " skills:" + retroLine(strings.Join(t.Skills, ","))
		}
		fmt.Fprintf(w, "  task #%d %s%s flags:%s\n", t.ID, retroLine(t.Title), skills, retroLine(strings.Join(t.Flags, ",")))
	}
}

// renderRetroApplied prints an application: its commit and, per text,
// the state and both sides of the comparison. Nil prints nothing.
func renderRetroApplied(w io.Writer, a *engine.RetroViewApplied) {
	if a == nil {
		return
	}
	fmt.Fprintf(w, "  applied %s\n", retroLine(a.Commit))
	if len(a.Texts) == 0 {
		fmt.Fprintln(w, "    changed no text")
	}
	for _, t := range a.Texts {
		fmt.Fprintf(w, "    %s: %s\n", retroLine(t.Text), retroLine(t.State))
		with := prompt.RetroWindowText(t.With.RetroWindow)
		if t.Uncertain {
			with += prompt.RetroUncertain
		}
		fmt.Fprintf(w, "      with it: %s\n", with)
		before := prompt.RetroWindowText(t.Before.RetroWindow)
		if t.Before.None {
			before = "no tasks: the retro added the text"
		}
		fmt.Fprintf(w, "      before it: %s\n", before)
	}
}

// retroBlock prints a headed, indented block of record text; an empty
// one prints nothing.
func retroBlock(w io.Writer, head, text string) {
	text = strings.TrimRight(retroPrintable(text), "\n")
	if text == "" {
		return
	}
	fmt.Fprintf(w, "\n%s:\n", head)
	for _, l := range strings.Split(text, "\n") {
		if l == "" {
			fmt.Fprintln(w)
			continue
		}
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// retroLine folds record text onto one line, printable.
func retroLine(s string) string {
	return strings.Join(strings.Fields(retroPrintable(s)), " ")
}

// retroPrintable drops the control characters of record text, which
// agents wrote, so none reaches the terminal; newlines and tabs stay.
func retroPrintable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
