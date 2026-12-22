package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// attachHoldTTL is how long an attach hold lives without a heartbeat
// (§4.2 item 1): lease-like, so a killed terminal loses the foreman after
// a bounded silence — long enough for a pause in the chat, short enough
// that judgment events do not wait on a dead client.
const attachHoldTTL = 90 * time.Second

// attachSessionKeptUnder bounds, where only the time it ran can tell, the
// chat that leaves its key's session as it was (chatEndOf).
const attachSessionKeptUnder = 60 * time.Second

// AttachQuickExitUnder: a CLI that exits sooner was too quick for a chat.
const AttachQuickExitUnder = 10 * time.Second

// ChatEnd is what the client reports of how an attached chat's CLI ended:
// whether with an error, how long the CLI that ran last ran, and its proof.
type ChatEnd struct {
	Failed bool
	Ran    time.Duration
	Proof  adapter.ChatProof
}

// Released answers a started chat's release: NotStored says the session
// was started over under the chat, Returned counts the waiting rows that
// went back to pending, and SessionKept says that the key's session stays
// as it was by how the chat ended (chatEndOf).
type Released struct {
	Answer      Answer
	NotStored   bool
	Returned    int64
	SessionKept bool
}

// The levels of a hold's sign: created, whoami came, another request came.
const (
	signCreated = iota
	signWhoami
	signUsed
)

// MarkHoldUsed records a request made with an attached chat's token;
// whoami says it was the bridge's own, which no model made.
func (e *Engine) MarkHoldUsed(hold int64, whoami bool) {
	level := signUsed
	if whoami {
		level = signWhoami
	}
	e.noteSign(hold, level)
}

// noteSign raises a hold's sign to level; it never lowers one.
func (e *Engine) noteSign(hold int64, level int) {
	e.signMu.Lock()
	defer e.signMu.Unlock()
	if e.signed == nil {
		e.signed = map[int64]int{}
	}
	e.signed[hold] = max(e.signed[hold], level)
}

// chatEndOf decides what a chat's end means for its hold: unread, that
// its waiting rows go back to pending, and keep, that the key's session
// stays as it was. A hold with no sign at all was created before an engine
// restart and saw no request since. In doubt the rows come back.
func (e *Engine) chatEndOf(hold int64, end ChatEnd) (unread, keep bool) {
	e.signMu.Lock()
	defer e.signMu.Unlock()
	level, noted := e.signed[hold]
	short := end.Ran < attachSessionKeptUnder
	quick := end.Ran < AttachQuickExitUnder
	switch {
	case end.Failed:
		unread = level < signUsed
		keep = unread && short || end.Proof == adapter.ProofNone ||
			end.Proof == adapter.ProofBridge && noted && level == signCreated
	case end.Proof == adapter.ProofBridge && !noted:
		unread, keep = true, short
	case end.Proof == adapter.ProofBridge:
		unread = level == signCreated || level == signWhoami && quick
		keep = unread
	case end.Proof == adapter.ProofQuick:
		unread = level < signUsed && quick
		keep = unread
	case end.Proof == adapter.ProofTool:
		unread = level < signUsed
	case end.Proof == adapter.ProofNone:
		unread, keep = true, true
	}
	return unread, keep
}

// dropHoldMark forgets a hold's sign once its release went through: one
// that failed is tried again and still needs it.
func (e *Engine) dropHoldMark(hold int64, ans Answer, err error) {
	if err != nil || ans == AnsGone {
		return
	}
	e.signMu.Lock()
	defer e.signMu.Unlock()
	delete(e.signed, hold)
}

