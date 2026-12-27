package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/foreman"
	"github.com/Blackfire-AI/brigada/internal/turn"
)

// The foreman inbox's states (§4.2): pending while no turn has carried
// the event, delivered once a foreman turn was woken with it, consumed
// when a turn completed done having carried it.
const (
	inboxPending   = "pending"
	inboxDelivered = "delivered"
	inboxConsumed  = "consumed"
)

// foremanWakeStallThreshold is how many failing turns may carry one
// event before the engine stops re-delivering it (§4.2): the count is
// per row, so an event that arrives mid-run keeps the wake answering it,
// and the events that stalled stay pending for a person to read in
// `brigada status`.
const foremanWakeStallThreshold = 3

// inboxEventTx appends one judgment event and its inbox row together
// (§4.2): the event is the log's record, the row what a wake delivers.
func inboxEventTx(tx *sql.Tx, kind string, project, task, job int64, payload eventPayload, now time.Time) error {
	id, err := appendEventTx(tx, kind, project, task, job, payload, now)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, ?)`,
		id, project, inboxPending); err != nil {
		return fmt.Errorf("inbox the %s event: %w", kind, err)
	}
	return nil
}

// WakeOutcome is what one wake evaluation did (§4.2): woke a turn, or
// why the pending inbox stays pending. `brigada ask` reports it, so a
// user message never queues in silence (§4.2 item 3).
type WakeOutcome string

const (
	WakeWoken       WakeOutcome = "woken"           // a foreman turn was submitted carrying the inbox
	WakeNothing     WakeOutcome = "nothing_pending" // the inbox was empty
	WakeAttached    WakeOutcome = "attached"        // a person is attached; the session reads the inbox through events
	WakeTurnRunning WakeOutcome = "turn_running"    // a turn is live; its completion re-evaluates
	WakeNoForeman   WakeOutcome = "no_foreman"      // the project names no foreman harness
	WakeStalled     WakeOutcome = "stalled"         // failing turns carried the inbox too often
	WakeBudgetSpent WakeOutcome = "budget_spent"    // the day's wake budget is spent (§4.3)
	WakeDuplicate   WakeOutcome = "duplicate"       // a user message repeating one sent moments ago (§12.1); nothing new was queued
	WakeLimited     WakeOutcome = "limited"         // the foreman hit its subscription limit and has not reset (§4.4)
	// WakePromptTooBig: the foreman's last prompt was too big to start its
	// CLI, and this wake's is not enough shorter (§4.4).
	WakePromptTooBig WakeOutcome = "prompt_too_big"
	WakePaused       WakeOutcome = "paused" // the project's or the engine's dispatch pause holds the wake (§8.3); the events stay pending
)

// ForemanInbox is the foreman's pending inbox as it reaches a session
// (§4.2): the judgment events, rendered as event lines — data — and the
// user's messages (§4.2 item 3), kept apart because they are the one
// input that is a request rather than data (§1.4).
type ForemanInbox struct {
	Events       []string              `json:"events"`
	UserMessages []foreman.UserMessage `json:"user_messages"`
	// Waiting is the engine's line naming the pending rows a bounded
	// prompt left for a later turn (§4.2 item 2). It is composed into
	// wake and attach prompts, never returned by `events`.
	Waiting string `json:"-"`
}

// Empty reports whether the inbox holds nothing at all.
func (in ForemanInbox) Empty() bool {
	return len(in.Events) == 0 && len(in.UserMessages) == 0
}

// wakeForemanTx evaluates one wake for the project, its outcome left to
// wakeOutcomeTx's callers that report it. Once the wake has settled, the
// parked tasks the foreman will not handle are named (§10): the park
// that raised the wake no longer notifies on its own, so a task no turn
// carries is announced here, once per park.
func (e *Engine) wakeForemanTx(tx *sql.Tx, project int64, now time.Time) error {
	_, err := e.wakeOutcomeTx(tx, project, now)
	// Background events must not resurrect a removed project or break a sweep.
	if errors.Is(err, ErrProjectArchived) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.announceUnattendedTx(tx, project, now)
}

// wakeOutcomeTx evaluates one wake for the project (§4.2 item 2, §4.3):
// with pending inbox rows, a foreman harness, no live turn on the key, a
// run of failed turns that has not stalled, and a wake budget with room,
// it submits a foreman turn carrying every pending event verbatim and
// marks them delivered to that job. Anything that says no — no harness,
// a live turn, the limit, a prompt too big, the stall, the budget — leaves the events pending; a live
// turn's completion re-evaluates, and `brigada status` shows the parked
// tasks either way.
func (e *Engine) wakeOutcomeTx(tx *sql.Tx, project int64, now time.Time) (WakeOutcome, error) {
	if err := activeProjectTx(tx, project); err != nil {
		return "", err
	}
	var pending int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM foreman_inbox WHERE project_id = ? AND state = ?`,
		project, inboxPending).Scan(&pending); err != nil {
		return "", fmt.Errorf("read the foreman inbox of project %d: %w", project, err)
	}
	if pending == 0 {
		return WakeNothing, nil
	}
	// The dispatch pause (§8.3): while the project's own or the engine's
	// pause stands, no headless turn is submitted for judgment events —
	// they stay pending in the inbox for the resume evaluation, which
	// runs when neither scope pauses the project any longer. A user
	// message is the exception (§4.2 item 3): the user asking in person
	// is as attended as a chat, so a wake that carries one submits its
	// turn, and the lease gate lets that turn run under the pause too.
	paused, perr := scopePausedTx(tx, project)
	if perr != nil {
		return "", perr
	}
	if paused {
		carriesUser, err := pendingUserMessagesTx(tx, project)
		if err != nil {
			return "", err
		}
		if carriesUser == 0 {
			return WakePaused, nil
		}
	}
	// An attached chat holds the foreman (§4.2 item 1): while a hold
	// lives, no headless turn is submitted — the events wait for the
	// attached session, which reads them through its `events` tool. The
	// sweep at every call's top has already expired what lapsed.
	var held int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM attach_holds WHERE project_id = ? AND role_id IS NULL AND state = 'live' AND expires_at > ?`,
		project, fmtTime(now)).Scan(&held); err != nil {
		return "", fmt.Errorf("read the attach holds of project %d: %w", project, err)
	}
	if held > 0 {
		return WakeAttached, nil
	}
	var harness, model string
	err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", project).
		Scan(&harness, &model)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("no such project %d", project)
	case err != nil:
		return "", fmt.Errorf("read the foreman of project %d: %w", project, err)
	}
	if harness == "" || model == "" {
		// Nobody to wake: the foreman is the user's own choice (§4.1), and
		// a project that never named one keeps its events pending until
		// someone does.
		return WakeNoForeman, nil
	}
	key := fmt.Sprintf("foreman:%d", project)
	live, err := liveJobTx(tx, key)
	if err != nil {
		return "", err
	}
	if live != nil {
		// The turn's completion re-evaluates (§4.2): events that arrived
		// while it ran get the next turn then, not a second job now.
		return WakeTurnRunning, nil
	}
	// A limited foreman is not woken into the same wall (§4.4): the inbox
	// waits for the reset or the user's switch. A reset time that passed
	// is cleared here and the wake goes on.
	limited, _, err := foremanLimitedTx(tx, project, now)
	if err != nil {
		return "", err
	}
	if limited {
		return WakeLimited, nil
	}
	// A prompt too big to start the CLI is not sent again (§4.4): the inbox
	// waits for another pair, or for a prompt that would fit.
	tooBig, err := e.foremanPromptHeldTx(tx, project, now)
	if err != nil {
		return "", err
	}
	if tooBig {
		return WakePromptTooBig, nil
	}
	stalled, err := foremanWakeStalledTx(tx, project)
	if err != nil {
		return "", err
	}
	// A foreman turn that failed on the infrastructure keeps the wake
	// armed (§5.1): the outage is waited out on the infra backoff, so
	// the stall's three attempts do not count it until the run is spent
	// (infraRunSpent). A spent run is the one thing that stops
	// the wake on its own: one needs-you event names the outage (§10)
	// and the events the failing turns carried stay pending like any
	// stalled wake's. A fresh event — one no failing turn has carried —
	// still wakes a turn, so an outage that ends is answered without a
	// person: the turn succeeds and the streak is over. A switch of the
	// pair ends the outage too: the streak starts at it (foremanOutageTx).
	streak, spent, err := foremanOutageTx(tx, project)
	if err != nil {
		return "", err
	}
	if streak > 0 && spent {
		// Named once per episode of the outage, like the stall's own
		// event: the wake a later evaluation would announce again is
		// the one already sitting in the log.
		var lastSpent sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(id) FROM events WHERE kind = ? AND project_id = ?`,
			evForemanOutageSpent, project).Scan(&lastSpent); err != nil {
			return "", fmt.Errorf("read the last outage event of project %d: %w", project, err)
		}
		var woke int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ? AND project_id = ? AND id > ?`,
			evForemanWoken, project, lastSpent.Int64).Scan(&woke); err != nil {
			return "", fmt.Errorf("read the woken events of project %d: %w", project, err)
		}
		if woke > 0 || !lastSpent.Valid {
			if err := recordForemanStopTx(tx, stopOutage, project, 0, eventPayload{Count: int64(streak),
				Reason: infraOutageText("the foreman's turns could not reach their remote"), WindowSeconds: int64(infraRetryWindow / time.Second)}, now); err != nil {
				return "", err
			}
		}
		if stalled {
			return WakeStalled, nil
		}
	} else if stalled && streak > 0 {
		// The last failure was infra and the window still has room:
		// the wake answers, the stall does not count it.
		stalled = false
	}
	if stalled {
		// Named once per episode of failures: the wake a later evaluation
		// would announce again is the one already sitting in the log. A
		// new episode — a fresh event woke another turn since the last
		// stall event — is announced again, so a run that stalls twice is
		// heard of twice.
		var lastStall sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(id) FROM events WHERE kind = ? AND project_id = ?`,
			evForemanWakeStalled, project).Scan(&lastStall); err != nil {
			return "", fmt.Errorf("read the last wake-stalled event of project %d: %w", project, err)
		}
		var woke int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ? AND project_id = ? AND id > ?`,
			evForemanWoken, project, lastStall.Int64).Scan(&woke); err != nil {
			return "", fmt.Errorf("read the woken events of project %d: %w", project, err)
		}
		if woke > 0 {
			if err := recordForemanStopTx(tx, stopStall, project, 0,
				eventPayload{Count: foremanWakeStallThreshold}, now); err != nil {
				return "", err
			}
		}
		return WakeStalled, nil
	}
	// The day's budget counts the project's foreman jobs since UTC
	// midnight — the turns woken by events and a person's manual submits
	// alike (§4.3) — but not a turn woken with a user message. The budget
	// itself is the project's foreman_wakes_per_day setting, else the
	// engine's configured default.
	dayStart, dayEnd := wakeDayBounds(now)
	dayStartText := fmtTime(dayStart)
	wakes, err := countedForemanTurnsTx(tx, project, dayStart)
	if err != nil {
		return "", err
	}
	carriesUser, err := pendingUserMessagesTx(tx, project)
	if err != nil {
		return "", err
	}
	budget, _, err := e.foremanWakeBudgetTx(tx, project)
	if err != nil {
		return "", err
	}
	// A wake that carries a user message is not charged (§4.3, §4.2 item
	// 3): the budget bounds the foreman reacting on its own, and a user
	// asking is as attended as a chat.
	if wakes >= budget && carriesUser == 0 {
		// The budget is spent (§4.3): at most one event says so per
		// project per budget window, carrying the count and the window's
		// end — the notification and the needs-you entry read it (§10) —
		// and the events stay pending for the next day or a raise.
		var spent int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ? AND project_id = ? AND created_at >= ?`,
			evForemanWakeBudgetSpent, project, dayStartText).Scan(&spent); err != nil {
			return "", fmt.Errorf("read the budget-spent events of project %d: %w", project, err)
		}
		if spent == 0 {
			if err := recordForemanStopTx(tx, stopBudget, project, 0,
				eventPayload{Count: int64(budget), Until: fmtTime(dayEnd)}, now); err != nil {
				return "", err
			}
		}
		return WakeBudgetSpent, nil
	}
	inbox, carried, err := selectForemanInboxTx(tx, project)
	if err != nil {
		return "", err
	}
	// A re-wake after a failed turn waits a growing delay before the next
	// turn may be leased (§4.2, issue #46): the network is not up in the
	// seconds after a wake, and an instant re-wake would fail the same
	// way. The delay follows the longest-running pending event — the
	// attempts a failed turn adds (§5.6) — so it grows with consecutive
	// failures and starts over once a done turn consumes its events. A
	// fresh wake (attempts zero) is not delayed.
	var attempts int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(attempts), 0) FROM foreman_inbox WHERE project_id = ? AND state = ?`,
		project, inboxPending).Scan(&attempts); err != nil {
		return "", fmt.Errorf("read the pending inbox attempts of project %d: %w", project, err)
	}
	var notBefore time.Time
	if attempts > 0 {
		notBefore = now.Add(retryDelayFor(int(attempts)))
	}
	if streak > 0 {
		// The re-wake after an infra failure waits the infra backoff
		// (§5.1), not the short table: minutes, so an outage is not
		// hammered every few seconds for hours.
		notBefore = now.Add(infraDelayFor(streak))
	}
	res, err := e.submitForemanTurnTx(tx, project, inbox, notBefore, now)
	if err != nil {
		return "", err
	}
	if res.Answer != AnsCreated {
		// A live turn appeared inside this transaction: its completion
		// re-evaluates, so the events stay pending rather than ride two.
		return WakeTurnRunning, nil
	}
	// hold_id clears with the delivery's move (0014): a row an expired
	// hold returned keeps its hold the way a returned row keeps its job,
	// and the turn that takes it must not carry the dead hold's name.
	// Only the rows the bounded prompt carried are marked delivered; the
	// rest stay pending for the turn this one's end wakes.
	if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ?, job_id = ?, hold_id = NULL WHERE project_id = ? AND state = ?
		AND event_id IN (`+idMarks(carried)+`)`, append([]any{inboxDelivered, res.JobID, project, inboxPending}, idsToAny(carried)...)...); err != nil {
		return "", fmt.Errorf("deliver the inbox of project %d to job %d: %w", project, res.JobID, err)
	}
	if _, err := appendEventTx(tx, evForemanWoken, project, 0, res.JobID,
		eventPayload{Job: res.JobID, Count: int64(len(inbox.Events) + len(inbox.UserMessages)),
			CarriesUser: len(inbox.UserMessages) > 0}, now); err != nil {
		return "", err
	}
	return WakeWoken, nil
}

