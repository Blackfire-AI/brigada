package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A foreman turn whose prompt is too big to start its CLI (§4.4 "A
// prompt too big to start"). No second agent can take it, and the same
// prompt would only be refused again, so the turn's end holds the
// foreman's wakes. The hold is read from the log, as a role's is: the
// newest foreman_prompt_too_big stands until the project's foreman pair
// changes or a wake's turn is queued, which the wake allows only for a
// prompt that is shorter by what the refused one had too much
// (foremanPromptHeldTx).

// foremanPromptHoldQuery lists the projects whose foreman is held so,
// with the refusal's payload: no foreman_woken and no switch of the pair
// is newer than it. Its arguments are the three kinds, then a project id
// twice, 0 for every project.
const foremanPromptHoldQuery = `SELECT pr.id, pr.repo_url, e.payload FROM projects pr
		JOIN events e ON e.id = (
			SELECT MAX(e2.id) FROM events e2 WHERE e2.kind = ? AND e2.project_id = pr.id)
		WHERE pr.archived_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM events e3
			WHERE e3.kind = ? AND e3.project_id = pr.id AND e3.id > e.id)
		AND NOT EXISTS (SELECT 1 FROM events e4
			WHERE e4.kind = ? AND e4.project_id = pr.id AND e4.id > e.id
			AND json_extract(e4.payload, '$.performer_changed') = 1)
		AND (? = 0 OR pr.id = ?)
		ORDER BY pr.id`

// foremanPromptTooBigTx holds the project's foreman when its turn could
// not be started for its prompt's size. The turn's inbox rows go back to
// pending with no attempt counted, before foremanFinishedTx settles the
// inbox, and one foreman_prompt_too_big event keeps the runner's text
// and numbers. Only the foreman's own key is held. A turn that ran on
// another pair than the project names now was refused for a foreman the
// user has left: its rows go back the same way and nothing is held.
func foremanPromptTooBigTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	if job.Kind != KindForeman || job.Key != fmt.Sprintf("foreman:%d", job.ProjectID) ||
		c.Error == "" || c.ErrorKind != ErrorKindPromptTooBig {
		return nil
	}
	if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE job_id = ? AND state = ?`,
		inboxPending, job.ID, inboxDelivered); err != nil {
		return fmt.Errorf("return the inbox delivered to job %d: %w", job.ID, err)
	}
	var ran, current foremanPair
	if err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", job.ProjectID).
		Scan(&current.harness, &current.model); err != nil {
		return fmt.Errorf("read the foreman of project %d: %w", job.ProjectID, err)
	}
	err := tx.QueryRow("SELECT harness, model FROM agents WHERE id = ?", job.AgentID).Scan(&ran.harness, &ran.model)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read the agent of job %d: %w", job.ID, err)
	}
	if err == nil && ran != current {
		return nil
	}
	return recordForemanStopTx(tx, stopPromptTooBig, job.ProjectID, job.ID, eventPayload{
		Job: job.ID, Reason: foldSpace(c.Error), Harness: current.harness, Model: current.model,
		PromptSize: c.PromptSize, PromptLimit: c.PromptLimit}, now)
}

// foldSpace folds all whitespace runs, newlines included, to single spaces.
func foldSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// foremanPromptHold is one standing hold: the project, its repo URL and
// the refusal.
type foremanPromptHold struct {
	project int64
	repoURL string
	refusal eventPayload
}

// excess is how many bytes the refused prompt had too many, 0 when the
// refusal named no limit on one argument: the total of arguments and
// environment says nothing of what the prompt may take.
func (h foremanPromptHold) excess() int64 {
	if h.refusal.PromptLimit <= 0 {
		return 0
	}
	return max(h.refusal.PromptSize-h.refusal.PromptLimit, 0)
}

// foremanSwitchCommand is the command that switches the project's foreman,
// as a needs-you entry quotes it.
func foremanSwitchCommand(repoURL string) string {
	return "`brigada project foreman --repo " + RedactRepoURL(repoURL) + " --harness HARNESS --model MODEL`"
}

// text is the hold in words, for the needs-you entry and the answer of
// `brigada ask` alike: the runner's text, then what ends the hold.
func (h foremanPromptHold) text() string {
	s := h.refusal.Reason + "; the foreman starts no turn and its events wait: switch its harness or model with " + foremanSwitchCommand(h.repoURL)
	if n := h.excess(); n > 0 {
		s += fmt.Sprintf(", or make its prompt at least %d bytes shorter, for example with shorter foreman instructions, and send `brigada ask`", n)
	}
	return s
}

// foremanPromptHoldsTx reads the standing holds, of one project or, with
// project 0, of all. It writes nothing.
func foremanPromptHoldsTx(tx *sql.Tx, project int64) ([]foremanPromptHold, error) {
	rows, err := tx.Query(foremanPromptHoldQuery, evForemanPromptTooBig, evForemanWoken, evProjectForemanSet, project, project)
	if err != nil {
		return nil, fmt.Errorf("list the foremen held by their prompt's size: %w", err)
	}
	defer rows.Close()
	var out []foremanPromptHold
	for rows.Next() {
		var h foremanPromptHold
		var payload string
		if err := rows.Scan(&h.project, &h.repoURL, &payload); err != nil {
			return nil, fmt.Errorf("list the foremen held by their prompt's size: %w", err)
		}
		if err := json.Unmarshal([]byte(payload), &h.refusal); err != nil {
			return nil, fmt.Errorf("read the refused prompt of project %d: %w", h.project, err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the foremen held by their prompt's size: %w", err)
	}
	return out, nil
}

// foremanPromptHeldTx reports whether the hold keeps the wake evaluated
// now from starting a turn: it stands, and the prompt that would be sent
// is not shorter than the refused job's by at least the bytes that one
// had too many. Merely shorter is not enough, for the prompt's status
// part moves by a few bytes between wakes. It leaves nothing behind.
func (e *Engine) foremanPromptHeldTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	holds, err := foremanPromptHoldsTx(tx, project)
	if err != nil || len(holds) == 0 {
		return false, err
	}
	excess := holds[0].excess()
	if excess == 0 {
		return true, nil
	}
	var refused string
	if err := tx.QueryRow("SELECT prompt FROM jobs WHERE id = ?", holds[0].refusal.Job).Scan(&refused); err != nil {
		return false, fmt.Errorf("read the refused prompt of job %d: %w", holds[0].refusal.Job, err)
	}
	inbox, _, err := selectForemanInboxTx(tx, project)
	if err != nil {
		return false, err
	}
	next, err := previewSessionPromptTx(tx, foremanSession(e.cfg.Review.Family, project, inbox), now)
	if err != nil {
		return false, err
	}
	return int64(len(refused)-len(next)) < excess, nil
}

// statusForemanPromptTx lists a needs-you entry for each foreman so held.
func statusForemanPromptTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	holds, err := foremanPromptHoldsTx(tx, project)
	if err != nil {
		return nil, err
	}
	var items []NeedsYouItem
	for _, h := range holds {
		items = append(items, NeedsYouItem{Kind: "foreman", ID: h.project, State: "prompt_too_big", Title: h.repoURL, Reason: h.text()})
	}
	return items, nil
}
