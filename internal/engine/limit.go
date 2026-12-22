package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// foremanLimitUnknown is the limited state's value when the limit error
// named no reset time (§4.4): it holds until the user switches the foreman.
const foremanLimitUnknown = "unknown"

// kimiFiveHourWindow is kimi's five-hour window message: the two
// sentences its CLI prints behind the provider's code and status, and
// its session file records, for a limit that names no clock. The words
// are matched as they stand, wherever they stand in the error's text.
const kimiFiveHourWindow = "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."

// foremanLimitHitTx marks the project's foreman limited when its turn
// completed with a limit error (§4.4): the state on the project, a
// foreman_limited event, and — through the event — the user's
// notification (§10), all in the completion's transaction. The turn's
// inbox rows go back to pending here with no attempt counted, before
// foremanFinishedTx settles the inbox, so limits never walk the wake
// toward its stall (§4.2). Only the
// foreman's own key marks it: a task job's limit is the dispatcher's
// business, not the foreman's. A spent balance is handled like a limit:
// a vendor that names a reset time in the error has it kept, and one
// that names none lands in the unknown state. The reset time is kept
// when it parses and lies ahead, capped at eight days as the account's
// cooling, and it keeps precedence over the one case timed without it:
// a limit on a turn recorded on kimi whose error carries kimi's
// five-hour window message (kimiFiveHourWindow) supplies no reset at
// all and names no clock, so the foreman is held until now plus
// cooling, the limit cooling, and the event carries that time as a
// known reset's — the resume round wakes the foreman once it passes,
// and a limit still standing then holds it again. Anything else —
// a malformed or an already passed reset, any other message, a spent
// balance — is unknown, which stops the wake until the user chooses.
func foremanLimitHitTx(tx *sql.Tx, job *jobRow, c Completion, cooling time.Duration, now time.Time) error {
	if job.Kind != KindForeman || job.Key != fmt.Sprintf("foreman:%d", job.ProjectID) ||
		c.Error == "" || (c.ErrorKind != "limit" && c.ErrorKind != "balance") {
		return nil
	}
	// The rows go back untouched: a limit is no fault of the turn, and
	// counting it would walk the foreman toward a stall.
	if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE job_id = ? AND state = ?`,
		inboxPending, job.ID, inboxDelivered); err != nil {
		return fmt.Errorf("return the inbox delivered to job %d: %w", job.ID, err)
	}
	state := foremanLimitUnknown
	var payload eventPayload
	if until, known := cappedReset(c, now); known {
		state = fmtTime(until)
		payload.Until = state
	} else if c.LimitUntil == "" && job.Harness == "kimi" && c.ErrorKind == "limit" &&
		strings.Contains(c.Error, kimiFiveHourWindow) {
		// The window's end is unknown, so the cooling stands in for it.
		state = fmtTime(now.Add(cooling))
		payload.Until = state
	}
	if _, err := tx.Exec("UPDATE projects SET foreman_limited = ?, updated_at = ? WHERE id = ?",
		state, fmtTime(now), job.ProjectID); err != nil {
		return fmt.Errorf("mark the foreman of project %d limited: %w", job.ProjectID, err)
	}
	return recordForemanStopTx(tx, stopLimit, job.ProjectID, job.ID, payload, now)
}

// foremanLimitedTx reads the project's limited state (§4.4): limited
// reports whether it holds now, until the reset time ("" when unknown).
// A reset time that has passed is cleared here, in the caller's
// transaction, and reads as not limited — the lazy expiry every wake
// takes. Clearing it wakes nothing: the sweep's resume round
// (resumeForemen) evaluates the wake once the reset has passed, and
// reads the limit from its event, not from this mark.
func foremanLimitedTx(tx *sql.Tx, project int64, now time.Time) (limited bool, until string, err error) {
	var state sql.NullString
	if err := tx.QueryRow("SELECT foreman_limited FROM projects WHERE id = ?", project).Scan(&state); err != nil {
		return false, "", fmt.Errorf("read the limited state of project %d: %w", project, err)
	}
	if !state.Valid || state.String == "" {
		return false, "", nil
	}
	if state.String == foremanLimitUnknown {
		return true, "", nil
	}
	if t, perr := parseTime(state.String); perr == nil && t.After(now) {
		return true, state.String, nil
	}
	if _, err := tx.Exec("UPDATE projects SET foreman_limited = NULL, updated_at = ? WHERE id = ?",
		fmtTime(now), project); err != nil {
		return false, "", fmt.Errorf("clear the expired limit of project %d: %w", project, err)
	}
	return false, "", nil
}