// foremanWakeStalledTx reports whether the project's wake has stalled
// (§4.2): every pending row has been carried by foremanWakeStallThreshold
// failing turns — its attempts count — so waking again would only loop.
// A row that arrived since, with fewer attempts, keeps the wake
// answering: nobody has read it enough times to give up on it.
func foremanWakeStalledTx(tx *sql.Tx, project int64) (bool, error) {
	var least sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(attempts) FROM foreman_inbox WHERE project_id = ? AND state = ?`,
		project, inboxPending).Scan(&least); err != nil {
		return false, fmt.Errorf("read the pending inbox of project %d: %w", project, err)
	}
	return least.Valid && least.Int64 >= foremanWakeStallThreshold, nil
}

// foremanSwitchTx reads the project's last change of the foreman's
// harness or model: its event's id, zero when there was none.
func foremanSwitchTx(tx *sql.Tx, project int64) (id int64, err error) {
	err = tx.QueryRow(`SELECT id FROM events WHERE kind = ? AND project_id = ?
		AND json_extract(payload, '$.performer_changed') = 1 ORDER BY id DESC LIMIT 1`,
		evProjectForemanSet, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the last foreman switch of project %d: %w", project, err)
	}
	return id, nil
}

// foremanOutageTx reads, without writing, the foreman's run of turns that
// failed on the infrastructure (§5.1), and whether it is spent
// (infraRunSpent). After a switch of the pair the run counts only turns
// last leased since it — a queued turn that moved is one.
func foremanOutageTx(tx *sql.Tx, project int64) (streak int, spent bool, err error) {
	switched, err := foremanSwitchTx(tx, project)
	if err != nil {
		return 0, false, err
	}
	rows, err := tx.Query(`SELECT j.status, COALESCE(j.error_kind, ''),
		COALESCE((SELECT MAX(e.id) FROM events e WHERE e.job_id = j.id AND e.kind = ?), 0)
		FROM jobs j WHERE j.key = ? ORDER BY j.id DESC`, evJobLeased, fmt.Sprintf("foreman:%d", project))
	if err != nil {
		return 0, false, fmt.Errorf("read the foreman turns of project %d: %w", project, err)
	}
	defer rows.Close()
	for rows.Next() {
		var status, kind string
		var leased int64
		if err := rows.Scan(&status, &kind, &leased); err != nil {
			return 0, false, fmt.Errorf("read the foreman turns of project %d: %w", project, err)
		}
		if status != statusFailed || kind != ErrorKindInfra || (switched != 0 && leased < switched) {
			break
		}
		streak++
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("read the foreman turns of project %d: %w", project, err)
	}
	return streak, infraRunSpent(streak), nil
}

// foremanStoppedTx reports, without writing, whether the project's foreman
// has stopped as the wake would decide it: the wake has stalled, no turn
// is live, and it is not waiting out an outage whose window has room.
func foremanStoppedTx(tx *sql.Tx, project int64) (bool, error) {
	stalled, err := foremanWakeStalledTx(tx, project)
	if err != nil || !stalled {
		return false, err
	}
	live, err := liveJobTx(tx, fmt.Sprintf("foreman:%d", project))
	if err != nil || live != nil {
		return false, err
	}
	streak, spent, err := foremanOutageTx(tx, project)
	return streak == 0 || spent, err
}

// The foreman_inbox table's rows are judgment events and, since §4.2
// item 3, user messages too: one row per event either way, told apart
// by the event's kind (0013's header predates the messages).
//
// pendingInboxTx renders the project's pending inbox (§4.2): the user's
// messages (§4.2 item 3) verbatim, apart, and the judgment events as the
// wake prompt's event lines (§4.2 item 2): one per event — the kind, the
// task id and title, and the event's own words as the log holds them,
// bounded only by what the payload already holds — so the foreman reads
// what the log holds, not the needs-you queue's one-line abridgement
// (§10). The title alone is flattened to one line: a newline there would
// break the event's own line, while the payload's words stay verbatim.
func pendingInboxTx(tx *sql.Tx, project int64) (ForemanInbox, error) {
	return inboxRowsTx(tx, project, inboxPending, 0)
}

// selectForemanInboxTx reads the pending inbox and bounds it to one
// turn's inbox budget (§4.2 item 2), returning the selection to compose
// and the event ids it carries to mark delivered. pendingInboxTx and
// inboxRowsTx stay unbounded for `events` and the other full readers.
func selectForemanInboxTx(tx *sql.Tx, project int64) (ForemanInbox, []int64, error) {
	items, err := foremanInboxItemsTx(tx, project, inboxPending, 0)
	if err != nil {
		return ForemanInbox{}, nil, err
	}
	sel := turn.SelectInbox(items, foreman.UserMessagesIntro, "status", turn.Neutralize)
	inbox := ForemanInbox{Events: sel.Events, UserMessages: sel.Messages, Waiting: sel.Waiting}
	if inbox.Events == nil {
		inbox.Events = []string{}
	}
	if inbox.UserMessages == nil {
		inbox.UserMessages = []foreman.UserMessage{}
	}
	return inbox, sel.EventIDs, nil
}

// deliveredForemanInboxTx renders the bounded rows a turn already
// carries, with the waiting line for the rows still pending behind it.
func deliveredForemanInboxTx(tx *sql.Tx, project, job int64) (ForemanInbox, error) {
	inbox, err := inboxRowsTx(tx, project, inboxDelivered, job)
	if err != nil {
		return ForemanInbox{}, err
	}
	items, err := foremanInboxItemsTx(tx, project, inboxPending, 0)
	if err != nil {
		return ForemanInbox{}, err
	}
	inbox.Waiting = turn.WaitingLine(items, "status")
	return inbox, nil
}

func idMarks(ids []int64) string {
	return strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
}

func idsToAny(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// inboxRowsTx renders the project's inbox rows in one state, optionally
// only those a given job carried (job 0 = any): pending ones for a wake,
// delivered ones for a status that names what a live turn carries.
func inboxRowsTx(tx *sql.Tx, project int64, state string, job int64) (ForemanInbox, error) {
	items, err := foremanInboxItemsTx(tx, project, state, job)
	if err != nil {
		return ForemanInbox{}, err
	}
	inbox := ForemanInbox{Events: []string{}, UserMessages: []foreman.UserMessage{}}
	for _, it := range items {
		if it.IsUser {
			inbox.UserMessages = append(inbox.UserMessages, foreman.UserMessage{Source: it.Source, Text: it.Text})
		} else {
			inbox.Events = append(inbox.Events, it.Text)
		}
	}
	return inbox, nil
}

// foremanInboxItemsTx is inboxRowsTx's read as structured items in
// event order, oldest first, for the bounded selection above it.
func foremanInboxItemsTx(tx *sql.Tx, project int64, state string, job int64) ([]turn.InboxItem, error) {
	rows, err := tx.Query(`SELECT i.event_id, e.kind, COALESCE(e.task_id, 0), COALESCE(t.title, ''), e.payload,
		COALESCE(e.job_id, 0), e.created_at,
		COALESCE(pp.id, 0), COALESCE(pp.title, '')
		FROM foreman_inbox i
		JOIN events e ON e.id = i.event_id
		LEFT JOIN tasks t ON t.id = e.task_id
		LEFT JOIN plans pp ON pp.id = CASE WHEN json_valid(e.payload) THEN json_extract(e.payload, '$.plan') END
		WHERE i.project_id = ? AND i.state = ? AND (? = 0 OR i.job_id = ?)
		ORDER BY e.id`, project, state, job, job)
	if err != nil {
		return nil, fmt.Errorf("read the pending events of project %d: %w", project, err)
	}
	var items []turn.InboxItem
	for rows.Next() {
		var item turn.InboxItem
		var kind, payload string
		var task int64
		var title, planTitle string
		var plan int64
		if err := rows.Scan(&item.EventID, &kind, &task, &title, &payload, &item.JobID, &item.CreatedAt, &plan, &planTitle); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the pending events of project %d: %w", project, err)
		}
		item.Kind, item.TaskID = kind, task
		if kind == evUserMessage {
			// The user's words go apart, verbatim: a request, never an
			// event line (§1.4, §4.2 item 3).
			var p eventPayload
			if err := json.Unmarshal([]byte(payload), &p); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read a user message of project %d: %w", project, err)
			}
			item.IsUser, item.Source, item.Text = true, p.Source, p.Text
			items = append(items, item)
			continue
		}
		text := "the plan is done"
		switch kind {
		case evPlanDone:
			// The finished plan by its own id and title — a completion
			// an amendment or an approval caused names no task — and
			// the done report's account of what never ran or failed.
			if plan != 0 && task == 0 {
				text += fmt.Sprintf(" (plan %d %q)", plan, strings.Join(strings.Fields(planTitle), " "))
			}
			if why := wakeEventText(kind, payload); why != kind {
				text += "; " + why
			}
		case evPlanReviewed:
			// The plan review's verdict (§6.2): a changes verdict
			// is the foreman's to answer with an amendment, and a plan
			// the rules now hold waits for the user's yes, which the
			// foreman relays.
			var p eventPayload
			parsed := json.Unmarshal([]byte(payload), &p) == nil
			text = "the plan's review round came back"
			if parsed && p.Status != "" {
				text += " " + p.Status
			}
			if plan != 0 && task == 0 {
				text += fmt.Sprintf(" (plan %d %q)", plan, strings.Join(strings.Fields(planTitle), " "))
			}
			if parsed {
				if p.Findings != "" {
					text += "; findings: " + p.Findings
				}
				if p.Reason != "" {
					text += "; " + p.Reason
				}
			}
		case evTaskChangedNeverLands:
			// The needs-you line's own words (§6.2, §10).
			text = kind
			var p eventPayload
			if json.Unmarshal([]byte(payload), &p) == nil {
				text = ChangedNeverLandsText(task, p.Class, p.Count, p.Branch)
			}
		default:
			text = wakeEventText(kind, payload)
		}
		if kind == evLandEnvFailed {
			// The one wake of an environmental land cause (issue #116)
			// lists every task it parks at the moment it is read, so the
			// tasks that attached after the wake are named in it too.
			var p eventPayload
			if json.Unmarshal([]byte(payload), &p) == nil && p.Cause != "" {
				if parked, perr := landEnvParkedTx(tx, p.Cause); perr != nil {
					rows.Close()
					return nil, perr
				} else if len(parked) > 0 {
					text += "; parked: " + landEnvList(parked)
				}
			}
		}
		item.Text = fmt.Sprintf("%s task %d %s: %s",
			kind, task, strings.Join(strings.Fields(title), " "), text)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read the pending events of project %d: %w", project, err)
	}
	rows.Close()
	return items, nil
}

// wakeEventText renders one inbox event's own words (§4.2, §9): the
// question a needs_help asked, the findings a review changes carried,
// the reason the rest named — as stored, no flattening, no cut beyond
// what the payload already holds. The kind itself is the text when the
// payload named nothing.
func wakeEventText(kind, payload string) string {
	var p eventPayload
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return kind
	}
	text := p.Reason
	if t, ok := checkEventText(kind, p); ok {
		text = t
	}
	switch kind {
	case evTaskNeedsHelp:
		text = p.Question
		if note := waitsOnNote(p); note != "" {
			if text == "" {
				note = strings.TrimPrefix(note, " ")
			}
			text += note
		}
	case evReviewChanges:
		text = p.Findings
	case evWaitOver:
		text = waitOverReason(p)
	case evTaskDiscoveries:
		text = p.Discoveries
	}
	if text == "" {
		return kind
	}
	if kind == evReviewChanges || kind == evReviewNoVerdict {
		text += placementNote(p.Placement)
	}
	if kind == evTaskFailed && p.Branch != "" {
		text += stoppedWorkNote(p)
	}
	if kind == evRetroOffered {
		text += retroLeftOutNote(p) + retroAnswerNote()
	}
	if kind == evPlanDone {
		text += retroOutsideNote(p)
	}
	return text
}

// retroOutsideNote gives the foreman each outside finding of a retro
// plan's plan_done (§14.5) as data of the event line (§1.4), one line per
// finding, its text folded so it cannot start a line of its own.
func retroOutsideNote(p eventPayload) string {
	if len(p.Outside) == 0 {
		return ""
	}
	mark := ""
	if p.NotReviewed {
		mark = " (not reviewed)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nOutside findings of the retro%s, problems its texts cannot fix. Report each to the user;"+
		" plan work only for what the project's own repository can fix.", mark)
	for _, f := range p.Outside {
		ids := make([]string, len(f.Tasks))
		for i, id := range f.Tasks {
			ids[i] = fmt.Sprintf("#%d", id)
		}
		fmt.Fprintf(&b, "\n- about %s; tasks %s: %s", f.About, strings.Join(ids, ", "), strings.Join(strings.Fields(f.Text), " "))
	}
	return b.String()
}

// retroLeftOutNote names how many older flagged tasks a retro_offered
// event's offer leaves out (§14.1): the flagged tasks it counts less the
// ones it offers. An offer that holds them all names none.
func retroLeftOutNote(p eventPayload) string {
	older := p.Count - int64(len(p.Tasks))
	switch {
	case older <= 0:
		return ""
	case older == 1:
		return "\n1 older flagged task is left out of this offer; a retro answering it passes that task over."
	}
	return fmt.Sprintf("\n%d older flagged tasks are left out of this offer; a retro answering it passes them over.", older)
}

// retroAnswerNote tells the foreman how to answer a retro_offered line
// (#303): a plan_create holding one retro task, a retro_decline with a
// reason, or nothing at all.
func retroAnswerNote() string {
	return "\nTo answer: plan_create a plan holding exactly one task with retro set and a spec" +
		" (no check, deps, skills, extra repositories, tool grants or closes, and no other task in that plan;" +
		" it may carry refs, and when the project's require_issue is on it must name an issue through refs" +
		" or a qualified \"Refs <owner>/<repo>#n\" commit line, closes never);" +
		" retro_decline with a reason: its tasks, and the older flagged ones the offer left out, are never offered again;" +
		" or do nothing: the offer lapses at the next plan's close and returns only on new flagged tasks."
}

// stoppedWorkNote names the pushed work on a task_failed line (§5.6): the
// branch, and its size against the base when the payload carries it — what
// the foreman weighs a continue restart by. It is a stopped run's work, or
// the finished work of a run whose check could not run (§5.5).
func stoppedWorkNote(p eventPayload) string {
	note := "; the stopped run's work is on branch " + p.Branch
	if p.ErrorKind == ErrorKindCheckEnv {
		note = "; the finished work, not checked, is on branch " + p.Branch
	}
	if p.FilesChanged != 0 || p.LinesAdded != 0 || p.LinesRemoved != 0 {
		note += fmt.Sprintf(" (%d files changed, +%d/-%d against the base)", p.FilesChanged, p.LinesAdded, p.LinesRemoved)
	}
	return note + "; a restart may continue from it"
}

// foremanReportTx appends a done foreman turn's report to the user
// (§3, §10): the final message the turn ended saying, kept as the event
// a notification and `brigada status` read — the turn spoke to the user,
// and the log is where the user's side hears it (§9). The payload holds
// the report alone, bounded to its own about-4 KB (boundReport) so a
// long report survives whole in the event; the short views cut it at
// render time. It is never a prompt; the turn's own prompt stays on
// its job. An empty final message is no report. A turn that ended any
// other way — failed, stalled, cancelled — reports nothing: its words
// were not an answer, and its events return to pending instead (§4.2).
// The report is no judgment event, so it never lands in the inbox and
// wakes nothing.
func foremanReportTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	wr, ok := parseWorkerResult(c.Result)
	if !ok || wr.Summary == "" {
		return nil
	}
	_, err := appendEventTx(tx, evForemanReport, job.ProjectID, 0, job.ID,
		eventPayload{Report: boundReport(wr.Summary)}, now)
	return err
}

// foremanFinishedTx settles a finished foreman turn's inbox (§4.2): a
// turn that completed done consumed the events it was woken with; a
// failed or stalled one returns them to pending a carried attempt the
// poorer — the count the wake's stall reads (§5.6: a stalled turn is a
// turn that never answered) — except a turn stopped by a usage limit or
// a spent balance, whose rows foremanLimitHitTx already returned
// untouched, or one whose prompt was too big to start, whose rows
// foremanPromptTooBigTx did; a cancelled one returns them untouched,
// because a cancel is the user's own stop, not a failure to answer, and
// its attempts must not grow from it. A done turn that swallowed a
// `changes` verdict — the plan still parked at needs_foreman when the
// turn ended (§6.2) — is named before the rows go (issue #164): one
// plan_verdict_unanswered event per swallowed verdict, a plain log
// record that lands in no inbox and wakes no turn. Either way the key's
// follow-up flag clears. A cancelled turn wakes nothing at once — the
// user just said stop, and an instant re-wake would defy them — so its
// unattended parks are announced without waking, and events stay pending for the next judgment event or the start-of-engine
// recovery (§13). Every other ending re-evaluates the wake here, in the
// same transaction as the completion, so the events that arrived during
// the turn, and the ones just returned, reach the next turn.
func (e *Engine) foremanFinishedTx(tx *sql.Tx, job *jobRow, status string, now time.Time) error {
	if job.Kind != KindForeman {
		return nil
	}
	switch status {
	case statusDone:
		if err := e.planVerdictsUnansweredTx(tx, job, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE job_id = ? AND state = ?`,
			inboxConsumed, job.ID, inboxDelivered); err != nil {
			return fmt.Errorf("consume the inbox delivered to job %d: %w", job.ID, err)
		}
	case statusCancelled:
		if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ? WHERE job_id = ? AND state = ?`,
			inboxPending, job.ID, inboxDelivered); err != nil {
			return fmt.Errorf("return the inbox delivered to job %d: %w", job.ID, err)
		}
	default:
		if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ?, attempts = attempts + 1
			WHERE job_id = ? AND state = ?`, inboxPending, job.ID, inboxDelivered); err != nil {
			return fmt.Errorf("return the inbox delivered to job %d: %w", job.ID, err)
		}
	}
	if _, err := tx.Exec("UPDATE jobs SET followup = 0 WHERE id = ?", job.ID); err != nil {
		return fmt.Errorf("clear the follow-up flag of job %d: %w", job.ID, err)
	}
	if status == statusCancelled {
		return e.announceUnattendedTx(tx, job.ProjectID, now)
	}
	return e.wakeForemanTx(tx, job.ProjectID, now)
}

