package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// resumableForemenSQL lists the projects whose foreman has something to
// resume: not archived, with pending inbox rows and no live foreman
// turn. Its arguments are the pending state, then a project id twice, 0
// for every project.
const resumableForemenSQL = `SELECT p.id FROM projects p
	WHERE p.archived_at IS NULL
	AND EXISTS (SELECT 1 FROM foreman_inbox i WHERE i.project_id = p.id AND i.state = ?)
	AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.key = 'foreman:' || p.id
		AND j.status IN ('queued', 'leased', 'running'))
	AND (? = 0 OR p.id = ?)
	ORDER BY p.id`

// resumeForemen is the foreman's resume round (§4.3, §4.4): it evaluates
// the wake of each project whose events waited behind a usage limit or a
// spent wake budget that has ended by time (foremanHoldEndedTx), so they
// reach a turn with no other event. Each project has a transaction of
// its own, which checks the project again before it wakes. The round
// lifts no hold: a pause, an attached chat, a missing foreman, a stall,
// an outage, a new limit or a spent budget is the evaluation's to find,
// as at any wake. Pending events alone never select a project, for an
// evaluation may start a turn after a spent outage window, and one per
// sweep would never stop. A project that fails logs a line and holds up
// no other.
func (e *Engine) resumeForemen(ctx context.Context) {
	var projects []int64
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		projects, err = resumableForemenTx(tx, 0, e.cfg.Now())
		return err
	})
	if err != nil {
		e.cfg.Warnf("foreman resume: read the projects whose hold has ended: %v", err)
		return
	}
	for _, id := range projects {
		err := retryBusyTx(ctx, writeDeadline, func(ctx context.Context) error {
			return e.store.Update(ctx, func(tx *sql.Tx) error {
				now := e.cfg.Now()
				still, err := resumableForemenTx(tx, id, now)
				if err != nil || len(still) == 0 {
					return err
				}
				return e.wakeForemanTx(tx, id, now)
			})
		})
		if err != nil {
			e.cfg.Warnf("foreman resume: wake the foreman of project %d: %v", id, err)
		}
	}
}

// resumableForemenTx lists the projects the resume round covers at now:
// those of resumableForemenSQL whose hold has ended. project narrows it
// to one, 0 reads them all.
func resumableForemenTx(tx *sql.Tx, project int64, now time.Time) ([]int64, error) {
	rows, err := tx.Query(resumableForemenSQL, inboxPending, project, project)
	if err != nil {
		return nil, fmt.Errorf("list the projects with waiting events: %w", err)
	}
	defer rows.Close()
	var waiting []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list the projects with waiting events: %w", err)
		}
		waiting = append(waiting, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the projects with waiting events: %w", err)
	}
	rows.Close()
	var ended []int64
	for _, id := range waiting {
		ok, err := foremanHoldEndedTx(tx, id, now)
		if err != nil {
			return nil, err
		}
		if ok {
			ended = append(ended, id)
		}
	}
	return ended, nil
}

// foremanHoldEndedTx reports whether a hold of the project's foreman
// that ends by time has ended with no turn started since: its newest
// usage limit (§4.4) or its newest spent wake budget (§4.3). It reads
// the log and the jobs and writes nothing. The mark on the project is
// not enough, for any reader of an expired mark clears it without
// evaluating a wake. A turn started after the hold ended uses the hold
// up, whatever became of it, so one the user cancelled is not started
// again.
func foremanHoldEndedTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	// A limit has ended when the reset its error named has passed, and it
	// is unused while its turn is still the newest on the foreman's key.
	// One that named no reset waits for the user's switch.
	job, until, err := lastForemanHoldTx(tx, evForemanLimited, project)
	if err != nil {
		return false, err
	}
	if !until.IsZero() && !until.After(now) {
		var newest int64
		if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE key = ?",
			fmt.Sprintf("foreman:%d", project)).Scan(&newest); err != nil {
			return false, fmt.Errorf("read the newest foreman turn of project %d: %w", project, err)
		}
		if newest == job {
			return true, nil
		}
	}
	// A spent budget has ended when its own day has, and it is unused
	// while no turn was created since that day's end. A turn the user
	// asked for later on the spent day therefore leaves it standing, and
	// a later midnight does not bring a used one back.
	_, until, err = lastForemanHoldTx(tx, evForemanWakeBudgetSpent, project)
	if err != nil {
		return false, err
	}
	if until.IsZero() || until.After(now) {
		return false, nil
	}
	var turns int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE project_id = ? AND kind = ? AND created_at >= ?`,
		project, KindForeman, fmtTime(until)).Scan(&turns); err != nil {
		return false, fmt.Errorf("count the foreman turns of project %d since its budget day ended: %w", project, err)
	}
	return turns == 0, nil
}

// lastForemanHoldTx reads the project's newest event of kind, a hold on
// its foreman: the job it names and the time the hold ends, zero when
// there is no such event or it names no time.
func lastForemanHoldTx(tx *sql.Tx, kind string, project int64) (job int64, until time.Time, err error) {
	var payload string
	err = tx.QueryRow(`SELECT COALESCE(job_id, 0), payload FROM events
		WHERE kind = ? AND project_id = ? ORDER BY id DESC LIMIT 1`, kind, project).Scan(&job, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read the last %s event of project %d: %w", kind, project, err)
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) != nil || p.Until == "" {
		return job, time.Time{}, nil
	}
	if until, err = parseTime(p.Until); err != nil {
		return job, time.Time{}, nil
	}
	return job, until, nil
}
