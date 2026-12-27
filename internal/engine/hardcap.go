package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// capParts is what a work or fix job's hard cap is made of (§5.6), in
// seconds, as jobs.hard_cap_parts keeps it: durations only, and no total,
// which is always their sum.
type capParts struct {
	// Worker is the runner's cap on the worker and Margin what the hard
	// cap keeps over it. A config that names no worker cap has only the
	// two together, in WorkerAndMargin.
	Worker          int64 `json:"worker,omitempty"`
	Margin          int64 `json:"margin,omitempty"`
	WorkerAndMargin int64 `json:"worker_and_margin,omitempty"`
	// Setup is the limit of one setup run and SetupRuns how many the
	// runner makes: one before the worker, and one more before a check.
	Setup     int64 `json:"setup,omitempty"`
	SetupRuns int64 `json:"setup_runs,omitempty"`
	// Check is the limit of one run of the check and CheckRuns how many
	// the runner makes at most, with CheckWaits between them for a check
	// that could not run (§5.5). Parts an older engine stored name neither:
	// one run and no waits.
	Check      int64 `json:"check,omitempty"`
	CheckRuns  int64 `json:"check_runs,omitempty"`
	CheckWaits int64 `json:"check_waits,omitempty"`
}

// total is the cap the parts add up to.
func (p capParts) total() time.Duration {
	return secondsOf(p.Worker + p.Margin + p.WorkerAndMargin + p.Setup*p.SetupRuns + p.Check*max(p.CheckRuns, 1) + p.CheckWaits)
}

// text names the parts for capError; a part the lease did not carry is
// left out.
func (p capParts) text() string {
	var out []string
	add := func(name string, seconds int64) {
		if seconds > 0 {
			out = append(out, name+" "+capText(secondsOf(seconds)))
		}
	}
	add("worker", p.Worker)
	add("worker and margin", p.WorkerAndMargin)
	switch {
	case p.SetupRuns > 1:
		add(fmt.Sprintf("setup %d x", p.SetupRuns), p.Setup)
	case p.SetupRuns == 1:
		add("setup", p.Setup)
	}
	if p.CheckRuns > 1 {
		add(fmt.Sprintf("check %d x", p.CheckRuns), p.Check)
	} else {
		add("check", p.Check)
	}
	add("check waits", p.CheckWaits)
	add("margin", p.Margin)
	return strings.Join(out, ", ")
}

func secondsOf(n int64) time.Duration { return time.Duration(n) * time.Second }

// wholeSeconds is d in seconds, rounded up so a stored cap is never under
// the one it was made from.
func wholeSeconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}

// carriesCapParts reports whether a kind's hard cap is made of parts: the
// kinds whose job runs the setup and the check beside its worker.
func carriesCapParts(kind Kind) bool { return kind == KindWork || kind == KindFix }

// workerCapParts splits a kind's hard cap into the runner's cap on the
// worker, timeCap, and the margin over it; as one part when the config
// names no worker cap the hard cap could hold.
func workerCapParts(limit, timeCap time.Duration) capParts {
	if timeCap <= 0 || timeCap > limit {
		return capParts{WorkerAndMargin: wholeSeconds(limit)}
	}
	return capParts{Worker: wholeSeconds(timeCap), Margin: wholeSeconds(limit - timeCap)}
}