// AttachResult is what Attach hands the caller (§4.2 item 1): the busy
// answer carries what made it busy — a live turn's id, or a live hold's —
// while a created hold carries everything the client needs to run its
// interactive session: the hold's id, the hold-scoped foreman token (the
// secret's one appearance, as in the lease grant), the foreman's harness
// and model, the key's current harness session id to resume — empty when
// the key never ran — and the opening prompt, the foreman instructions
// plus the wake template with the project's pending events, the same
// composition a headless turn gets.
type AttachResult struct {
	Answer Answer
	HoldID int64 // the created hold; a busy second attach names the live hold
	JobID  int64 // a busy answer names the live foreman turn, when that made it busy
	// ForemanToken is the hold-scoped foreman token (§12.1): it works
	// while the hold lives and dies with the hold. Empty on busy.
	ForemanToken  string
	RepoURL       string
	DefaultBranch string
	LandTarget    string // the effective land target; the default branch when unset
	Harness       string
	Model         string
	Effort        string // the foreman's reasoning-effort level; '' = unset
	SessionID     string // the key's current harness session id; '' = none
	Prompt        string // the opening prompt
	// FreshPrompt is the opening prompt with the digest, sent when the
	// attach resumes a session so the client can open the fresh fallback
	// with it if the CLI refuses the resume. FreshErr says why composing
	// it failed; it stays in process and never goes over the wire.
	FreshPrompt string
	FreshErr    error
	ExpiresAt   time.Time
}

// Attach takes the foreman's key for the user's interactive session with
// it (§4.2 item 1). A second live attach is refused busy, and a live
// foreman turn makes it busy too — unless force, which cancels the turn
// through the cancel path: its delivered events return to pending without
// counting an attempt, and the attach's opening prompt takes them, so
// cancelling a turn to attach never drops a task worker's question.
// Otherwise the engine creates a hold, mints its foreman token, and puts
// the project's pending events — delivered to the hold — into the
// opening prompt. While a hold lives, wakeForemanTx submits nothing:
// events wait for the attached session.
func (e *Engine) Attach(ctx context.Context, project int64, force bool) (AttachResult, error) {
	var res AttachResult
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		r, err := e.attachTx(tx, project, force, now)
		if err != nil {
			return fmt.Errorf("attach to project %d: %w", project, err)
		}
		res = r
		return nil
	})
	// Only a created hold: a busy answer names the live one, which may
	// date from before an engine restart.
	if err == nil && res.Answer == AnsCreated {
		e.noteSign(res.HoldID, signCreated)
	}
	return res, err
}

