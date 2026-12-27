package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// The reasons an agent is broken (§8 "Health"). The runner-stale one is
// the only one the runner's return clears, and repeated failures the only
// one a probe clears; auth, a rejected model, a refused setting and an
// outdated Claude Code wait for the user's reset. A rejected model's
// reason carries the provider's words after the constant; a refused
// setting's is settingReason and an outdated CLI's is cliTooOldReason.
const (
	brokenAuth      = "auth"
	brokenModel     = "model rejected"
	brokenFailures  = "repeated failures"
	brokenStale     = "runner stale"
	brokenCLITooOld = "CLI too old"
)

// Shipped defaults of the quota and health settings (§8).
const (
	// defaultLimitCooling is how long a limit with no known reset cools
	// the quota scope: a known reset may name hours, an unknown one is
	// retried sooner.
	defaultLimitCooling = 30 * time.Minute
	// defaultFailureStreak is how many consecutive failed completions
	// by one agent mark it broken.
	defaultFailureStreak = 2
	// defaultRunnerStale is how long a runner may go unseen before its
	// agents are marked broken.
	defaultRunnerStale = 15 * time.Minute
	// defaultProbeDelay is how long an agent broken by repeated failures
	// waits before its first probe (§8 "Health").
	defaultProbeDelay = 5 * time.Minute
	// defaultProbeMaxDelay caps the growing delay between probes after
	// failed ones (§8 "Health").
	defaultProbeMaxDelay = 1 * time.Hour
)

// ErrorKindPromptTooBig sorts a completion's Error as a prompt the
// agent's CLI could not be started with (§5.2): the CLI takes the prompt
// as a command-line argument, and the system refuses a command of that
// size. The CLI never ran, so the failure is no verdict on the agent and
// never counts toward the failure streak; and the same prompt would meet
// the same limit again, so it is no infrastructure failure: it gets no
// infra backoff and ends an infra streak like any other kind.
const ErrorKindPromptTooBig = "prompt_too_big"

// maxModelReason bounds the provider's words kept in a model-rejected
// agent's reason.
const maxModelReason = 200

// modelReason is the broken reason of an agent whose model the provider
// rejected: the constant, then the error's first line, cut short.
func modelReason(errText string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(errText), "\n")
	if r := []rune(line); len(r) > maxModelReason {
		line = string(r[:maxModelReason])
	}
	if line == "" {
		return brokenModel
	}
	return brokenModel + ": " + line
}

// isModelReason reports whether a broken reason is a rejected model's.
func isModelReason(reason string) bool {
	return reason == brokenModel || strings.HasPrefix(reason, brokenModel+": ")
}

// harnessRefusalPrefix is how the refusal of a whole harness shows in the
// text of its adapter.SettingError: Error() is "unusable setting " + Var +
// ": " + Text, and a harness refused whole is named by its Var
// "harness=<name>", as the dsh adapter's is (§5.2).
const harnessRefusalPrefix = "unusable setting harness="

// settingReason is the broken reason of an agent whose adapter refused a
// setting (adapter.SettingError): the error on one line, whole, then the
// one command that brings the agent back. Two cases. A setting of the
// user's ends "; fix it, then `brigada agents reset <harness>/<model>`".
// A harness refused whole, told by the text beginning with
// harnessRefusalPrefix, has no setting of the user's to fix: its reason
// keeps the adapter's text, the way back first, and ends by saying the
// agent stays out of rotation until brigada can isolate the harness, then
// the same reset command. In both the backticked command is the very last
// thing in the string, and internal/notify's banner keeps the ending
// whole from its marker.
func settingReason(errText, harness, model string) string {
	text := foldSpace(errText)
	if strings.HasPrefix(text, harnessRefusalPrefix) {
		return text + "; the agent stays out of rotation until brigada can isolate this harness; once one exists, bring it back with `brigada agents reset " + harness + "/" + model + "`"
	}
	return text + "; fix it, then `brigada agents reset " + harness + "/" + model + "`"
}

// cliTooOldReason is the broken reason of an agent whose Claude Code is
// older than --tools: the constant, brigada's own words, then the reset.
func cliTooOldReason(harness, model string) string {
	return brokenCLITooOld + ": Claude Code has no `--tools`, which limits a turn's tools; update it, then `brigada agents reset " + harness + "/" + model + "`"
}