// planVerdictsUnansweredTx names the `changes` verdicts a done foreman
// turn is about to swallow (issue #164, §6.2): each plan_reviewed event
// still delivered to the turn whose verdict stands — the plan parked at
// needs_foreman with the same round and verdict, no amendment moved it
// to reviewing and no plan_accept proceeded it — gets one
// plan_verdict_unanswered event naming the plan, the verdict, the
// review round and the turn that failed to act. One event per row, per
// swallow: a re-park after an answer is a new row a new turn carries,
// and it is named anew. The event is a plain log record, never
// inboxEventTx: it lands in no inbox and wakes no turn (§4.2), and the
// rows the turn carried are consumed exactly as they would have been —
// only the swallowing becomes visible, while the plan stays parked for
// a later event, an attach or the user.
func (e *Engine) planVerdictsUnansweredTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	rows, err := tx.Query(`SELECT e.payload FROM foreman_inbox i JOIN events e ON e.id = i.event_id
		WHERE i.job_id = ? AND i.state = ? AND e.kind = ?`,
		job.ID, inboxDelivered, evPlanReviewed)
	if err != nil {
		return fmt.Errorf("read the plan verdicts delivered to job %d: %w", job.ID, err)
	}
	var payloads []string
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			rows.Close()
			return fmt.Errorf("read the plan verdicts delivered to job %d: %w", job.ID, err)
		}
		payloads = append(payloads, payload)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read the plan verdicts delivered to job %d: %w", job.ID, err)
	}
	rows.Close()
	for _, payload := range payloads {
		var p eventPayload
		if json.Unmarshal([]byte(payload), &p) != nil || p.Status != verdictChanges || p.Plan == 0 {
			continue
		}
		var state, verdict string
		var round int64
		if err := tx.QueryRow(`SELECT state, review_verdict, review_round FROM plans WHERE id = ?`, p.Plan).
			Scan(&state, &verdict, &round); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("read plan %d: %w", p.Plan, err)
		}
		if state != planNeedsForeman || verdict != verdictChanges || round != p.Run {
			// Answered: an amendment moved the plan to reviewing with
			// the verdict cleared, or plan_accept proceeded it.
			continue
		}
		if _, err := appendEventTx(tx, evPlanVerdictUnanswered, job.ProjectID, 0, job.ID,
			eventPayload{Plan: p.Plan, Status: verdictChanges, Run: round, Job: job.ID}, now); err != nil {
			return err
		}
	}
	return nil
}