func (e *Engine) attachTx(tx *sql.Tx, project int64, force bool, now time.Time) (AttachResult, error) {
	if err := activeProjectTx(tx, project); err != nil {
		return AttachResult{}, err
	}
	var harness, model, effort, repo, branch string
	err := tx.QueryRow("SELECT foreman_harness, foreman_model, foreman_effort, COALESCE(NULLIF(transport_url, ''), repo_url), default_branch FROM projects WHERE id = ?", project).
		Scan(&harness, &model, &effort, &repo, &branch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return AttachResult{}, fmt.Errorf("no such project %d", project)
	case err != nil:
		return AttachResult{}, fmt.Errorf("read the foreman of project %d: %w", project, err)
	}
	landTarget, err := effectiveLandTargetTx(tx, project, branch)
	if err != nil {
		return AttachResult{}, err
	}
	if harness == "" || model == "" {
		// Nobody to attach to: the foreman is the user's own choice
		// (§4.1), and a project that never named one has nobody to run.
		return AttachResult{}, fmt.Errorf("the project has no foreman harness; set it with `brigada project foreman`")
	}
	// The second-attach rule (§4.2 item 1): one live hold at a time, so
	// two terminals never resume one session at once.
	var liveHold int64
	err = tx.QueryRow(`SELECT id FROM attach_holds WHERE project_id = ? AND role_id IS NULL AND state = 'live' AND expires_at > ?`,
		project, fmtTime(now)).Scan(&liveHold)
	switch {
	case err == nil:
		return AttachResult{Answer: AnsBusy, HoldID: liveHold}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return AttachResult{}, fmt.Errorf("read the attach holds of project %d: %w", project, err)
	}
	key := fmt.Sprintf("foreman:%d", project)
	live, err := liveJobTx(tx, key)
	if err != nil {
		return AttachResult{}, err
	}
	if live != nil {
		if !force {
			// The client says "foreman is busy" and waits on this job.
			return AttachResult{Answer: AnsBusy, JobID: live.ID}, nil
		}
		// Force: the user insists, so the turn stops. The cancelled rule
		// already on main returns its events to pending, uncounted, and
		// wakes nothing at once — the opening prompt below takes them.
		if _, err := e.cancelTx(tx, live, "attach", now); err != nil {
			return AttachResult{}, err
		}
	}
	// A session grown past the project's threshold starts over before the
	// chat (§4.2), ahead of the session id read below, so the chat never
	// resumes the old one; the opening prompt then carries the digest.
	if _, err := e.rotateForemanSessionTx(tx, project, now); err != nil {
		return AttachResult{}, err
	}
	res := AttachResult{
		Answer:        AnsCreated,
		RepoURL:       repo,
		DefaultBranch: branch,
		LandTarget:    landTarget,
		Harness:       harness,
		Model:         model,
		Effort:        effort,
		ExpiresAt:     now.Add(attachHoldTTL),
	}
	resHold, err := tx.Exec(`INSERT INTO attach_holds (project_id, session_gen, state, expires_at, created_at)
		SELECT id, foreman_session_gen, 'live', ?, ? FROM projects WHERE id = ?`,
		fmtTime(res.ExpiresAt), fmtTime(now), project)
	if err != nil {
		return AttachResult{}, fmt.Errorf("create the attach hold of project %d: %w", project, err)
	}
	if res.HoldID, err = resHold.LastInsertId(); err != nil {
		return AttachResult{}, fmt.Errorf("create the attach hold of project %d: last insert id: %w", project, err)
	}
	secret, err := e.cfg.NewLeaseToken()
	if err != nil {
		return AttachResult{}, fmt.Errorf("mint the hold token of hold %d: %w", res.HoldID, err)
	}
	// The token dies with the hold, and only the client's heartbeat moves
	// the hold: a tool call does not extend it (§4.2 item 1) — the
	// harness's MCP work is no sign the terminal is still there — so the
	// attached client beats while its foreman works.
	if _, err := tx.Exec(`INSERT INTO hold_tokens (token_hash, project_id, hold_id, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		hashToken(secret), project, res.HoldID, fmtTime(res.ExpiresAt), fmtTime(now)); err != nil {
		return AttachResult{}, fmt.Errorf("store the hold token of hold %d: %w", res.HoldID, err)
	}
	res.ForemanToken = secret
	// What the key's last run ended on, if it left a session id behind
	// (§4.2): the empty string resumes nothing and the harness starts
	// fresh, as a lease grant's resume field reads it.
	var sid sql.NullString
	if err := tx.QueryRow("SELECT harness_session_id FROM sessions WHERE key = ?", key).Scan(&sid); err == nil {
		res.SessionID = sid.String
	} else if !errors.Is(err, sql.ErrNoRows) {
		return AttachResult{}, fmt.Errorf("read the session of %s: %w", key, err)
	}
	// The opening prompt is the composition a headless turn gets (§4.2
	// item 1): the instructions, then the wake template with the bounded
	// inbox selection. Marking only the rows the prompt carried delivered
	// to the hold is the same move the wake makes for a turn, with the
	// hold in job_id's place — and job_id cleared: a forced attach takes
	// rows a cancelled turn carried, and the stale job_id would send the
	// recovery's heal after them (§13) while the hold still lives. The
	// rows that did not fit stay pending, so releaseAttach consumes only
	// what the chat was shown.
	inbox, carried, err := selectForemanInboxTx(tx, project)
	if err != nil {
		return AttachResult{}, err
	}
	if res.Prompt, err = foremanPromptTx(tx, e.cfg.Review.Family, project, inbox, now); err != nil {
		return AttachResult{}, err
	}
	if res.SessionID != "" {
		res.FreshPrompt, res.FreshErr = e.freshForemanPromptTx(tx, project, inbox, now)
	}
	if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ?, hold_id = ?, job_id = NULL WHERE project_id = ? AND state = ?
		AND event_id IN (`+idMarks(carried)+`)`,
		append([]any{inboxDelivered, res.HoldID, project, inboxPending}, idsToAny(carried)...)...); err != nil {
		return AttachResult{}, fmt.Errorf("deliver the inbox of project %d to hold %d: %w", project, res.HoldID, err)
	}
	_, err = appendEventTx(tx, evForemanAttached, project, 0, 0,
		eventPayload{Hold: res.HoldID, Count: int64(len(inbox.Events) + len(inbox.UserMessages))}, now)
	return res, err
}