func isCLITooOldReason(reason string) bool {
	return strings.HasPrefix(reason, brokenCLITooOld+": ")
}

// ErrNoAgent is the reset's refusal when no registered agent matches
// the harness and model named.
var ErrNoAgent = errors.New("no such agent")

// agentOutcomeTx keeps the quota and health states (§8) from what a
// job completion of any kind shows — work, fix, review or foreman: a
// limit cools its quota scope or one model line in it, an auth error, a
// rejected model, a refused setting, an outdated CLI or a streak of failures
// marks the agent broken. A job that ran
// on no recorded agent, or a completion without an error, changes
// nothing.
func (e *Engine) agentOutcomeTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	if job.AgentID == 0 || c.Error == "" {
		return nil
	}
	switch c.ErrorKind {
	case "limit":
		// A limit is quota, not health: it never counts toward the
		// failure streak. Any job's limit cools the quota scope it ran on,
		// a foreman turn's included (§4.4). A limit naming one model line
		// cools that line plus the failed agent; the scope's other models
		// remain eligible.
		return e.coolAccountTx(tx, job, c, now)
	case "balance":
		// A spent balance is the same quota's permanent face: the account
		// is out of money, and no clock resets that but a top-up. It
		// cools the account like a limit, to the cap rather than a reset
		// time, and the §8 reset lifts it once the account is funded.
		return e.coolBalanceTx(tx, job, now)
	case "auth":
		return e.markBrokenTx(tx, job, job.AgentID, brokenAuth, now)
	case string(adapter.ErrModel):
		return e.markBrokenTx(tx, job, job.AgentID, modelReason(c.Error), now)
	case string(adapter.ErrSetting), string(adapter.ErrCLITooOld):
		var harness, model string
		err := tx.QueryRow("SELECT harness, model FROM agents WHERE id = ?", job.AgentID).Scan(&harness, &model)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read agent %d: %w", job.AgentID, err)
		}
		if c.ErrorKind == string(adapter.ErrCLITooOld) {
			return e.markBrokenTx(tx, job, job.AgentID, cliTooOldReason(harness, model), now)
		}
		return e.markBrokenTx(tx, job, job.AgentID, settingReason(c.Error, harness, model), now)
	case ErrorKindSetup, ErrorKindInfra, ErrorKindPublish, ErrorKindBranchGuard, ErrorKindCheckEnv, ErrorKindPromptTooBig, string(adapter.ErrResumeFailed):
		// The environment or the runner's own plumbing failed, not the
		// agent (§5.7, §5.1), the runner's push of a sound run's branch
		// did (§5.4), the branch guard refused what the worker left
		// (§5.2), the check could not run on what the worker finished
		// (§5.5), the prompt was too big to start the CLI with (§5.2),
		// or the CLI no longer knows the session the job resumed
		// (§5.6): the failure is neither quota nor health, and never
		// counts toward the streak.
		return nil
	}
	// The agent's last N completions all failed, the one just written
	// included. The jobs table is the count: terminal done, failed and
	// stalled jobs on the agent, newest first — less the failures that
	// are not the agent's health: setup and infra (the environment), a
	// publish failure (the runner's push of a sound run's branch, §5.4),
	// a branch guard refusal (§5.2), a check that could not run (§5.5), a
	// prompt too big to start the CLI
	// with (§5.2), a resume the CLI refused as unknown (§5.6) and a
	// limit or a spent balance (quota), each of which sits between real
	// failures without padding or masking them.
	n := e.cfg.FailureStreak
	rows, err := tx.Query(`SELECT status FROM jobs
		WHERE agent_id = ? AND status IN ('done', 'failed', 'stalled')
		AND NOT (status = 'failed' AND (result LIKE '%"error":"setup failed%' OR error_kind IN (?, ?, ?, ?, ?, ?, ?, ?)))
		ORDER BY updated_at DESC, id DESC LIMIT ?`, job.AgentID, ErrorKindInfra, ErrorKindPublish, ErrorKindBranchGuard, ErrorKindCheckEnv, ErrorKindPromptTooBig, string(adapter.ErrResumeFailed), string(adapter.ErrLimit), string(adapter.ErrBalance), n)
	if err != nil {
		return fmt.Errorf("count the failures of agent %d: %w", job.AgentID, err)
	}
	defer rows.Close()
	seen, failed := 0, 0
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			return fmt.Errorf("count the failures of agent %d: %w", job.AgentID, err)
		}
		seen++
		if status == statusFailed {
			failed++
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("count the failures of agent %d: %w", job.AgentID, err)
	}
	rows.Close()
	if seen < n || failed < n {
		return nil
	}
	return e.markBrokenTx(tx, job, job.AgentID, brokenFailures, now)
}

