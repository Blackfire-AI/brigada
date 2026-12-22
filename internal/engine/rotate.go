package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// defaultForemanRotateTokens is foreman_rotate_tokens' default (§4.2): a
// resumed foreman session rereads its whole context every turn, so past
// this many input tokens on one turn the next one starts fresh.
const defaultForemanRotateTokens = 400000

// The digest's bounds (§4.2): a fresh session's first prompt says where
// the project stands in about 3k tokens at most, and a list cut short
// says how much it left out. digestMaxBytes bounds the plans list, the
// needs-you list and the history together; the rotation line comes before
// them and is not counted in it.
const (
	digestMaxPlans     = 8
	digestMaxTasks     = 20 // per plan
	digestMaxNeedsYou  = 10
	digestHistoryItems = 10
	digestLineLimit    = 160
	digestMaxBytes     = 10000
)

// foremanRotateTokensTx reads the project's rotation threshold: the
// setting when it is present, 0 included (never rotate), else the
// default.
func foremanRotateTokensTx(tx *sql.Tx, project int64) (int64, error) {
	var raw string
	if err := tx.QueryRow("SELECT settings FROM projects WHERE id = ?", project).Scan(&raw); err != nil {
		return 0, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	if raw != "" {
		var present map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &present); err != nil {
			return 0, fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
		if v, has := present[SettingForemanRotateTokens]; has {
			if n, ok := rawInt(v); ok {
				return int64(n), nil
			}
		}
	}
	return defaultForemanRotateTokens, nil
}

// rotateForemanSessionTx starts the foreman's session over when it grew
// too large (§4.2): the last finished turn of the current generation
// read more input tokens (input plus cached) than the project's
// foreman_rotate_tokens. It is the harness switch's move — the key's
// session id cleared and the generation bumped, so a turn leased under
// the old one never writes its session back — with an event saying why.
// The input count is the adapter's, which includes cached reads.
// Never while a turn is live or a chat is attached, never on unknown
// usage, never with the setting at 0. Reports whether it rotated.
func (e *Engine) rotateForemanSessionTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	return rotateSessionTx(tx, foremanSession(e.cfg.Review.Family, project, ForemanInbox{}), now)
}

// foremanDigestDueTx reports whether the foreman's next prompt opens a
// fresh session (§4.2): no turn or chat has left a session id on the
// key, whether a rotation, a harness switch, a crash or a cleared id
// took it. Once one has, the session holds what the digest said, and
// later turns do not repeat it — unless the CLI refuses the stored id,
// when the lease's second prompt brings the digest to the fresh rerun.
func foremanDigestDueTx(tx *sql.Tx, project int64) (bool, error) {
	return sessionDigestDueTx(tx, foremanSession("", project, ForemanInbox{}))
}

// freshForemanPromptTx composes a foreman turn's prompt with the digest
// from the inbox rows it carries: at the lease for a turn that resumes a
// session (the runner's fallback when the CLI refuses the id), and for a
// queued turn recomposed after a harness switch.
func (e *Engine) freshForemanPromptTx(tx *sql.Tx, project int64, inbox ForemanInbox, now time.Time) (string, error) {
	return composeForemanPromptTx(tx, e.cfg.Review.Family, project, inbox, true, now)
}

// foremanPromptTx composes a foreman prompt, a headless turn's or an
// attach's opening one (§4.2): the contract, the foreman's own role
// text — resolved from the store per turn (§5.9), never a text in the
// binary, so a not-configured role runs on the contract alone, after the
// running binary's base when instructions_base names default for it — then
// the wake template with the inbox, and, on a fresh session's first
// turn, the digest.
func foremanPromptTx(tx *sql.Tx, reviewFamily string, project int64, inbox ForemanInbox, now time.Time) (string, error) {
	due, err := foremanDigestDueTx(tx, project)
	if err != nil {
		return "", err
	}
	return composeForemanPromptTx(tx, reviewFamily, project, inbox, due, now)
}

// composeForemanPromptTx is foremanPromptTx with the digest's presence
// decided by the caller: fresh says the turn opens a session.
func composeForemanPromptTx(tx *sql.Tx, reviewFamily string, project int64, inbox ForemanInbox, fresh bool, now time.Time) (string, error) {
	digest := ""
	if fresh {
		var err error
		if digest, err = foremanDigestTx(tx, reviewFamily, project, now); err != nil {
			return "", err
		}
	}
	text, err := storedRoleTextTx(tx, project, RoleForeman)
	if err != nil {
		return "", err
	}
	base, err := roleBaseTx(tx, project, RoleForeman)
	if err != nil {
		return "", err
	}
	heads, err := landHeadsTx(tx, project)
	if err != nil {
		return "", err
	}
	return foreman.ComposePromptWaiting(baseText(base), text, digest, inbox.Events, inbox.UserMessages, inbox.Waiting) + foreman.LandHeadsNote(heads), nil
}