// AttachHeartbeat extends a live hold (§4.2 item 1): the hold's expiry and
// its foreman token's move out together, as a lease's and its token's do.
// A hold that was released or expired answers gone.
func (e *Engine) AttachHeartbeat(ctx context.Context, holdID int64) (Answer, time.Time, error) {
	var ans Answer
	var expires time.Time
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var state string
		err := tx.QueryRow("SELECT state FROM attach_holds WHERE id = ?", holdID).Scan(&state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			ans = AnsGone
			return nil
		case err != nil:
			return fmt.Errorf("read attach hold %d: %w", holdID, err)
		case state != "live":
			ans = AnsGone
			return nil
		}
		expires = now.Add(attachHoldTTL)
		if _, err := tx.Exec("UPDATE attach_holds SET expires_at = ? WHERE id = ?",
			fmtTime(expires), holdID); err != nil {
			return fmt.Errorf("extend attach hold %d: %w", holdID, err)
		}
		if _, err := tx.Exec("UPDATE hold_tokens SET expires_at = ? WHERE hold_id = ?",
			fmtTime(expires), holdID); err != nil {
			return fmt.Errorf("extend the hold token of hold %d: %w", holdID, err)
		}
		ans = AnsOK
		return nil
	})
	return ans, expires, err
}

// ReleaseAttach ends an attached chat (§4.2 item 1). The session id the
// client ended on is written back to the key's sessions row — created if
// the key never had one — because a resume forks session ids, and the
// next wake must resume the id the chat actually reached. A session
// started over while the chat was open stays as it is instead, and
// notStored is set (writeBackSessionTx). The rows
// delivered to the hold are consumed: the attached foreman read them, or
// the chat would not end on them. The hold's token is revoked, and the
// wake is re-evaluated, for the events that arrived while the hold lived
// and were never read. A chat that chatEndOf finds unread read nothing: its
// rows go back to pending uncounted; it also says when the session stays. A release that arrives after the hold lapsed —
// the laptop slept through the expiry — treats the session id alike (the
// chat forked it whatever the engine did about the hold) and answers
// expired; the expiry has already returned the rows, revoked the token
// and re-evaluated the wake, and no detach is logged for a hold that was
// not live to detach.
func (e *Engine) ReleaseAttach(ctx context.Context, holdID int64, sessionID string, end ChatEnd) (Released, error) {
	return e.releaseAttach(ctx, holdID, sessionID, false, end)
}

// ReleaseUnstartedAttach releases a hold whose CLI never started a chat
// (§4.2 item 1): the rows its opening prompt took go back to pending
// with no attempt counted, the tokens are revoked, the hold is released
// at once, the key's session row stays as it was, and the foreman's wake
// is evaluated again. No hold is left to lapse.
func (e *Engine) ReleaseUnstartedAttach(ctx context.Context, holdID int64) (Answer, error) {
	res, err := e.releaseAttach(ctx, holdID, "", true, ChatEnd{})
	return res.Answer, err
}