// limitResetCap bounds how far a completion's reset time may cool the
// quota scope: a window further out than eight days is a suspicious parse,
// not a quota window (§8), and cools no longer than the cap.
const limitResetCap = 8 * 24 * time.Hour

// cappedReset reads a completion's reset time: known is false when the
// time does not parse or has passed, and a time further out than the
// cap is brought back to it, so one suspect parse never holds an agent,
// a role or the foreman past eight days.
func cappedReset(c Completion, now time.Time) (t time.Time, known bool) {
	at, err := time.Parse(time.RFC3339, c.LimitUntil)
	if err != nil || !at.After(now) {
		return time.Time{}, false
	}
	if at.Sub(now) > limitResetCap {
		at = now.Add(limitResetCap)
	}
	return at, true
}

// coolAccountTx cools the failed job's agent's quota scope, or only the
// known model line its completion names plus the failed agent (§8 "Quota"):
// until the completion's reset time when it lies ahead, else now plus the
// configured default. A reset beyond eight days out is suspect and capped.
func (e *Engine) coolAccountTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	until := now.Add(e.cfg.LimitCooling)
	if t, known := cappedReset(c, now); known {
		until = t
	}
	return e.coolUntilTx(tx, job, until, adapter.QuotaModelLine(c.LimitModel), now)
}

// coolBalanceTx cools the quota scope of a spent balance (§8 "Quota"):
// the provider refused payment, and no clock resolves that but a top-up,
// so the window is the cap itself — long enough to keep the dispatcher
// off the scope until the §8 reset lifts it once the account is funded
// again. A reset time the completion carried anyway is not honored: an
// empty account stays empty past any clock.
func (e *Engine) coolBalanceTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	return e.coolUntilTx(tx, job, now.Add(limitResetCap), "", now)
}

