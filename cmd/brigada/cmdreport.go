package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
)

// reportReader is what the report command asks of the API client; tests
// stub it.
type reportReader interface {
	Status(ctx context.Context) (api.Status, error)
	StatusSince(ctx context.Context, all bool, since int64) (api.Status, error)
	History(ctx context.Context, q api.HistoryQuery) (history.Page, error)
}

// runReport is `brigada report [--job N | --latest] [--json]` (§10): one
// foreman report whole, as its foreman_report event keeps it, where the
// status block shows only its first lines. --latest, the default, is the
// newest report of every project the caller reads; --job names the
// foreman turn whose report to print. It only reads.
func runReport(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("report",
		"brigada report [--job ID | --latest] [--json] [--no-start]",
		"Print a foreman report whole: the newest one, or the one job ID's turn ended with.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	job := fs.Int64("job", 0, "the foreman turn whose report to print, as brigada wait and brigada status name it")
	latest := fs.Bool("latest", false, "print the newest report (the default)")
	asJSON := fs.Bool("json", false, "print the report as JSON: project_id, job_id, event_id, created_at and the whole text")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "report takes no arguments, got %q", extra)
	}
	if *job < 0 {
		return usagef(stderr, "--job must be a positive id")
	}
	if *job != 0 && *latest {
		return usagef(stderr, "--job cannot be combined with --latest")
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connectClient(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	rep, err := readReport(ctx, client, *job)
	if err != nil {
		return fail(stderr, err)
	}
	if *asJSON {
		out, err := json.Marshal(rep)
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	fmt.Fprintf(stdout, "foreman report: job %d, project #%d, %s\n", rep.JobID, rep.ProjectID, rep.CreatedAt)
	fmt.Fprintln(stdout, strings.TrimRight(rep.Text, "\n"))
	return 0
}

// errNoReport says no foreman turn has reported yet.
var errNoReport = errors.New("no foreman report yet")

// readReport finds one whole report: job's, or the newest when job is 0.
func readReport(ctx context.Context, r reportReader, job int64) (engine.StatusReport, error) {
	if job == 0 {
		st, err := r.Status(ctx)
		if err != nil {
			return engine.StatusReport{}, err
		}
		if st.Report == nil {
			return engine.StatusReport{}, errNoReport
		}
		if st.Report.EventID == 0 {
			// An engine older than the event id: its job's history
			// holds the whole report.
			job = st.Report.JobID
		} else {
			want := st.Report.EventID
			st, err = r.StatusSince(ctx, false, want-1)
			if err != nil {
				return engine.StatusReport{}, err
			}
			for _, rep := range st.Reports {
				if rep.EventID == want {
					return rep, nil
				}
			}
			return engine.StatusReport{}, errNoReport
		}
	}
	return reportOfJob(ctx, r, job)
}

// reportOfJob reads job's timeline for its foreman_report event.
func reportOfJob(ctx context.Context, r reportReader, job int64) (engine.StatusReport, error) {
	q := api.HistoryQuery{JobID: job, Limit: 500}
	for {
		page, err := r.History(ctx, q)
		if err != nil {
			return engine.StatusReport{}, err
		}
		for _, it := range page.Items {
			if it.Type != "event" || it.Kind != "foreman_report" {
				continue
			}
			var p struct {
				Report string `json:"report"`
			}
			if err := json.Unmarshal(it.Payload, &p); err != nil {
				return engine.StatusReport{}, fmt.Errorf("read job %d's report: %w", job, err)
			}
			return engine.StatusReport{ProjectID: it.ProjectID, JobID: job, EventID: it.ID, CreatedAt: it.CreatedAt, Text: p.Report}, nil
		}
		if page.NextCursor == "" {
			return engine.StatusReport{}, fmt.Errorf("job %d has no foreman report: it is not a foreman turn, or the turn has not ended", job)
		}
		q.Since = page.NextCursor
	}
}
