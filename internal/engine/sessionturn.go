package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// sessionCaller is what one caller of a session turn supplies (§4.1,
// §4.2): the key its long-lived session lives on and everything about
// it that differs from caller to caller. The turn's machinery — the
// rotation, the digest-due check and the submit — is shared; the
// foreman is one caller (foremanSession).
type sessionCaller struct {
	// project is the project the turn runs for, key its session's queue
	// (§12.1) and name what error texts call the session.
	project int64
	key     string
	name    string
	// kind is the job kind a turn is submitted as.
	kind Kind
	// placement reads the harness and model the turn must run on (§8);
	// its error says how to set them when they are unset.
	placement func(tx *sql.Tx) (harness, model string, err error)
	// rotateTokens is the rotation threshold: past this many input
	// tokens on one turn the next starts fresh; 0 never rotates.
	rotateTokens func(tx *sql.Tx) (int64, error)
	// gen reads the caller's session generation, bumpGen moves it on.
	gen     func(tx *sql.Tx) (int64, error)
	bumpGen func(tx *sql.Tx) error
	// held reports whether something outside the queue holds the
	// session, so it may not rotate now; nil when nothing can.
	held func(tx *sql.Tx, now time.Time) (bool, error)
	// lastTurn reads the usage of the caller's last finished turn of
	// generation gen; found is false when there is none.
	lastTurn func(tx *sql.Tx, gen int64) (in, cached sql.NullInt64, found bool, err error)
	// rotated records the rotation: tokens read over threshold, gen the
	// generation the rotation opened.
	rotated func(tx *sql.Tx, tokens, threshold, gen int64, now time.Time) error
	// lastRotation reads the generation the caller's latest rotation
	// opened; found is false when it never rotated.
	lastRotation func(tx *sql.Tx) (gen int64, found bool, err error)
	// prompt composes the turn's prompt, meta what the job records
	// beside it (§5.9 'Versioning').
	prompt func(tx *sql.Tx, now time.Time) (string, error)
	meta   func(tx *sql.Tx) (promptMeta, error)
}

// rotateSessionTx starts the caller's session over when it grew too
// large (§4.2): the last finished turn of the current generation read
// more input tokens (input plus cached) than the caller's threshold. It
// is the harness switch's move — the key's session id cleared and the
// generation bumped, so a turn leased under the old one never writes
// its session back — with the caller's event saying why. Never while a
// turn is live or a hold blocks it, never on unknown usage, never with
// the threshold at 0. Reports whether it rotated.
func rotateSessionTx(tx *sql.Tx, c sessionCaller, now time.Time) (bool, error) {
	threshold, err := c.rotateTokens(tx)
	if err != nil || threshold <= 0 {
		return false, err
	}
	live, err := liveJobTx(tx, c.key)
	if err != nil || live != nil {
		return false, err
	}
	if c.held != nil {
		held, err := c.held(tx, now)
		if err != nil || held {
			return false, err
		}
	}
	gen, err := c.gen(tx)
	if err != nil {
		return false, err
	}
	// Only a turn of the current generation speaks for the session: the
	// turn that crossed the threshold belongs to the generation it ended,
	// so it rotates once.
	in, cached, found, err := c.lastTurn(tx, gen)
	if err != nil || !found {
		return false, err
	}
	if !in.Valid && !cached.Valid {
		return false, nil // the adapter reported no usage
	}
	// The turn's whole input, cached reads included: a reported input
	// count already holds them (adapter.Usage), so cached input stands in
	// only when the input count itself is unknown.
	tokens := in.Int64
	if !in.Valid {
		tokens = cached.Int64
	}
	if tokens <= threshold {
		return false, nil
	}
	if _, err := tx.Exec("UPDATE sessions SET harness_session_id = NULL WHERE key = ?", c.key); err != nil {
		return false, fmt.Errorf("drop the %s session of project %d: %w", c.name, c.project, err)
	}
	if err := c.bumpGen(tx); err != nil {
		return false, err
	}
	if err := c.rotated(tx, tokens, threshold, gen+1, now); err != nil {
		return false, err
	}
	return true, nil
}