// coolUntilTx stamps cooling_until on agents sharing the failed job's
// agent's quota scope (§8 "Quota"): the scope when it has one, the account
// label otherwise — an old agent with no scope shares its quota with its
// account, as it always did. A model line narrows that to the line's agents,
// with the failed agent always included; an empty or unknown line means the
// whole scope. An agent with neither scope nor account cools alone. A later
// deadline already standing keeps its own model mark. A deadline this call
// moves takes this call's mark, empty for the whole scope. One plain event
// names the pool, model line and deadline; no inbox, no wake.
func (e *Engine) coolUntilTx(tx *sql.Tx, job *jobRow, until time.Time, modelLine string, now time.Time) error {
	var scope, account string
	if err := tx.QueryRow("SELECT quota_scope, account FROM agents WHERE id = ?", job.AgentID).Scan(&scope, &account); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read the quota scope of agent %d: %w", job.AgentID, err)
	}
	key := scope
	if key == "" {
		key = account
	}
	query := "SELECT id, model FROM agents WHERE "
	args := []any{}
	if key == "" {
		query += "id = ?"
		args = append(args, job.AgentID)
	} else {
		query += "(CASE WHEN quota_scope <> '' THEN quota_scope ELSE account END) = ?"
		args = append(args, key)
	}
	rows, err := tx.Query(query+" ORDER BY id", args...)
	if err != nil {
		return fmt.Errorf("list quota scope %q: %w", key, err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		var model string
		if err := rows.Scan(&id, &model); err != nil {
			rows.Close()
			return fmt.Errorf("list quota scope %q: %w", key, err)
		}
		if modelLine == "" || id == job.AgentID || adapter.QuotaModelLine(model) == modelLine {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list quota scope %q: %w", key, err)
	}
	rows.Close()

	untilStr := fmtTime(until)
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE agents SET cooling_until = ?, cooling_model = ?, updated_at = ?
			WHERE id = ? AND (cooling_until IS NULL OR cooling_until < ?)`,
			untilStr, modelLine, fmtTime(now), id, untilStr); err != nil {
			return fmt.Errorf("cool agent %d in quota scope %q: %w", id, key, err)
		}
	}
	_, err = appendEventTx(tx, evAgentCooling, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Account: account, QuotaScope: scope, CoolingModel: modelLine, Until: untilStr}, now)
	return err
}

// markBrokenTx marks the agent broken with reason (§8 "Health") and
// appends the plain event. An agent already broken for a lasting reason
// stays as it is; one broken only for a stale runner takes a lasting
// reason over, so the runner's return does not clear what the agent's
// own failures earned. A failure streak also schedules the probe that
// may bring the agent back by itself (§8 "Health"): the first probe is
// ProbeDelay out, and the schedule stays empty for auth, rejected-model,
// refused-setting, outdated-CLI and stale reasons, which never probe.
func (e *Engine) markBrokenTx(tx *sql.Tx, job *jobRow, agent int64, reason string, now time.Time) error {
	var harness, model, health, why string
	if err := tx.QueryRow("SELECT harness, model, health, health_reason FROM agents WHERE id = ?", agent).
		Scan(&harness, &model, &health, &why); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read agent %d: %w", agent, err)
	}
	if health == quotaBroken && (why != brokenStale || reason == brokenStale) {
		return nil
	}
	probeAt := ""
	probeDelay := 0
	if reason == brokenFailures {
		probeAt = fmtTime(now.Add(e.cfg.ProbeDelay))
		probeDelay = int(e.cfg.ProbeDelay / time.Second)
	}
	if _, err := tx.Exec("UPDATE agents SET health = 'broken', health_reason = ?, probe_at = ?, probe_delay = ?, updated_at = ? WHERE id = ?",
		reason, probeAt, probeDelay, fmtTime(now), agent); err != nil {
		return fmt.Errorf("mark agent %d broken: %w", agent, err)
	}
	var project, task, jobID int64
	if job != nil {
		project, task, jobID = job.ProjectID, job.TaskID, job.ID
	}
	_, err := appendEventTx(tx, evAgentBroken, project, task, jobID,
		eventPayload{Agent: agent, Harness: harness, Model: model, Reason: reason}, now)
	return err
}

// sweepStaleRunnersTx marks the agents of every runner unseen past the
// stale window broken("runner stale") (§8 "Health"). A runner's
// last_seen_at is its register, lease poll or heartbeat; one that never
// recorded a sighting is left alone.
func (e *Engine) sweepStaleRunnersTx(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query(`SELECT a.id FROM agents a JOIN runners r ON r.id = a.runner_id
		WHERE a.health = 'ready' AND r.last_seen_at IS NOT NULL AND r.last_seen_at <= ?
		ORDER BY a.id`, fmtTime(now.Add(-e.cfg.RunnerStale)))
	if err != nil {
		return fmt.Errorf("sweep stale runners: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("sweep stale runners: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("sweep stale runners: %w", err)
	}
	rows.Close()
	for _, id := range ids {
		if err := e.markBrokenTx(tx, nil, id, brokenStale, now); err != nil {
			return err
		}
	}
	return nil
}

// runnerSeenTx records that the runner is here (§8 "Health"): its
// last_seen_at moves to now, and its agents broken only for a stale
// runner come back — the runner is back. Auth and repeated-failure
// broken stay, and so does cooling: quota is real until it resets.
// Callers run it before the sweep, so a runner that is polling is never
// swept as stale by its own call.
func (e *Engine) runnerSeenTx(tx *sql.Tx, runner int64, now time.Time) error {
	if _, err := tx.Exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", fmtTime(now), runner); err != nil {
		return fmt.Errorf("touch runner %d: %w", runner, err)
	}
	rows, err := tx.Query(`SELECT id, harness, model FROM agents
		WHERE runner_id = ? AND health = 'broken' AND health_reason = ? ORDER BY id`, runner, brokenStale)
	if err != nil {
		return fmt.Errorf("list the stale agents of runner %d: %w", runner, err)
	}
	type back struct {
		id             int64
		harness, model string
	}
	var agents []back
	for rows.Next() {
		var b back
		if err := rows.Scan(&b.id, &b.harness, &b.model); err != nil {
			rows.Close()
			return fmt.Errorf("list the stale agents of runner %d: %w", runner, err)
		}
		agents = append(agents, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list the stale agents of runner %d: %w", runner, err)
	}
	rows.Close()
	for _, b := range agents {
		if _, err := tx.Exec("UPDATE agents SET health = 'ready', health_reason = '', updated_at = ? WHERE id = ?",
			fmtTime(now), b.id); err != nil {
			return fmt.Errorf("clear the stale mark of agent %d: %w", b.id, err)
		}
		if _, err := appendEventTx(tx, evAgentRecovered, 0, 0, 0,
			eventPayload{Agent: b.id, Harness: b.harness, Model: b.model, Reason: brokenStale}, now); err != nil {
			return err
		}
	}
	return nil
}

// ResetAgents clears broken and cooling (§8: "or the user resets it")
// for the agents named by harness and model. The user's handle is the
// pair `brigada status` and `brigada stats` print, not an id: a model
// name shared by several runners resets all of them, which is what a
// user fixing one login or waiting out one quota means. Cooling is
// cleared on the matching agents only — their account siblings keep
// theirs until they reset or lapse. One plain event; ErrNoAgent when
// nothing matches. It returns how many agents matched.
func (e *Engine) ResetAgents(ctx context.Context, harness, model string) (int, error) {
	if harness == "" || model == "" {
		return 0, fmt.Errorf("reset agents: %w: harness and model are required", ErrNoAgent)
	}
	var n int
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE agents SET health = 'ready', health_reason = '', cooling_until = NULL, cooling_model = '',
			probe_at = '', probe_delay = 0, updated_at = ?
			WHERE harness = ? AND model = ?`, fmtTime(now), harness, model)
		if err != nil {
			return fmt.Errorf("reset agents: %w", err)
		}
		// The reset lifts the class-scoped reliability cooldowns too
		// (§8): the user's handle clears every cooling the agent holds.
		if _, err := tx.Exec(`DELETE FROM class_cooldown WHERE agent_id IN
			(SELECT id FROM agents WHERE harness = ? AND model = ?)`, harness, model); err != nil {
			return fmt.Errorf("reset the class cooldowns: %w", err)
		}
		cnt, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reset agents: rows: %w", err)
		}
		if cnt == 0 {
			return fmt.Errorf("reset agents: %w: %s/%s", ErrNoAgent, harness, model)
		}
		n = int(cnt)
		_, err = appendEventTx(tx, evAgentReset, 0, 0, 0,
			eventPayload{Harness: harness, Model: model, Count: cnt}, now)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Probe is one agent a runner should probe (§8 "Health"): a
