package engine

import (
	"database/sql"
	"fmt"
	"time"
)

// A stop of the foreman is recorded here (§10). A limit and a spent budget
// notify as their events come. An outage, a stall and a prompt too big
// notify only when the event is marked announced, so an event written
// before the mark existed raises nothing.

// foremanStop names why the foreman stopped.
type foremanStop string

const (
	stopLimit        foremanStop = "limit"
	stopBudget       foremanStop = "budget"
	stopOutage       foremanStop = "outage"
	stopStall        foremanStop = "stall"
	stopPromptTooBig foremanStop = "prompt_too_big"
)

var foremanStopEvents = map[foremanStop]string{
	stopLimit:        evForemanLimited,
	stopBudget:       evForemanWakeBudgetSpent,
	stopOutage:       evForemanOutageSpent,
	stopStall:        evForemanWakeStalled,
	stopPromptTooBig: evForemanPromptTooBig,
}

// recordForemanStopTx appends the event of one stop; the caller decides
// that there is one to write. For an outage, a stall and a prompt too big
// it marks the event when the stop is to be announced.
func recordForemanStopTx(tx *sql.Tx, stop foremanStop, project, job int64, payload eventPayload, now time.Time) error {
	kind := foremanStopEvents[stop]
	if stop == stopOutage || stop == stopStall || stop == stopPromptTooBig {
		announce, err := announceForemanStopTx(tx, stop, project)
		if err != nil {
			return err
		}
		if announce {
			payload.Announced = true
			if err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", project).
				Scan(&payload.Harness, &payload.Model); err != nil {
				return fmt.Errorf("read the foreman of project %d: %w", project, err)
			}
		}
	}
	_, err := appendEventTx(tx, kind, project, 0, job, payload, now)
	return err
}

// announceForemanStopTx reports whether this stop is announced: the
// foreman really stops, and since the project's last announced stop of
// the same reason, if any, a foreman turn ended done, the user sent the
// foreman a message, its harness or model changed, or a chat ran.
func announceForemanStopTx(tx *sql.Tx, stop foremanStop, project int64) (bool, error) {
	// An outage is also recorded while the wake goes on, for an event
	// that still has tries left.
	if stop == stopOutage {
		stalled, err := foremanWakeStalledTx(tx, project)
		if err != nil || !stalled {
			return false, err
		}
	}
	var announce bool
	err := tx.QueryRow(`WITH last(id) AS (SELECT MAX(id) FROM events
			WHERE kind = ? AND project_id = ? AND json_extract(payload, '$.announced') = 1)
		SELECT id IS NULL OR EXISTS (SELECT 1 FROM events e WHERE e.project_id = ? AND e.id > last.id AND (
			e.kind IN (?, ?)
			OR (e.kind = ? AND json_extract(e.payload, '$.performer_changed') = 1)
			OR (e.kind = ? AND json_extract(e.payload, '$.never_ran') IS NULL)
			OR (e.kind = ? AND EXISTS (SELECT 1 FROM jobs j WHERE j.id = e.job_id AND j.kind = ? AND j.status = ?))))
		FROM last`,
		foremanStopEvents[stop], project, project, evUserMessage, evForemanAttachExpired,
		evProjectForemanSet, evForemanDetached, evJobCompleted, KindForeman, statusDone).Scan(&announce)
	if err != nil {
		return false, fmt.Errorf("read whether the foreman's stop of project %d is announced: %w", project, err)
	}
	return announce, nil
}
