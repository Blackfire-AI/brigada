package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/foreman"
)

func (e *Engine) submitForemanTurnTx(tx *sql.Tx, project int64, inbox ForemanInbox, notBefore time.Time, now time.Time) (SubmitResult, error) {
	return e.submitSessionTurnTx(tx, foremanSession(e.cfg.Review.Family, project, inbox), notBefore, now)
}

// foremanSession is the foreman as a session turn's caller (§4.1, §4.2):
// the key foreman:<project>, the project's foreman_harness and
// foreman_model, foreman_rotate_tokens, foreman_session_gen, the attach
// holds that keep a chat's session from rotating under it, and the
// prompt composed from the contract, the role text and the inbox.
// reviewFamily is the engine's, which the digest reads.
func foremanSession(reviewFamily string, project int64, inbox ForemanInbox) sessionCaller {
	return sessionCaller{
		project: project,
		key:     fmt.Sprintf("foreman:%d", project),
		name:    "foreman",
		kind:    KindForeman,
		// The harness and model are the job's placement constraint (§8):
		// only an agent offering exactly that pair may take the turn, so it
		// runs on the model the user chose (foremanPairTx).
		placement: func(tx *sql.Tx) (string, string, error) {
			var harness, model string
			err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", project).
				Scan(&harness, &model)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return "", "", fmt.Errorf("no such project %d", project)
			case err != nil:
				return "", "", fmt.Errorf("read the foreman of project %d: %w", project, err)
			}
			if harness == "" || model == "" {
				// The foreman is the user's own choice of harness and model
				// (§4.1); a project that never named one has nobody to wake.
				// `brigada project foreman` is the command that records it.
				return "", "", fmt.Errorf("the project has no foreman harness; set it with `brigada project foreman`")
			}
			return harness, model, nil
		},
		rotateTokens: func(tx *sql.Tx) (int64, error) { return foremanRotateTokensTx(tx, project) },
		gen: func(tx *sql.Tx) (int64, error) {
			var gen int64
			if err := tx.QueryRow("SELECT foreman_session_gen FROM projects WHERE id = ?", project).Scan(&gen); err != nil {
				return 0, fmt.Errorf("read the foreman session generation of project %d: %w", project, err)
			}
			return gen, nil
		},
		bumpGen: func(tx *sql.Tx) error {
			if _, err := tx.Exec("UPDATE projects SET foreman_session_gen = foreman_session_gen + 1 WHERE id = ?", project); err != nil {
				return fmt.Errorf("bump the foreman session generation of project %d: %w", project, err)
			}
			return nil
		},
		// A chat attached to the session holds it: rotating would pull
		// the session from under the chat.
		held: func(tx *sql.Tx, now time.Time) (bool, error) {
			var held int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM attach_holds WHERE project_id = ? AND role_id IS NULL AND state = 'live' AND expires_at > ?`,
				project, fmtTime(now)).Scan(&held); err != nil {
				return false, fmt.Errorf("read the attach holds of project %d: %w", project, err)
			}
			return held > 0, nil
		},
		lastTurn: func(tx *sql.Tx, gen int64) (in, cached sql.NullInt64, found bool, err error) {
			err = tx.QueryRow(`SELECT input_tokens, cached_input_tokens FROM jobs
				WHERE project_id = ? AND kind = ? AND session_gen = ? AND status IN (?, ?, ?)
				ORDER BY id DESC LIMIT 1`, project, KindForeman, gen, statusDone, statusFailed, statusStalled).Scan(&in, &cached)
			if errors.Is(err, sql.ErrNoRows) {
				return in, cached, false, nil
			}
			if err != nil {
				return in, cached, false, fmt.Errorf("read the last foreman turn's usage of project %d: %w", project, err)
			}
			return in, cached, true, nil
		},
		rotated: func(tx *sql.Tx, tokens, threshold, gen int64, now time.Time) error {
			_, err := appendEventTx(tx, evForemanSessionRotated, project, 0, 0,
				eventPayload{Tokens: tokens, Threshold: threshold, Gen: gen}, now)
			return err
		},
		lastRotation: func(tx *sql.Tx) (int64, bool, error) {
			var payload string
			err := tx.QueryRow(`SELECT payload FROM events WHERE kind = ? AND project_id = ? ORDER BY id DESC LIMIT 1`,
				evForemanSessionRotated, project).Scan(&payload)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, false, nil
			}
			if err != nil {
				return 0, false, fmt.Errorf("read the last foreman rotation of project %d: %w", project, err)
			}
			var p eventPayload
			if err := json.Unmarshal([]byte(payload), &p); err != nil {
				return 0, false, nil
			}
			return p.Gen, true, nil
		},
		prompt: func(tx *sql.Tx, now time.Time) (string, error) {
			return foremanPromptTx(tx, reviewFamily, project, inbox, now)
		},
		// The job records what its prompt was composed from (§5.9
		// 'Versioning'): the turn template's version and, when the
		// foreman's role text was resolved into the prompt, its digest.
		meta: func(tx *sql.Tx) (promptMeta, error) {
			meta := promptMeta{Template: foreman.TurnTemplateVersion}
			if text, err := storedRoleTextTx(tx, project, RoleForeman); err != nil {
				return promptMeta{}, err
			} else if text != "" {
				meta.Instructions = instructionsDigest(text)
			}
			base, err := roleBaseTx(tx, project, RoleForeman)
			if err != nil {
				return promptMeta{}, err
			}
			return meta.withBases(base, nil), nil
		},
	}
}