// failure-broken agent whose next probe is due. The runner runs the
// agent's cheap CLI probe and reports whether it passed.
type Probe struct {
	AgentID int64  `json:"agent_id"`
	Adapter string `json:"adapter"`
	Harness string `json:"harness"`
	Model   string `json:"model"`
}

// DueProbes lists the runner's agents broken by repeated failures whose
// next probe is due (§8 "Health"), for the runner to probe and report.
// An agent that waits for the user's reset (auth, a rejected model, a
// refused setting, an outdated CLI) is never listed, and neither is a failure-broken one whose probe time has not
// arrived.
func (e *Engine) DueProbes(ctx context.Context, runner int64) ([]Probe, error) {
	var out []Probe
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, adapter, harness, model FROM agents
			WHERE runner_id = ? AND health = 'broken' AND health_reason = ?
			AND probe_at <> '' AND probe_at <= ? ORDER BY id`,
			runner, brokenFailures, fmtTime(e.cfg.Now()))
		if err != nil {
			return fmt.Errorf("list the probes of runner %d: %w", runner, err)
		}
		defer rows.Close()
		for rows.Next() {
			var p Probe
			if err := rows.Scan(&p.AgentID, &p.Adapter, &p.Harness, &p.Model); err != nil {
				return fmt.Errorf("list the probes of runner %d: %w", runner, err)
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReportProbe delivers one probe's result (§8 "Health"). A passing
// probe clears the broken state with a recovered event; a failing one
// grows the delay to the next probe — doubled, capped at ProbeMaxDelay —
// and one plain event names the next attempt. A report for an agent that
// is not this runner's, or not broken by repeated failures (an
// auth-broken agent, or one already reset), changes nothing.
func (e *Engine) ReportProbe(ctx context.Context, runner, agent int64, ok bool) error {
	return e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var owner int64
		var harness, model, health, reason string
		var probeDelay int
		if err := tx.QueryRow(`SELECT runner_id, harness, model, health, health_reason, probe_delay
			FROM agents WHERE id = ?`, agent).
			Scan(&owner, &harness, &model, &health, &reason, &probeDelay); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("report probe: %w", ErrNoAgent)
			}
			return fmt.Errorf("read agent %d: %w", agent, err)
		}
		if owner != runner || health != quotaBroken || reason != brokenFailures {
			return nil // not this runner's, or not a failure-broken agent: nothing to say
		}
		if ok {
			if _, err := tx.Exec(`UPDATE agents SET health = 'ready', health_reason = '',
				probe_at = '', probe_delay = 0, updated_at = ? WHERE id = ?`, fmtTime(now), agent); err != nil {
				return fmt.Errorf("clear agent %d: %w", agent, err)
			}
			_, err := appendEventTx(tx, evAgentRecovered, 0, 0, 0,
				eventPayload{Agent: agent, Harness: harness, Model: model, Reason: brokenFailures}, now)
			return err
		}
		delay := time.Duration(probeDelay) * time.Second
		if delay <= 0 {
			delay = e.cfg.ProbeDelay
		}
		delay *= 2
		if delay > e.cfg.ProbeMaxDelay {
			delay = e.cfg.ProbeMaxDelay
		}
		next := fmtTime(now.Add(delay))
		if _, err := tx.Exec("UPDATE agents SET probe_at = ?, probe_delay = ?, updated_at = ? WHERE id = ?",
			next, int(delay/time.Second), fmtTime(now), agent); err != nil {
			return fmt.Errorf("reschedule the probe of agent %d: %w", agent, err)
		}
		_, err := appendEventTx(tx, evAgentProbeFailed, 0, 0, 0,
			eventPayload{Agent: agent, Harness: harness, Model: model, Until: next}, now)
		return err
	})
}

// CoolingAgent is one agent the dispatcher is holding back for quota
// (§8, §10): it shows in status next to the running jobs, but not in
// the needs-you queue — cooling waits for a clock, not a person.
type CoolingAgent struct {
	ID      int64  `json:"id"`
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Account string `json:"account"`
	// QuotaScope is the pool the cooling spans; empty when the agent has
	// none and cools with its account.
	QuotaScope string `json:"quota_scope,omitempty"`
	// CoolingModel is the one model line cooling in the pool, empty for all.
	CoolingModel string `json:"cooling_model,omitempty"`
	Until        string `json:"until"`
}

// statusCoolingTx lists the agents cooling at now that are not broken
// (a broken agent is in the needs-you queue instead).
func statusCoolingTx(tx *sql.Tx, now time.Time) ([]CoolingAgent, error) {
	rows, err := tx.Query(`SELECT id, harness, model, account, quota_scope, cooling_model, cooling_until FROM agents
		WHERE health = 'ready' AND cooling_until > ? ORDER BY id`, fmtTime(now))
	if err != nil {
		return nil, fmt.Errorf("list the cooling agents: %w", err)
	}
	defer rows.Close()
	out := []CoolingAgent{}
	for rows.Next() {
		var a CoolingAgent
		if err := rows.Scan(&a.ID, &a.Harness, &a.Model, &a.Account, &a.QuotaScope, &a.CoolingModel, &a.Until); err != nil {
			return nil, fmt.Errorf("list the cooling agents: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