func (e *Engine) releaseAttach(ctx context.Context, holdID int64, sessionID string, unstarted bool, end ChatEnd) (res Released, err error) {
	unread, keep := e.chatEndOf(holdID, end)
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		res = Released{}
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var project int64
		var state string
		err = tx.QueryRow("SELECT project_id, state FROM attach_holds WHERE id = ?", holdID).
			Scan(&project, &state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			res.Answer = AnsGone
			return nil
		case err != nil:
			return fmt.Errorf("read attach hold %d: %w", holdID, err)
		case state == "expired":
			// The late release's one duty: the write-back. The id the chat
			// ended on outlives the hold, because the next wake resumes
			// the key's session and the chat is what moved it.
			res.SessionKept = keep
			if !unstarted && !keep && sessionID != "" {
				if res.NotStored, err = writeBackSessionTx(tx, holdID, fmt.Sprintf("foreman:%d", project), sessionID, now); err != nil {
					return err
				}
			}
			res.Answer = AnsExpired
			return nil
		case state != "live":
			res.Answer = AnsGone
			return nil
		}
		to := inboxConsumed
		if unstarted || unread {
			to = inboxPending
		}
		rows, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE hold_id = ? AND state = ?`,
			to, holdID, inboxDelivered)
		if err != nil {
			return fmt.Errorf("settle the inbox delivered to hold %d: %w", holdID, err)
		}
		if unread {
			if res.Returned, err = rows.RowsAffected(); err != nil {
				return fmt.Errorf("count the inbox returned by hold %d: %w", holdID, err)
			}
		}
		res.SessionKept = keep
		if !unstarted && !keep {
			// The write-back (§4.2): resume forks session ids, so the key's
			// row must carry the id the attached chat ended on. The runner
			// is no engine's — an attached chat runs in the user's own
			// terminal — so the row holds the session id alone.
			if res.NotStored, err = writeBackSessionTx(tx, holdID, fmt.Sprintf("foreman:%d", project), sessionID, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM hold_tokens WHERE hold_id = ?", holdID); err != nil {
			return fmt.Errorf("revoke the hold token of hold %d: %w", holdID, err)
		}
		if _, err := tx.Exec("UPDATE attach_holds SET state = 'released' WHERE id = ?", holdID); err != nil {
			return fmt.Errorf("release attach hold %d: %w", holdID, err)
		}
		// A chat that never started, or whose rows came back unread, ran
		// nothing (announceForemanStopTx).
		if _, err := appendEventTx(tx, evForemanDetached, project, 0, 0, eventPayload{Hold: holdID, NeverRan: unstarted || unread}, now); err != nil {
			return err
		}
		res.Answer = AnsOK
		// Events that arrived while the hold lived and were not read
		// through `events` get their wake now (§4.2 item 1).
		return e.wakeForemanTx(tx, project, now)
	})
	e.dropHoldMark(holdID, res.Answer, err)
	return res, err
}

// writeBackSessionTx stores the id a chat ended on as the key's session,
// unless the session generation moved on since the attach — a change of
// harness, or a rotation; a missing one counts as moved. The row then stays
// as it is, and notStored reports the id withheld.
func writeBackSessionTx(tx *sql.Tx, holdID int64, key, sessionID string, now time.Time) (notStored bool, err error) {
	var same bool
	if err := tx.QueryRow(`SELECT COALESCE(h.session_gen = COALESCE(r.session_gen, p.foreman_session_gen), 0)
		FROM attach_holds h LEFT JOIN roles r ON r.id = h.role_id LEFT JOIN projects p ON p.id = h.project_id
		WHERE h.id = ?`, holdID).Scan(&same); err != nil {
		return false, fmt.Errorf("compare the session generation of attach hold %d: %w", holdID, err)
	}
	if !same {
		return sessionID != "", nil
	}
	return false, upsertSessionTx(tx, key, 0, sessionID, now)
}

// ForemanEvents reads the project's pending inbox (§4.2): the one check
// the `events` tool's long-poll re-asks — the judgment events render
// exactly as the wake prompt renders them, the user's messages (§4.2
// item 3) apart — and reading them here is consuming them (§4.2: events
// are consumed when the attached foreman reads them through `events`).
// An empty inbox says "no new events"; the API's long-poll loops on it,
// so a headless turn's token may call it too.
func (e *Engine) ForemanEvents(ctx context.Context, project int64) (ForemanInbox, error) {
	var inbox ForemanInbox
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		var err error
		inbox, err = pendingInboxTx(tx, project)
		if err != nil {
			return err
		}
		if inbox.Empty() {
			return nil
		}
		if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE project_id = ? AND state = ?`,
			inboxConsumed, project, inboxPending); err != nil {
			return fmt.Errorf("consume the inbox of project %d: %w", project, err)
		}
		return nil
	})
	return inbox, err
}