// RecoverForemanWakes is the start-of-engine recovery (§13): after the
// sweep, every project with pending inbox rows and no live foreman turn
// gets its wake evaluated — an event that parked a task while no engine
// ran does not wait for someone to look at `brigada status`.
func (e *Engine) RecoverForemanWakes(ctx context.Context) error {
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		// Heal first: a delivered row whose job is no longer live belongs
		// to a turn that ended without its settle — a heartbeat's hard cap
		// in a binary before that rule, a crash between the two writes.
		// The row returns to pending, its attempts untouched, and the wake
		// loop below picks the project up again. A row delivered to a live
		// hold is not the heal's: no turn carried it, and the attached
		// session's opening prompt already read it (§4.2 item 1).
		if _, err := tx.Exec(`UPDATE foreman_inbox SET state = ?
			WHERE state = ? AND job_id NOT IN (
				SELECT id FROM jobs WHERE status IN ('queued', 'leased', 'running'))
			AND (hold_id IS NULL OR hold_id NOT IN (
				SELECT id FROM attach_holds WHERE state = 'live' AND expires_at > ?))`,
			inboxPending, inboxDelivered, fmtTime(now)); err != nil {
			return fmt.Errorf("heal the foreman inbox: %w", err)
		}
		rows, err := tx.Query(`SELECT DISTINCT project_id FROM foreman_inbox
			WHERE state = ? AND project_id NOT IN (
				SELECT project_id FROM jobs WHERE kind = ? AND status IN ('queued', 'leased', 'running'))`,
			inboxPending, KindForeman)
		if err != nil {
			return fmt.Errorf("list the projects with pending inbox rows: %w", err)
		}
		var projects []int64
		for rows.Next() {
			var p int64
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return fmt.Errorf("list the projects with pending inbox rows: %w", err)
			}
			projects = append(projects, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("list the projects with pending inbox rows: %w", err)
		}
		rows.Close()
		// A stored pause keeps its scope's wakes held (§8.3): the pause
		// survives the restart, so the start-up re-evaluation submits
		// nothing for a project it covers — the resume evaluation is the
		// one that frees them.
		enginePaused, pausedProjects, err := livePausesTx(tx)
		if err != nil {
			return err
		}
		for _, p := range projects {
			if enginePaused || pausedProjects[p] {
				continue
			}
			if err := e.wakeForemanTx(tx, p, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("recover foreman wakes: %w", err)
	}
	return nil
}