// foremanDigestTx writes the digest a fresh session starts from (§4.2):
// the plans that are active, reviewing, parked for the foreman or await
// approval with their tasks' states, the needs-you queue with its
// reasons, and the newest history events. Every list is bounded and says
// how much it left out, and the plans, needs-you and history lines are cut
// at digestMaxBytes.
func foremanDigestTx(tx *sql.Tx, reviewFamily string, project int64, now time.Time) (string, error) {
	var lines []string
	add := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	title := func(s string) string { return oneLine(s, digestLineLimit) }

	// The rotation line opens the digest only when the latest rotation
	// opened the current generation: a session fresh for any other
	// reason says nothing of a rotation.
	rotated, err := sessionRotatedTx(tx, foremanSession("", project, ForemanInbox{}))
	if err != nil {
		return "", err
	}
	if rotated {
		var payload string
		if err := tx.QueryRow(`SELECT payload FROM events WHERE kind = ? AND project_id = ? ORDER BY id DESC LIMIT 1`,
			evForemanSessionRotated, project).Scan(&payload); err != nil {
			return "", fmt.Errorf("read the last foreman rotation of project %d: %w", project, err)
		}
		var p eventPayload
		if json.Unmarshal([]byte(payload), &p) == nil {
			add("The previous session was rotated: its last turn read %d input tokens, over foreman_rotate_tokens %d.", p.Tokens, p.Threshold)
		}
	}

	type plan struct {
		id           int64
		title, state string
	}
	rows, err := tx.Query(`SELECT id, title, state FROM plans WHERE project_id = ? AND state IN ('active', 'reviewing', 'needs_foreman', 'pending_approval') ORDER BY id`, project)
	if err != nil {
		return "", fmt.Errorf("list the digest plans of project %d: %w", project, err)
	}
	var plans []plan
	for rows.Next() {
		var p plan
		if err := rows.Scan(&p.id, &p.title, &p.state); err != nil {
			rows.Close()
			return "", fmt.Errorf("list the digest plans of project %d: %w", project, err)
		}
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("list the digest plans of project %d: %w", project, err)
	}
	rows.Close()
	head := len(lines)
	add("")
	add("Plans active, reviewing, parked or awaiting approval: %d", len(plans))
	for i, p := range plans {
		if i == digestMaxPlans {
			add("- %d more plans omitted", len(plans)-digestMaxPlans)
			break
		}
		add("- plan %d %q: %s", p.id, title(p.title), p.state)
		tasks, err := statusPlanTasksTx(tx, p.id, now)
		if err != nil {
			return "", err
		}
		for j, t := range tasks {
			if j == digestMaxTasks {
				add("  - %d more tasks omitted", len(tasks)-digestMaxTasks)
				break
			}
			line := fmt.Sprintf("  - task %d %q: %s", t.ID, title(t.Title), t.State)
			// A done implement task carries its landing state (§7.1): a
			// task done and not landed must read differently from a
			// landed one.
			if label := t.LandedLabel(); label != "" {
				line += ", " + label
			}
			add("%s", line)
		}
	}

	needs, err := statusNeedsYouTx(tx, reviewFamily, project, now)
	if err != nil {
		return "", err
	}
	add("")
	add("Needs you: %d", len(needs))
	for i, n := range needs {
		if i == digestMaxNeedsYou {
			add("- %d more entries omitted", len(needs)-digestMaxNeedsYou)
			break
		}
		line := fmt.Sprintf("- %s %d %q: %s", n.Kind, n.ID, title(n.Title), n.State)
		if n.Reason != "" {
			line += ": " + title(n.Reason)
		}
		add("%s", line)
	}

	erows, err := tx.Query(`SELECT kind, COALESCE(task_id, 0), payload, created_at FROM events
		WHERE project_id = ? ORDER BY id DESC LIMIT ?`, project, digestHistoryItems)
	if err != nil {
		return "", fmt.Errorf("read the digest history of project %d: %w", project, err)
	}
	var recent []string
	for erows.Next() {
		var kind, payload, at string
		var task int64
		if err := erows.Scan(&kind, &task, &payload, &at); err != nil {
			erows.Close()
			return "", fmt.Errorf("read the digest history of project %d: %w", project, err)
		}
		line := at + " " + kind
		if task != 0 {
			line += fmt.Sprintf(" task %d", task)
		}
		if text := wakeEventText(kind, payload); text != kind {
			line += ": " + text
		} else if kind == evTaskChangedNeverLands {
			var p eventPayload
			if json.Unmarshal([]byte(payload), &p) == nil {
				line += ": " + ChangedNeverLandsText(task, p.Class, p.Count, p.Branch)
			}
		}
		recent = append(recent, "- "+oneLine(line, digestLineLimit))
	}
	if err := erows.Err(); err != nil {
		erows.Close()
		return "", fmt.Errorf("read the digest history of project %d: %w", project, err)
	}
	erows.Close()
	add("")
	add("Latest history, newest last (%d events):", len(recent))
	for i := len(recent) - 1; i >= 0; i-- {
		add("%s", recent[i])
	}
	return boundDigest(lines[:head], lines[head:]), nil
}

// boundDigest joins the digest's lines: the head — the rotation line —
// whole, then the rest in whole lines up to digestMaxBytes counted from the
// rest alone, saying how many it cut.
func boundDigest(head, lines []string) string {
	var b strings.Builder
	for _, l := range head {
		b.WriteString(l)
		b.WriteString("\n")
	}
	start := b.Len()
	for i, l := range lines {
		if b.Len()-start+len(l)+1 > digestMaxBytes-80 {
			fmt.Fprintf(&b, "(%d more lines omitted; call status and history)\n", len(lines)-i)
			break
		}
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String()
}
