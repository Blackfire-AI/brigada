package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// keepLandCause and noLandCause are parkTaskTx's two usual land causes:
// the column left as it stands, and the column cleared (issue #116).
var (
	keepLandCause *string
	noLandCause   = new(string)
)

// parkTaskTx is the one writer of tasks.state = needs_foreman (§3): every
// park goes through it, and a source scan (taskparkscan_test.go) holds the
// rest of the package to that. It writes the state — and the land cause
// when landCause names one, the empty one clearing it — and nothing else of the
// park: the caller keeps its own events, inbox rows, wakes and
// stop-pending handling.
func (e *Engine) parkTaskTx(tx *sql.Tx, taskID int64, landCause *string, _ string, _ eventPayload, now time.Time) error {
	var state string
	err := tx.QueryRow("SELECT state FROM tasks WHERE id = ?", taskID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read task %d before its park: %w", taskID, err)
	}
	if landCause != nil {
		_, err = tx.Exec(`UPDATE tasks SET state = ?, land_env_cause = ?, updated_at = ? WHERE id = ?`,
			taskNeedsForeman, *landCause, fmtTime(now), taskID)
	} else {
		_, err = tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`,
			taskNeedsForeman, fmtTime(now), taskID)
	}
	if err != nil {
		return fmt.Errorf("park task %d at needs_foreman: %w", taskID, err)
	}
	return nil
}
