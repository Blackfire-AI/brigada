package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The needs-you entry of a foreman that stopped after failing turns (§10).
// It is read from the current state, not from the foreman_wake_stalled
// event, and nothing here writes.

// foremanWaitsTx reports whether the project's events wait on its stopped
// foreman: a row is pending and no chat is attached to read it.
func foremanWaitsTx(tx *sql.Tx, holds *foremanHolds, project int64, now time.Time) (bool, error) {
	f, err := holds.facts(tx, project, now)
	if err != nil || f.attached {
		return false, err
	}
	var pending bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM foreman_inbox WHERE project_id = ? AND state = ?)`,
		project, inboxPending).Scan(&pending); err != nil {
		return false, fmt.Errorf("read the pending inbox of project %d: %w", project, err)
	}
	return pending, nil
}

// statusForemanStallsTx lists an entry, wake_stalled, for each foreman that
// stopped with events waiting, of one project or, with 0, of all. A project
// in named has an entry that says what really holds its foreman, and so has
// one whose limit stands.
func statusForemanStallsTx(tx *sql.Tx, holds *foremanHolds, named map[int64]bool, project int64, now time.Time) ([]NeedsYouItem, error) {
	rows, err := tx.Query(`SELECT id, repo_url FROM projects WHERE archived_at IS NULL
		AND foreman_harness <> '' AND foreman_model <> '' AND (? = 0 OR id = ?) ORDER BY id`, project, project)
	if err != nil {
		return nil, fmt.Errorf("list the stalled foremen: %w", err)
	}
	defer rows.Close()
	var candidates []NeedsYouItem
	for rows.Next() {
		it := NeedsYouItem{Kind: "foreman", State: "wake_stalled"}
		if err := rows.Scan(&it.ID, &it.Title); err != nil {
			return nil, fmt.Errorf("list the stalled foremen: %w", err)
		}
		candidates = append(candidates, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the stalled foremen: %w", err)
	}
	rows.Close()
	var items []NeedsYouItem
	for _, it := range candidates {
		if named[it.ID] {
			continue
		}
		waits, err := foremanWaitsTx(tx, holds, it.ID, now)
		if err != nil {
			return nil, err
		}
		f, err := holds.facts(tx, it.ID, now)
		if err != nil {
			return nil, err
		}
		if !waits || f.limited {
			continue
		}
		stopped, err := foremanStoppedTx(tx, it.ID)
		if err != nil {
			return nil, err
		}
		if !stopped {
			continue
		}
		if it.Reason, err = foremanStallTextTx(tx, it.ID, it.Title); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}

// foremanStallTextTx words a stalled foreman's entry: the failed turns,
// what waits, the two ways out and, alone cut, why the newest failed turn
// ended.
func foremanStallTextTx(tx *sql.Tx, project int64, repoURL string) (string, error) {
	var turns, events, messages int64
	if err := tx.QueryRow(`SELECT MIN(i.attempts), SUM(e.kind <> ?), SUM(e.kind = ?)
		FROM foreman_inbox i JOIN events e ON e.id = i.event_id WHERE i.project_id = ? AND i.state = ?`,
		evUserMessage, evUserMessage, project, inboxPending).Scan(&turns, &events, &messages); err != nil {
		return "", fmt.Errorf("count what waits for the foreman of project %d: %w", project, err)
	}
	text := fmt.Sprintf("wake stalled after %d failed turns; events waiting: %d, your messages waiting: %d; "+
		"send `brigada ask`, or switch the foreman's harness or model with %s",
		turns, events, messages, foremanSwitchCommand(repoURL))
	var job int64
	var result string
	err := tx.QueryRow(`SELECT id, COALESCE(result, '') FROM jobs WHERE key = ? AND status IN (?, ?) ORDER BY id DESC LIMIT 1`,
		fmt.Sprintf("foreman:%d", project), statusFailed, statusStalled).Scan(&job, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return text, nil
	}
	if err != nil {
		return "", fmt.Errorf("read the last failed turn of the foreman of project %d: %w", project, err)
	}
	why := oneLine(jobErrorText(result), needsYouReasonLimit)
	if why == "" {
		why = "it gave no answer"
	}
	return fmt.Sprintf("%s; the last failed turn, job %d: %s", text, job, why), nil
}