// sessionDigestDueTx reports whether the caller's next prompt opens a
// fresh session (§4.2): no turn or chat has left a session id on the key
// — after a rotation, a harness switch, a crash or a cleared id alike.
// Once one has, the session holds what the digest said, and later turns
// do not repeat it — save a foreman turn whose lease sends a second
// prompt with the digest in case the CLI refuses the stored id.
func sessionDigestDueTx(tx *sql.Tx, c sessionCaller) (bool, error) {
	var sid sql.NullString
	err := tx.QueryRow("SELECT harness_session_id FROM sessions WHERE key = ?", c.key).Scan(&sid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read the %s session of project %d: %w", c.name, c.project, err)
	}
	return !sid.Valid || sid.String == "", nil
}

// sessionRotatedTx reports whether the caller's latest rotation opened
// the current session generation (§4.2): the digest's line saying the
// previous session was rotated is written only then, and a session fresh
// for any other reason — a harness switch, a crash, a cleared id — opens
// without it.
func sessionRotatedTx(tx *sql.Tx, c sessionCaller) (bool, error) {
	rotatedGen, found, err := c.lastRotation(tx)
	if err != nil || !found {
		return false, err
	}
	gen, err := c.gen(tx)
	if err != nil {
		return false, err
	}
	return rotatedGen == gen, nil
}

// previewSessionPromptTx composes the prompt submitSessionTurnTx would
// send now, its rotation included, and undoes whatever that wrote: the
// session, its generation and the log stay as they were.
func previewSessionPromptTx(tx *sql.Tx, c sessionCaller, now time.Time) (string, error) {
	if _, err := tx.Exec("SAVEPOINT prompt_preview"); err != nil {
		return "", fmt.Errorf("open the %s prompt's preview: %w", c.name, err)
	}
	text := ""
	_, err := rotateSessionTx(tx, c, now)
	if err == nil {
		text, err = c.prompt(tx, now)
	}
	if _, undo := tx.Exec("ROLLBACK TO prompt_preview"); undo != nil {
		return "", fmt.Errorf("undo the %s prompt's preview: %w", c.name, errors.Join(undo, err))
	}
	if _, undo := tx.Exec("RELEASE prompt_preview"); undo != nil {
		return "", fmt.Errorf("close the %s prompt's preview: %w", c.name, errors.Join(undo, err))
	}
	return text, err
}

// submitSessionTurnTx queues one turn of the caller's session (§4.2
// item 2): a job of the caller's kind on its key, in session mode,
// placed on the caller's harness and model (§8). A session grown past
// the caller's threshold starts over first, so the prompt composed
// after it can carry the digest. The one-live-job-per-key rule does the
// coalescing (§12.1): a submit while a turn runs sets the live job's
// follow-up flag and answers pending.
func (e *Engine) submitSessionTurnTx(tx *sql.Tx, c sessionCaller, notBefore, now time.Time) (SubmitResult, error) {
	if err := activeProjectTx(tx, c.project); err != nil {
		return SubmitResult{}, err
	}
	harness, model, err := c.placement(tx)
	if err != nil {
		return SubmitResult{}, err
	}
	if _, err := rotateSessionTx(tx, c, now); err != nil {
		return SubmitResult{}, err
	}
	promptText, err := c.prompt(tx, now)
	if err != nil {
		return SubmitResult{}, err
	}
	meta, err := c.meta(tx)
	if err != nil {
		return SubmitResult{}, err
	}
	return e.submitTx(tx, SubmitParams{
		Key:        c.key,
		ProjectID:  c.project,
		Kind:       c.kind,
		Mode:       ModeSession,
		Prompt:     promptText,
		PromptMeta: marshalPromptMeta(meta),
		Harness:    harness,
		Model:      model,
		NotBefore:  notBefore,
	}, now)
}