// leaseCapParts is the jobs.hard_cap_parts value of a work or fix job's
// lease (§5.6), from the values its grant hands the runner: the kind's hard
// cap, plus the check's limit for each run the runner may make of it and
// the waits between them (§5.5) when there is a check, plus the setup's for
// each run the runner makes of it — before the worker, and again before
// the check when there is one. A setup with a blank command is none, as the
// runner reads it. nil, the column's NULL, when the lease carries neither:
// the job keeps its kind's cap.
func (e *Engine) leaseCapParts(kind Kind, timeCap time.Duration, setup *SetupSpec, checkCmd string, checkTimeoutMinutes int) (any, error) {
	limit, ok := e.hardCap(kind)
	if !ok || limit <= 0 {
		return nil, nil
	}
	hasSetup := setup != nil && strings.TrimSpace(setup.Command) != ""
	if !hasSetup && checkCmd == "" {
		return nil, nil
	}
	p := workerCapParts(limit, timeCap)
	if hasSetup {
		p.Setup, p.SetupRuns = int64(setup.TimeoutMinutes)*60, 1
	}
	if checkCmd != "" {
		p.Check, p.CheckRuns = int64(checkTimeoutMinutes)*60, checkRunsMax
		p.CheckWaits = wholeSeconds(checkWaitsTotal())
		if hasSetup {
			p.SetupRuns = 2
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode the hard cap's parts: %w", err)
	}
	return string(b), nil
}

// jobCap is the hard cap of one job and, for a work or fix job, the parts
// its error names.
type jobCap struct {
	limit time.Duration
	parts capParts
}

// jobHardCap is the hard cap of a job (§5.6), from its kind and its stored
// hard_cap_parts (empty for NULL): the one answer every place that applies the
// cap reads — the heartbeat, the sweep and the two checks of whether a
// sweep is due. A work or fix job's is the sum of the parts its lease
// stored; with none stored, or a value that does not parse, it is the
// kind's, as every other kind's is, so a job never loses its cap. ok is
// false for a job with no cap.
func (e *Engine) jobHardCap(kind Kind, stored string) (c jobCap, ok bool) {
	if carriesCapParts(kind) && stored != "" {
		var p capParts
		if json.Unmarshal([]byte(stored), &p) == nil && p.total() > 0 {
			return jobCap{limit: p.total(), parts: p}, true
		}
	}
	limit, ok := e.hardCap(kind)
	if !ok || limit <= 0 {
		return jobCap{}, false
	}
	c = jobCap{limit: limit}
	if carriesCapParts(kind) {
		c.parts = workerCapParts(limit, e.classCap(kind))
	}
	return c, true
}

// capError is the failure a hard cap writes, naming the cap, and for a work
// or fix job what it is made of (§5.6).
func capError(kind Kind, c jobCap) string {
	if carriesCapParts(kind) {
		return fmt.Sprintf("hard cap exceeded: this %s job was capped at %s (%s)", kind, capText(c.limit), c.parts.text())
	}
	return fmt.Sprintf("hard cap exceeded: %s jobs are capped at %s", kind, capText(c.limit))
}

// pastHardCap reports whether a lease that began at lastLeased, a stored
// timestamp, has run its whole cap, as the sweep compares it.
func pastHardCap(lastLeased string, limit time.Duration, now time.Time) bool {
	return lastLeased <= fmtTime(now.Add(-limit))
}

// cappedJob is a live job past its hard cap.
type cappedJob struct {
	id            int64
	project, task int64
	last          string // when the capped lease began
	cap           jobCap
}

// hardCappedTx reads the live jobs of a kind past their hard cap, each
// measured from its current lease. The caps differ from job to job, so they
// are compared here and not in the query; few jobs are live at once.
func (e *Engine) hardCappedTx(tx *sql.Tx, kind Kind, now time.Time) ([]cappedJob, error) {
	rows, err := tx.Query(`SELECT id, COALESCE(project_id, 0), COALESCE(task_id, 0), last_leased, COALESCE(hard_cap_parts, '')
		FROM jobs
		WHERE status IN ('queued', 'leased', 'running') AND kind = ? AND last_leased IS NOT NULL`, string(kind))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cappedJob
	for rows.Next() {
		var x cappedJob
		var stored string
		if err := rows.Scan(&x.id, &x.project, &x.task, &x.last, &stored); err != nil {
			return nil, err
		}
		var ok bool
		if x.cap, ok = e.jobHardCap(kind, stored); ok && pastHardCap(x.last, x.cap.limit, now) {
			out = append(out, x)
		}
	}
	return out, rows.Err()
}