// ForemanEventsAgain is the events long poll asking again after its
// first ForemanEvents came back empty (§4.2, §12.3). It looks at the
// inbox without the sweep, read-only, and runs ForemanEvents — sweep,
// read and consume — only once something is pending: a retry that swept
// every time would sweep the store five times a second for as long as a
// chat stays attached. What only the sweep would add is seen by the
// poll's next first ask or the engine's own sweep tick.
func (e *Engine) ForemanEventsAgain(ctx context.Context, project int64) (ForemanInbox, error) {
	var pending bool
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		inbox, err := pendingInboxTx(tx, project)
		if err != nil {
			return err
		}
		pending = !inbox.Empty()
		return nil
	})
	if err != nil || !pending {
		return ForemanInbox{}, err
	}
	return e.ForemanEvents(ctx, project)
}

// HoldTokenScope resolves the secret of an attach hold's foreman token to
// the project and hold it was minted for: what the API's authentication
// asks about a bearer secret the token file does not know, beside the
// lease tokens. ok is false for a secret nobody minted or one past its
// expiry — the expiry is checked here, at authentication time, so a token
// dies with its hold even before the sweep has expired the row.
func (e *Engine) HoldTokenScope(ctx context.Context, secret string) (project, hold int64, ok bool, err error) {
	err = e.store.View(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT project_id, hold_id FROM hold_tokens
			WHERE token_hash = ? AND expires_at > ?`, hashToken(secret), fmtTime(e.cfg.Now())).
			Scan(&project, &hold)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // unknown or expired: not an error, just not ours
		}
		if err != nil {
			return fmt.Errorf("read the hold token: %w", err)
		}
		ok = true
		return nil
	})
	if err != nil {
		return 0, 0, false, err
	}
	return project, hold, ok, nil
}

// expireAttachHoldTx settles one hold the sweep found expired (§4.2 item
// 1): the rows its opening prompt delivered return to pending without
// counting an attempt — a dead terminal is not a failed answer — the
// token is revoked, and the wake is re-evaluated for what the hold never
// read. The hold itself is marked expired, kept for the record.
func (e *Engine) expireAttachHoldTx(tx *sql.Tx, holdID, project int64, now time.Time) error {
	if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE hold_id = ? AND state = ?`,
		inboxPending, holdID, inboxDelivered); err != nil {
		return fmt.Errorf("return the inbox delivered to hold %d: %w", holdID, err)
	}
	if _, err := tx.Exec("DELETE FROM hold_tokens WHERE hold_id = ?", holdID); err != nil {
		return fmt.Errorf("revoke the hold token of hold %d: %w", holdID, err)
	}
	if _, err := tx.Exec("UPDATE attach_holds SET state = 'expired' WHERE id = ?", holdID); err != nil {
		return fmt.Errorf("expire attach hold %d: %w", holdID, err)
	}
	if _, err := appendEventTx(tx, evForemanAttachExpired, project, 0, 0, eventPayload{Hold: holdID}, now); err != nil {
		return err
	}
	return e.wakeForemanTx(tx, project, now)
}
