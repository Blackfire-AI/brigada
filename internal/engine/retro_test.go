package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The retro's selection (§14.1): flagged tasks, the offer a closing plan
// makes, its lapse, the cursor a bound retro task moves, and the caller
// task_restarted carries (§9).

type seedEvent struct {
	kind string
	p    eventPayload
}

func ev(kind string) seedEvent { return seedEvent{kind: kind} }

// seedSettled adds an implement task to the fixture's plan that settled
// at at — landed (state done, with a landing record), cancelled or
// retired — with one leased work job and the events given.
func (e *env) seedSettled(state string, at time.Time, events ...seedEvent) int64 {
	e.t.Helper()
	var id int64
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		var settled any
		if state != taskDone {
			settled = fmtTime(at)
		}
		res, err := tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, skills, settled_at, created_at, updated_at)
			VALUES (?, 'settled work', 'the spec', 'go test ./...', 'implement', ?, 'main', '{}', '[{"name":"go"}]', ?, ?, ?)`,
			e.plan, state, settled, seedTS, seedTS)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		if state == taskDone {
			if _, err := tx.Exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
				VALUES (?, ?, 'main', 'abc123', 'pushed', ?)`, id, e.project, fmtTime(at)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, first_leased, created_at, updated_at)
			VALUES (?, ?, 'work', ?, 'fresh', 'p', 'done', ?, ?, ?)`,
			e.project, id, fmt.Sprintf("task:%d", id), seedTS, seedTS, seedTS); err != nil {
			return err
		}
		for _, s := range events {
			if _, err := appendEventTx(tx, s.kind, e.project, id, 0, s.p, at); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.t.Fatalf("seed a settled task: %v", err)
	}
	return id
}

// seedFlagged adds n retired tasks, one minute apart after the clock,
// each flagged needs_help, and returns them oldest first.
func (e *env) seedFlagged(n int) []int64 {
	e.t.Helper()
	var ids []int64
	for i := 0; i < n; i++ {
		e.clock.Advance(time.Minute)
		ids = append(ids, e.seedSettled(taskRetired, e.clock.Now(), ev(evTaskNeedsHelp)))
	}
	return ids
}

// retroClose runs the offer a plan's close runs.
func (e *env) retroClose() {
	e.t.Helper()
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return e.eng.retroOfferTx(tx, e.project, e.plan, e.clock.Now())
	}); err != nil {
		e.t.Fatalf("retro offer: %v", err)
	}
}

func (e *env) flagsOf(task int64) []string {
	e.t.Helper()
	var flags []string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		flags, err = taskFlagsTx(tx, task)
		return err
	}); err != nil {
		e.t.Fatalf("flags of task %d: %v", task, err)
	}
	return flags
}

// openOffer reads the project's open offer's tasks; ok is false when
// none is open.
func (e *env) openOffer() (tasks []retroOfferTask, ok bool) {
	e.t.Helper()
	raw := e.str(`SELECT COALESCE((SELECT tasks FROM retro_offers WHERE project_id = ?
		AND retro_task_id IS NULL AND lapsed_at IS NULL AND declined_at IS NULL), '')`, e.project)
	if raw == "" {
		return nil, false
	}
	if err := json.Unmarshal([]byte(raw), &tasks); err != nil {
		e.t.Fatalf("offer tasks %q: %v", raw, err)
	}
	return tasks, true
}

func offeredIDs(tasks []retroOfferTask) []int64 {
	var ids []int64
	for _, t := range tasks {
		ids = append(ids, t.TaskID)
	}
	return ids
}

func equalIDs(got, want []int64) bool {
	return fmt.Sprint(got) == fmt.Sprint(want)
}

func (e *env) retroEvents(kind string) []eventPayload {
	e.t.Helper()
	var out []eventPayload
	for _, r := range e.eventRows() {
		if r.kind == kind {
			out = append(out, r.payload)
		}
	}
	return out
}

// TestRetroFlags: each record §14.1 lists flags its task, and a failure
// that is not the work's flags nothing.
func TestRetroFlags(t *testing.T) {
	e := newEnv(t)
	at := e.clock.Now()
	restart := func(caller string) seedEvent {
		return seedEvent{evTaskRestarted, eventPayload{Caller: caller}}
	}
	bump := func(kind, reason string) seedEvent { return seedEvent{kind, eventPayload{Reason: reason}} }
	cases := []struct {
		name   string
		events []seedEvent
		want   []string
	}{
		{"two fix rounds in one attempt", []seedEvent{ev(evTaskFixRound), ev(evTaskFixRound)}, []string{flagFixRounds}},
		{"one fix round per attempt", []seedEvent{ev(evTaskFixRound), restart(RestartAuto), ev(evTaskFixRound)}, nil},
		{"out of rounds", []seedEvent{ev(evTaskOutOfRounds)}, []string{flagOutOfRounds}},
		{"tier step on spent rounds", []seedEvent{bump(evTaskTierBumped, "fix_rounds spent")}, []string{flagTierBumped}},
		{"effort step on spent rounds", []seedEvent{bump(evTaskEffortBumped, "review_rounds spent")}, []string{flagEffortBumped}},
		{"steps a failed run or no result caused", []seedEvent{bump(evTaskTierBumped, "failed"), bump(evTaskEffortBumped, "no-result")}, nil},
		{"the foreman's restart", []seedEvent{restart(RestartByForeman)}, []string{flagRestarted}},
		{"the user's and an automatic restart", []seedEvent{restart(RestartByUser), restart(RestartAuto), restart("")}, nil},
		{"needs help", []seedEvent{ev(evTaskNeedsHelp)}, []string{flagNeedsHelp}},
		{"discoveries alone", []seedEvent{ev(evTaskDiscoveries)}, nil},
		{"a failed landing", []seedEvent{ev(evTaskLandFailed)}, []string{flagLandFailed}},
		{"the environment's failed landing", []seedEvent{{evTaskLandFailed, eventPayload{Cause: "fetch:origin"}}}, nil},
		{"retries that are not the work's", []seedEvent{ev(evTaskFixRetry), ev(evTaskFixFresh), ev(evTaskInfraRetry), ev(evTaskPublishRetry), ev(evTaskSizeRetry), ev(evTaskCheckFailed)}, nil},
		{"a mark the foreman set", []seedEvent{{evRetroMarked, eventPayload{Reason: "the texts misled"}}}, []string{flagMarked}},
		{"every flag, in order", []seedEvent{
			ev(evRetroMarked), ev(evTaskLandFailed), ev(evTaskDiscoveries), ev(evTaskNeedsHelp), restart(RestartByForeman),
			bump(evTaskEffortBumped, "fix_rounds spent"), bump(evTaskTierBumped, "conflict_rounds spent"),
			ev(evTaskOutOfRounds), ev(evTaskFixRound), ev(evTaskFixRound),
		}, flagOrder},
	}
	for _, c := range cases {
		task := e.seedSettled(taskRetired, at, c.events...)
		if got := e.flagsOf(task); strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: flags = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestRetroCountsSettledImplementWork: the offer counts settled tasks —
// landed, cancelled or retired — in the order they settled; never a
// retro task, a task that ran no job, one of another class, or one that
// has not settled.
func TestRetroCountsSettledImplementWork(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 1}`)
	base := e.clock.Now()
	// Settled out of creation order: the landing last created settled first.
	landed := e.seedSettled(taskDone, base.Add(3*time.Minute), ev(evTaskNeedsHelp))
	cancelled := e.seedSettled(taskCancelled, base.Add(2*time.Minute), ev(evTaskNeedsHelp))
	e.seedSettled(taskRetired, base.Add(2*time.Minute), ev(evTaskDiscoveries)) // flags nothing
	retired := e.seedSettled(taskRetired, base.Add(1*time.Minute), ev(evTaskOutOfRounds))
	retro := e.seedSettled(taskRetired, base.Add(4*time.Minute), ev(evTaskNeedsHelp))
	e.exec("UPDATE tasks SET retro = 1 WHERE id = ?", retro)
	noJob := e.seedSettled(taskRetired, base.Add(5*time.Minute), ev(evTaskNeedsHelp))
	e.exec("UPDATE jobs SET first_leased = NULL WHERE task_id = ?", noJob)
	answer := e.seedSettled(taskRetired, base.Add(6*time.Minute), ev(evTaskNeedsHelp))
	e.exec("UPDATE tasks SET class = 'answer' WHERE id = ?", answer)
	unlanded := e.seedSettled(taskDone, base.Add(7*time.Minute), ev(evTaskNeedsHelp))
	e.exec("DELETE FROM landings WHERE task_id = ?", unlanded)
	e.clock.Advance(10 * time.Minute)

	e.retroClose()
	offer, ok := e.openOffer()
	if !ok {
		t.Fatal("no offer made over three flagged tasks")
	}
	if want := []int64{retired, cancelled, landed}; !equalIDs(offeredIDs(offer), want) {
		t.Errorf("offered %v, want %v in settled order", offeredIDs(offer), want)
	}
	evs := e.retroEvents(evRetroOffered)
	if len(evs) != 1 {
		t.Fatalf("retro_offered events = %d, want 1", len(evs))
	}
	if evs[0].Count != 3 || evs[0].Plan != e.plan {
		t.Errorf("retro_offered count %d plan %d, want 3 and %d", evs[0].Count, evs[0].Plan, e.plan)
	}
	wantLine := fmt.Sprintf(`task %d "settled work"; skills: go; flags: %s`, retired, flagOutOfRounds)
	if lines := strings.Split(evs[0].Reason, "\n"); len(lines) != 3 || lines[0] != wantLine {
		t.Errorf("retro_offered lines = %q, want 3 starting %q", lines, wantLine)
	}
}

// TestRetroOfferBoundAndThreshold: an offer holds the newest 12 flagged
// tasks after the cursor, in the order they settled, while the event
// counts them all and its wake line names those left out; below
// retro_min_tasks no offer is made.
func TestRetroOfferBoundAndThreshold(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 15}`)
	ids := e.seedFlagged(14)
	e.seedSettled(taskRetired, e.clock.Now(), ev(evTaskCheckFailed)) // settled, not flagged

	e.retroClose()
	if _, ok := e.openOffer(); ok || len(e.retroEvents(evRetroOffered)) != 0 {
		t.Fatal("an offer was made below retro_min_tasks")
	}

	e.setSettings(`{"retro_min_tasks": 14}`)
	e.retroClose()
	offer, ok := e.openOffer()
	if !ok {
		t.Fatal("no offer at retro_min_tasks")
	}
	newest := ids[len(ids)-retroOfferMax:]
	if !equalIDs(offeredIDs(offer), newest) {
		t.Errorf("offered %v, want the newest 12 %v", offeredIDs(offer), newest)
	}
	evs := e.retroEvents(evRetroOffered)
	if len(evs) != 1 || evs[0].Count != 14 || !equalIDs(evs[0].Tasks, newest) {
		t.Fatalf("retro_offered = %+v, want count 14 and tasks %v", evs, newest)
	}
	lines := strings.Split(evs[0].Reason, "\n")
	if len(lines) != retroOfferMax || !strings.HasPrefix(lines[0], fmt.Sprintf("task %d ", newest[0])) ||
		!strings.HasPrefix(lines[len(lines)-1], fmt.Sprintf("task %d ", newest[len(newest)-1])) {
		t.Errorf("retro_offered lines = %q, want the newest 12 in settled order", lines)
	}
	raw := e.str("SELECT payload FROM events WHERE kind = ?", evRetroOffered)
	if got := wakeEventText(evRetroOffered, raw); !strings.Contains(got, "\n2 older flagged tasks are left out of this offer") {
		t.Errorf("wake line = %q, want 2 older tasks named left out", got)
	}
}

// TestRetroOfferLapsesAndBindMovesTheCursor: an offer no task was bound
// to lapses at the next close, the cursor where it was, and is not made
// again as it was: the next offer waits for a new flagged task and then
// holds the newest after the cursor; binding a retro task moves the cursor to the
// offer's last task, past the older flagged tasks the offer left out, no
// offer is made while that retro is open, and the next offer starts after
// the cursor.
func TestRetroOfferLapsesAndBindMovesTheCursor(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 1}`)
	ids := e.seedFlagged(14)

	e.retroClose()
	first, _ := e.openOffer()
	e.retroClose()
	lapsed := e.retroEvents(evRetroLapsed)
	if len(lapsed) != 1 || !equalIDs(lapsed[0].Tasks, offeredIDs(first)) {
		t.Fatalf("retro_lapsed = %+v, want one naming %v", lapsed, offeredIDs(first))
	}
	if n := e.int("SELECT COUNT(*) FROM retro_cursors"); n != 0 {
		t.Errorf("cursor rows after a lapse = %d, want none", n)
	}
	if again, ok := e.openOffer(); ok {
		t.Fatalf("offer at the lapsing close = %v, want none: a lapsed offer is not made again as it was", offeredIDs(again))
	}
	ids = append(ids, e.seedFlagged(1)...)
	e.retroClose()
	second, ok := e.openOffer()
	if want := ids[len(ids)-retroOfferMax:]; !ok || !equalIDs(offeredIDs(second), want) {
		t.Fatalf("offer after new trouble = %v, want the newest after the cursor %v", offeredIDs(second), want)
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox i JOIN events v ON v.id = i.event_id WHERE v.kind = ?", evRetroLapsed); n != 0 {
		t.Errorf("retro_lapsed inbox rows = %d, want none: a lapse wakes nobody", n)
	}

	// The foreman answers: a retro task binds the open offer.
	retro := e.seedSettled(taskRetired, e.clock.Now())
	e.exec("UPDATE tasks SET retro = 1, state = 'ready', settled_at = NULL WHERE id = ?", retro)
	bind := func() error {
		return e.st.Update(e.ctx, func(tx *sql.Tx) error {
			return bindRetroOfferTx(tx, e.project, retro, e.clock.Now())
		})
	}
	if err := bind(); err != nil {
		t.Fatalf("bind: %v", err)
	}
	last := ids[len(ids)-1]
	if got := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); got != last {
		t.Errorf("cursor at task %d, want the offer's last %d", got, last)
	}
	if err := bind(); err == nil {
		t.Error("a second bind took an offer that already has a task")
	}

	// While the retro is open, a close offers nothing.
	before := len(e.retroEvents(evRetroOffered))
	e.retroClose()
	if len(e.retroEvents(evRetroOffered)) != before {
		t.Fatal("an offer was made while a retro task is open")
	}

	// The retro settles: the next close offers what lies after the cursor,
	// and the three older tasks the bound offer left out are passed.
	e.exec("UPDATE tasks SET state = 'retired', settled_at = ? WHERE id = ?", fmtTime(e.clock.Now()), retro)
	e.retroClose()
	if left, ok := e.openOffer(); ok {
		t.Errorf("offer after the bound retro = %v, want none: the left-out tasks are passed", offeredIDs(left))
	}
	fresh := e.seedFlagged(1)
	e.retroClose()
	third, ok := e.openOffer()
	if !ok || !equalIDs(offeredIDs(third), fresh) {
		t.Errorf("offer after new trouble = %v, want %v", offeredIDs(third), fresh)
	}
}

// TestRetroLapsedOfferWaitsForNewFlaggedTasks: while the newest offer
// lapsed, a close makes no offer until retro_min_tasks flagged tasks have
// settled after that offer's last task (§14.1); settled tasks that flag
// nothing do not count, and the new offer holds the newest flagged tasks
// after the cursor, the lapsed offer's among them.
func TestRetroLapsedOfferWaitsForNewFlaggedTasks(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 2}`)
	ids := e.seedFlagged(2)
	e.retroClose()
	if _, ok := e.openOffer(); !ok {
		t.Fatal("no first offer")
	}
	e.retroClose() // lapses it
	if len(e.retroEvents(evRetroLapsed)) != 1 {
		t.Fatal("the offer did not lapse")
	}
	if _, ok := e.openOffer(); ok {
		t.Fatal("the lapsed offer was made again at its lapsing close")
	}
	e.clock.Advance(time.Minute)
	e.seedSettled(taskRetired, e.clock.Now(), ev(evTaskDiscoveries)) // settled, not flagged
	ids = append(ids, e.seedFlagged(1)...)
	e.retroClose()
	e.retroClose()
	if _, ok := e.openOffer(); ok {
		t.Fatal("an offer was made with one new flagged task below retro_min_tasks 2")
	}
	if n := len(e.retroEvents(evRetroOffered)); n != 1 {
		t.Fatalf("retro_offered events = %d, want the first alone", n)
	}
	ids = append(ids, e.seedFlagged(1)...)
	e.retroClose()
	offer, ok := e.openOffer()
	if !ok || !equalIDs(offeredIDs(offer), ids) {
		t.Fatalf("offer after two new flagged tasks = %v, want %v", offeredIDs(offer), ids)
	}
	if evs := e.retroEvents(evRetroOffered); len(evs) != 2 || evs[1].Count != 4 {
		t.Errorf("retro_offered = %+v, want a second counting 4", evs)
	}
}

// TestRetroDeclineMovesTheCursor: retro_decline ends the open offer with
// its reason, records retro_declined with the reason and the offer's
// tasks, moves the cursor to the offer's last task — past the older ones
// the offer left out — and wakes nobody; the declined tasks are never
// offered again, and the next offer holds only what settled after.
func TestRetroDeclineMovesTheCursor(t *testing.T) {
	e := newEnv(t)
	ids := e.offerOpen(13)
	offer, _ := e.openOffer()
	got, err := e.eng.DeclineRetroOffer(e.ctx, e.project, "  the trouble was the flaky runner, now fixed  ")
	if err != nil {
		t.Fatalf("decline: %v", err)
	}
	if !equalIDs(got, offeredIDs(offer)) {
		t.Errorf("declined tasks = %v, want the offer's %v", got, offeredIDs(offer))
	}
	if row := e.str(`SELECT COALESCE(declined_at, '') || '|' || COALESCE(decline_reason, '') || '|' || COALESCE(retro_task_id, 0) || '|' || COALESCE(lapsed_at, '')
		FROM retro_offers WHERE project_id = ?`, e.project); row != fmtTime(e.clock.Now())+"|the trouble was the flaky runner, now fixed|0|" {
		t.Errorf("offer row = %q, want declined now with the trimmed reason", row)
	}
	if _, ok := e.openOffer(); ok {
		t.Error("the declined offer is still open")
	}
	last := ids[len(ids)-1]
	if cur := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); cur != last {
		t.Errorf("cursor at task %d, want the offer's last %d", cur, last)
	}
	evs := e.retroEvents(evRetroDeclined)
	if len(evs) != 1 || evs[0].Reason != "the trouble was the flaky runner, now fixed" || !equalIDs(evs[0].Tasks, offeredIDs(offer)) {
		t.Fatalf("retro_declined = %+v, want the reason and tasks %v", evs, offeredIDs(offer))
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox i JOIN events v ON v.id = i.event_id WHERE v.kind = ?", evRetroDeclined); n != 0 {
		t.Errorf("retro_declined inbox rows = %d, want none: the foreman's own answer wakes nobody", n)
	}

	// The declined tasks, and the one the offer left out, are never offered again.
	e.retroClose()
	if again, ok := e.openOffer(); ok {
		t.Fatalf("offer after the decline = %v, want none", offeredIDs(again))
	}
	fresh := e.seedFlagged(1)
	e.retroClose()
	next, ok := e.openOffer()
	if !ok || !equalIDs(offeredIDs(next), fresh) {
		t.Errorf("offer after new trouble = %v, want only %v", offeredIDs(next), fresh)
	}
}

// TestRetroDeclineRefusals: retro_decline refuses an empty reason, no
// open offer — none made, or the last one declined — and an offer that
// already has a retro task, writing nothing.
func TestRetroDeclineRefusals(t *testing.T) {
	e := newEnv(t)
	if _, err := e.eng.DeclineRetroOffer(e.ctx, e.project, "not now"); err == nil || !strings.Contains(err.Error(), "no retro offer is open") {
		t.Errorf("decline with no offer = %v, want no open offer", err)
	}
	e.offerOpen(2)
	for _, reason := range []string{"", "  \n\t "} {
		if _, err := e.eng.DeclineRetroOffer(e.ctx, e.project, reason); err == nil || !strings.Contains(err.Error(), "reason is required") {
			t.Errorf("decline with reason %q = %v, want the reason required", reason, err)
		}
	}
	if _, ok := e.openOffer(); !ok {
		t.Fatal("a refused decline ended the offer")
	}

	res := e.createPlan([]PlanTask{retroTask()})
	_, err := e.eng.DeclineRetroOffer(e.ctx, e.project, "not now")
	if want := fmt.Sprintf("already has task %d", res.Tasks[0].TaskID); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("decline of a bound offer = %v, want %q", err, want)
	}
	if n := e.int("SELECT COUNT(*) FROM retro_offers WHERE declined_at IS NOT NULL OR decline_reason IS NOT NULL"); n != 0 {
		t.Errorf("declined offers after refusals = %d, want none", n)
	}
	if n := len(e.retroEvents(evRetroDeclined)); n != 0 {
		t.Errorf("retro_declined events after refusals = %d, want none", n)
	}
}

// TestRetroNoOfferWhenForemanCannotBeWoken: a limited foreman or a spent
// wake budget gets no offer, and the cursor stays.
func TestRetroNoOfferWhenForemanCannotBeWoken(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 1}`)
	e.seedFlagged(2)

	e.exec("UPDATE projects SET foreman_limited = ? WHERE id = ?", fmtTime(e.clock.Now().Add(time.Hour)), e.project)
	e.retroClose()
	if _, ok := e.openOffer(); ok {
		t.Fatal("an offer was made to a limited foreman")
	}
	e.exec("UPDATE projects SET foreman_limited = NULL WHERE id = ?", e.project)

	e.setSettings(`{"retro_min_tasks": 1, "foreman_wakes_per_day": 1}`)
	e.submit(e.foremanTurn())
	e.retroClose()
	if _, ok := e.openOffer(); ok {
		t.Fatal("an offer was made with the wake budget spent")
	}
	if n := len(e.retroEvents(evRetroOffered)) + int(e.int("SELECT COUNT(*) FROM retro_cursors")); n != 0 {
		t.Errorf("offers or cursor rows = %d, want none", n)
	}
}

// TestRetroOfferAtPlanClose: a plan's close makes the offer, a judgment
// event in the inbox that the close's wake carries to the foreman; with
// retro_min_tasks at 0, the default, an existing project gets no offer,
// no event and no wake of its own.
func TestRetroOfferAtPlanClose(t *testing.T) {
	closePlan := func(e *env) {
		e.t.Helper()
		res := e.createPlan(nTasks(1))
		if _, err := e.eng.Retire(e.ctx, e.project, []int64{res.Tasks[0].TaskID}, "set aside", "user"); err != nil {
			e.t.Fatalf("retire: %v", err)
		}
		if n := e.int("SELECT COUNT(*) FROM plans WHERE id = ? AND state = 'done'", res.PlanID); n != 1 {
			e.t.Fatal("the plan did not close")
		}
	}
	inboxed := func(e *env, kind string) int64 {
		return e.int("SELECT COUNT(*) FROM foreman_inbox i JOIN events v ON v.id = i.event_id WHERE v.kind = ?", kind)
	}

	t.Run("off by default", func(t *testing.T) {
		e := newEnv(t)
		e.seedFlagged(3)
		closePlan(e)
		if n := e.int("SELECT COUNT(*) FROM retro_offers"); n != 0 {
			t.Errorf("offers = %d, want none", n)
		}
		if n := len(e.retroEvents(evRetroOffered)) + len(e.retroEvents(evRetroLapsed)); n != 0 {
			t.Errorf("retro events = %d, want none", n)
		}
		if n := e.int("SELECT COUNT(*) FROM foreman_inbox"); n != 1 || inboxed(e, evPlanDone) != 1 {
			t.Errorf("inbox rows = %d, want the plan_done alone", n)
		}
	})

	t.Run("offered", func(t *testing.T) {
		e := newEnv(t)
		e.setSettings(`{"retro_min_tasks": 3}`)
		ids := e.seedFlagged(3)
		closePlan(e)
		offer, ok := e.openOffer()
		if !ok || !equalIDs(offeredIDs(offer), ids) {
			t.Fatalf("offer = %v, want %v", offeredIDs(offer), ids)
		}
		if inboxed(e, evRetroOffered) != 1 {
			t.Fatal("retro_offered is not in the inbox")
		}
		if n := e.int(`SELECT COUNT(*) FROM foreman_inbox i JOIN events v ON v.id = i.event_id
			WHERE v.kind = ? AND i.state = ? AND i.job_id IN (SELECT id FROM jobs WHERE kind = 'foreman')`,
			evRetroOffered, inboxDelivered); n != 1 {
			t.Error("no foreman turn carries the offer")
		}
	})
}

// TestRestartRecordsItsCaller: task_restarted names who asked (§9) — the
// foreman's task_restart, the user's, and the engine's own retry — and a
// stop-running restart carries its request's caller to the restart its
// stopped job queues.
func TestRestartRecordsItsCaller(t *testing.T) {
	lastRestart := func(e *env) string {
		evs := e.retroEvents(evTaskRestarted)
		if len(evs) == 0 {
			e.t.Fatalf("no task_restarted; have %v", e.eventKinds())
		}
		return evs[len(evs)-1].Caller
	}
	for _, c := range []struct{ given, want string }{{"", RestartByForeman}, {RestartByUser, RestartByUser}} {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		e.parkAtNeedsHelp(author, "which one?")
		if _, err := e.eng.RestartTaskWith(e.ctx, e.project, e.task, "again", RestartOptions{Caller: c.given}); err != nil {
			t.Fatalf("restart: %v", err)
		}
		if got := lastRestart(e); got != c.want {
			t.Errorf("caller %q: task_restarted caller = %q, want %q", c.given, got, c.want)
		}
	}

	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.runningWork(author)
	if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	if got := lastRestart(e); got != RestartAuto {
		t.Errorf("setup retry's caller = %q, want %q", got, RestartAuto)
	}

	e = newEnv(t)
	author = e.agented("author", "anthropic", "implement")
	g = e.runningWork(author)
	if _, err := e.eng.RestartTaskWith(e.ctx, e.project, e.task, "stop", RestartOptions{StopRunning: true, Caller: RestartByUser}); err != nil {
		t.Fatalf("stop-running restart: %v", err)
	}
	if evs := e.retroEvents(evTaskStopRequested); len(evs) != 1 || evs[0].Caller != RestartByUser {
		t.Errorf("task_stop_requested = %+v, want the user's", evs)
	}
	if ans := e.complete(g, stoppedOn("")); ans != AnsOK {
		t.Fatalf("complete the stopped run: %s", ans)
	}
	if got := lastRestart(e); got != RestartByUser {
		t.Errorf("stop-running restart's caller = %q, want %q", got, RestartByUser)
	}
	if _, err := e.eng.RestartTaskWith(e.ctx, e.project, e.task, "", RestartOptions{StopRunning: true, Continue: true}); err == nil {
		t.Error("continue and stop_running combined were taken")
	}
}

// offerOpen makes the project an open offer over n flagged tasks and
// returns them oldest first.
func (e *env) offerOpen(n int) []int64 {
	e.t.Helper()
	e.setSettings(`{"retro_min_tasks": 1}`)
	ids := e.seedFlagged(n)
	e.retroClose()
	if _, ok := e.openOffer(); !ok {
		e.t.Fatal("no offer opened")
	}
	return ids
}

func retroTask() PlanTask {
	return PlanTask{Spec: "look at how the workers keep missing the docs", Retro: true}
}

// TestRetroPlanCreateBindsTheOffer: plan_create takes one retro task,
// marks it, binds it to the open offer and moves the cursor to the
// offer's last task (§14.1); a second retro finds the offer taken.
func TestRetroPlanCreateBindsTheOffer(t *testing.T) {
	e := newEnv(t)
	ids := e.offerOpen(3)
	res := e.createPlan([]PlanTask{retroTask()})
	task := res.Tasks[0].TaskID
	if got := e.int("SELECT retro FROM tasks WHERE id = ?", task); got != 1 {
		t.Errorf("task retro = %d, want 1", got)
	}
	if got := e.int("SELECT COALESCE(retro_task_id, 0) FROM retro_offers WHERE project_id = ?", e.project); got != task {
		t.Errorf("offer bound to %d, want task %d", got, task)
	}
	if got := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); got != ids[2] {
		t.Errorf("cursor at %d, want the offer's last task %d", got, ids[2])
	}
	if res.State != "active" || res.Tasks[0].JobID == 0 {
		t.Errorf("retro plan = %+v, want active with its work queued", res)
	}
	_, err := e.eng.CreatePlan(e.ctx, e.project, "again", []PlanTask{retroTask()})
	if err == nil || !strings.Contains(err.Error(), "already has task") {
		t.Errorf("second retro = %v, want the offer named taken", err)
	}
}

// TestRetroPlanCreateRefusals: each refusal of §14.1, with nothing
// written, and plan_amend never adds a retro.
func TestRetroPlanCreateRefusals(t *testing.T) {
	e := newEnv(t)
	_, err := e.eng.CreatePlan(e.ctx, e.project, "retro", []PlanTask{retroTask()})
	if err == nil || !strings.Contains(err.Error(), "no retro offer is open") {
		t.Errorf("retro with no offer = %v, want no open offer", err)
	}
	e.offerOpen(2)
	with := func(f func(*PlanTask)) []PlanTask {
		rt := retroTask()
		f(&rt)
		return []PlanTask{rt}
	}
	cases := []struct {
		name  string
		tasks []PlanTask
		want  string
	}{
		{"shares its plan", []PlanTask{retroTask(), {Spec: "other work"}}, "shares its plan"},
		{"another class", with(func(p *PlanTask) { p.Class = "answer" }), "implement task"},
		{"a check", with(func(p *PlanTask) { p.Check = "make lint" }), "a check"},
		{"deps", with(func(p *PlanTask) { p.Deps = []string{"1"} }), "deps"},
		{"skills", with(func(p *PlanTask) { p.Skills = []string{"go"} }), "skills"},
		{"extra repositories", with(func(p *PlanTask) { p.ExtraRepos = []ExtraRepo{} }), "extra repositories"},
		{"tool grants", with(func(p *PlanTask) { p.ToolGrants = []string{"Bash(git add:*)"} }), "tool grants"},
		{"closes", with(func(p *PlanTask) { p.Closes = []int64{4} }), "closes"},
	}
	plans := e.int("SELECT COUNT(*) FROM plans")
	for _, c := range cases {
		_, err := e.eng.CreatePlan(e.ctx, e.project, "retro", c.tasks)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q named", c.name, err, c.want)
		}
	}
	if got := e.int("SELECT COUNT(*) FROM plans"); got != plans {
		t.Errorf("plans = %d after refusals, want %d", got, plans)
	}
	if n := e.int("SELECT COUNT(*) FROM retro_offers WHERE retro_task_id IS NOT NULL"); n != 0 {
		t.Errorf("bound offers = %d after refusals, want none", n)
	}

	res := e.createPlan(nTasks(1))
	_, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{Add: []PlanTask{retroTask()}, Caller: "foreman"})
	if err == nil || !strings.Contains(err.Error(), "never adds a retro") {
		t.Errorf("amend adding a retro = %v, want it refused", err)
	}
	if n := e.int("SELECT COUNT(*) FROM tasks WHERE retro = 1"); n != 0 {
		t.Errorf("retro tasks after the refused amend = %d, want none", n)
	}
}

// TestRetroOutcomesStayOutOfTheRecord: a retro's work and review add
// nothing to the outcome record (§14.3), where the same run of an
// ordinary task counts.
func TestRetroOutcomesStayOutOfTheRecord(t *testing.T) {
	for _, retro := range []bool{false, true} {
		e := newEnv(t)
		author := e.retroAgented("author", "anthropic", "implement")
		reviewer := e.retroAgented("reviewer", "google", "implement", "review")
		tasks := nTasks(1)
		if retro {
			e.offerOpen(1)
			tasks = []PlanTask{retroTask()}
		}
		res := e.createPlan(tasks)
		e.runTaskToDone(res.Tasks[0].TaskID, author, reviewer)
		n := e.int("SELECT COUNT(*) FROM outcomes WHERE class <> 'plan'")
		if retro && n != 0 {
			t.Errorf("retro outcome rows = %d, want none", n)
		}
		if !retro && n == 0 {
			t.Error("an ordinary task recorded no outcome: the comparison proves nothing")
		}
	}
}

// TestRetroWithNoChangeIsRetiredByTheEngine: a retro whose done run
// changed nothing is retired (§14.2, §6.2), the engine its caller and
// retro_no_change its reason, with no review queued; an ordinary task
// with no diff gets a fix round, and no review either.
func TestRetroWithNoChangeIsRetiredByTheEngine(t *testing.T) {
	unchanged := Completion{Result: `{"status":"done","summary":"nothing to change","unchanged":true}`, CheckResult: passCheck}
	for _, retro := range []bool{true, false} {
		e := newEnv(t)
		author := e.retroAgented("author", "anthropic", "implement")
		tasks := nTasks(1)
		if retro {
			e.offerOpen(1)
			tasks = []PlanTask{retroTask()}
		}
		task := e.createPlan(tasks).Tasks[0].TaskID
		g := e.leaseAny(author)
		if g == nil {
			t.Fatal("no work job to lease")
		}
		if ans := e.complete(g, unchanged); ans != AnsOK {
			t.Fatalf("complete: %s", ans)
		}
		state := e.str("SELECT state FROM tasks WHERE id = ?", task)
		reviews := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'review'", task)
		if !retro {
			fixes := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix' AND round = ?", task, roundFix)
			if state != taskRunning || reviews != 0 || fixes != 1 {
				t.Errorf("ordinary task: state %q, %d reviews, %d fix rounds; want running, none, one", state, reviews, fixes)
			}
			continue
		}
		if state != taskRetired || reviews != 0 {
			t.Errorf("retro: state %q, %d reviews; want retired with none", state, reviews)
		}
		evs := e.retroEvents(evTaskRetired)
		if len(evs) != 1 || evs[0].Caller != RetireByEngine || evs[0].Reason != RetroNoChange {
			t.Errorf("task_retired = %+v, want the engine's retro_no_change", evs)
		}
	}
}

// TestStartRetroCursors: after a recovery with no snapshot each
// project's cursor starts at its newest task, and a cursor that stands
// is left alone.
func TestStartRetroCursors(t *testing.T) {
	e := newEnv(t)
	newest := e.addTask("{}")
	if err := e.eng.StartRetroCursors(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); got != newest {
		t.Errorf("cursor at %d, want the newest task %d", got, newest)
	}
	e.addTask("{}")
	if err := e.eng.StartRetroCursors(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.int("SELECT task_id FROM retro_cursors WHERE project_id = ?", e.project); got != newest {
		t.Errorf("a standing cursor moved to %d", got)
	}
}

// TestStatusShowsTheOpenRetroOffer: status lists the project's open
// offer with its tasks, their titles, skills and flags (§14.5), and a
// bound offer is no longer open.
func TestStatusShowsTheOpenRetroOffer(t *testing.T) {
	e := newEnv(t)
	if st, err := e.eng.Status(e.ctx, e.project); err != nil || len(st.RetroOffers) != 0 {
		t.Fatalf("status before an offer = %+v, %v; want no offer", st.RetroOffers, err)
	}
	ids := e.offerOpen(2)
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.RetroOffers) != 1 || st.RetroOffers[0].ProjectID != e.project || len(st.RetroOffers[0].Tasks) != 2 {
		t.Fatalf("status offers = %+v, want one offer of project %d with 2 tasks", st.RetroOffers, e.project)
	}
	got := st.RetroOffers[0].Tasks[0]
	if got.ID != ids[0] || got.Title != "settled work" || fmt.Sprint(got.Skills) != "[go]" || fmt.Sprint(got.Flags) != "[needs_help]" {
		t.Errorf("offered task = %+v, want task %d settled work, skills [go], flags [needs_help]", got, ids[0])
	}
	e.createPlan([]PlanTask{retroTask()})
	if st, err := e.eng.Status(e.ctx, e.project); err != nil || len(st.RetroOffers) != 0 {
		t.Errorf("status after the bind = %+v, %v; want no open offer", st.RetroOffers, err)
	}
}

// TestRetroMarkCountsOnceSettled: retro_mark records retro_marked on the
// task with the trimmed reason, a plain log record that wakes nobody; a
// task marked before it settles is not counted until it has, and then
// it is offered with the flag marked, as a settled task marked after its
// close is (§14.1).
func TestRetroMarkCountsOnceSettled(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"retro_min_tasks": 2}`)
	e.clock.Advance(time.Minute)
	early := e.seedSettled(taskRunning, e.clock.Now())
	e.exec("UPDATE tasks SET settled_at = NULL WHERE id = ?", early)
	if err := e.eng.RetroMark(e.ctx, e.project, early, "  the spec named no files,\nand the worker guessed  "); err != nil {
		t.Fatalf("mark an unsettled task: %v", err)
	}
	evs := e.retroEvents(evRetroMarked)
	if len(evs) != 1 || evs[0].Reason != "the spec named no files,\nand the worker guessed" {
		t.Fatalf("retro_marked = %+v, want the trimmed reason", evs)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND task_id = ? AND project_id = ?", evRetroMarked, early, e.project); n != 1 {
		t.Errorf("retro_marked on task %d = %d events, want one on the task", early, n)
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox i JOIN events v ON v.id = i.event_id WHERE v.kind = ?", evRetroMarked); n != 0 {
		t.Errorf("retro_marked inbox rows = %d, want none: a mark wakes nobody", n)
	}

	e.clock.Advance(time.Minute)
	settled := e.seedSettled(taskDone, e.clock.Now())
	if err := e.eng.RetroMark(e.ctx, e.project, settled, "a pattern across tasks that went well"); err != nil {
		t.Fatalf("mark a settled task after the cursor: %v", err)
	}
	e.retroClose()
	if offer, ok := e.openOffer(); ok {
		t.Fatalf("offer with the marked task unsettled = %v, want none: one flagged task is below the threshold", offeredIDs(offer))
	}

	e.clock.Advance(time.Minute)
	e.exec("UPDATE tasks SET state = ?, settled_at = ? WHERE id = ?", taskRetired, fmtTime(e.clock.Now()), early)
	e.retroClose()
	offer, ok := e.openOffer()
	if !ok || !equalIDs(offeredIDs(offer), []int64{settled, early}) {
		t.Fatalf("offer = %v, want both marked tasks once settled", offeredIDs(offer))
	}
	for _, o := range offer {
		if strings.Join(o.Flags, ",") != flagMarked {
			t.Errorf("task %d offered with flags %v, want marked", o.TaskID, o.Flags)
		}
	}
}

// TestRetroMarkRefusals: retro_mark refuses an empty reason or one over
// 512 bytes, a fourth mark, a task of another project, one that is no
// implement task, a retro task, and a settled task at or before the
// cursor, recording nothing for any of them (§14.1).
func TestRetroMarkRefusals(t *testing.T) {
	e := newEnv(t)
	refused := func(name string, task int64, reason, want string) {
		t.Helper()
		before := len(e.retroEvents(evRetroMarked))
		err := e.eng.RetroMark(e.ctx, e.project, task, reason)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: mark = %v, want a refusal naming %q", name, err, want)
		}
		if after := len(e.retroEvents(evRetroMarked)); after != before {
			t.Errorf("%s: a refused mark recorded %d events", name, after-before)
		}
	}

	refused("empty reason", e.task, "", "reason is required")
	refused("blank reason", e.task, " \n\t ", "reason is required")
	refused("long reason", e.task, strings.Repeat("x", 513), "over the 512-byte bound")
	if err := e.eng.RetroMark(e.ctx, e.project, e.task, strings.Repeat("y", 512)); err != nil {
		t.Errorf("a 512-byte reason was refused: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := e.eng.RetroMark(e.ctx, e.project, e.task, "again"); err != nil {
			t.Fatalf("mark %d: %v", i+2, err)
		}
	}
	refused("fourth mark", e.task, "once more", "holds 3 marks")
	refused("unknown task", 9999, "why", "not found")

	answer := e.addTask("{}")
	e.exec("UPDATE tasks SET class = 'answer' WHERE id = ?", answer)
	refused("no implement task", answer, "why", "only an implement task")

	retro := e.addTask("{}")
	e.exec("UPDATE tasks SET retro = 1 WHERE id = ?", retro)
	refused("retro task", retro, "why", "is a retro")
	// An open retro task holds the offer back; settle it.
	e.exec("UPDATE tasks SET state = ?, settled_at = ? WHERE id = ?", taskRetired, seedTS, retro)

	other := e.int(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES ('https://example.invalid/other.git', 'main', '{}', 'claude', 'sonnet', ?, ?) RETURNING id`, seedTS, seedTS)
	otherPlan := e.int(`INSERT INTO plans (project_id, title, state, created_at, updated_at) VALUES (?, 'p', 'active', ?, ?) RETURNING id`, other, seedTS, seedTS)
	foreign := e.int(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
		VALUES (?, 't', 's', '', 'implement', 'ready', 'main', '{}', ?, ?) RETURNING id`, otherPlan, seedTS, seedTS)
	refused("another project's task", foreign, "why", "another project")

	// The cursor: a declined offer's tasks, and the older one it left
	// out, are at or before it; a task that settles after is not.
	ids := e.offerOpen(13)
	if _, err := e.eng.DeclineRetroOffer(e.ctx, e.project, "not now"); err != nil {
		t.Fatal(err)
	}
	refused("the cursor's own task", ids[len(ids)-1], "why", "at or before the retro cursor")
	refused("a task the offer left out", ids[0], "why", "at or before the retro cursor")
	e.clock.Advance(time.Minute)
	fresh := e.seedSettled(taskRetired, e.clock.Now())
	if err := e.eng.RetroMark(e.ctx, e.project, fresh, "after the cursor"); err != nil {
		t.Errorf("a task settled after the cursor was refused: %v", err)
	}
}

// TestKeepRetroOutside: the engine keeps what fits of a retro's outside
// findings (§14.2) — an unknown about or no offered task drops the
// entry, a longer text is cut with the cut marked inside its bound,
// entries past the fifth of the list are dropped by their place, an
// earlier dropped entry included — and counts every entry dropped.
func TestKeepRetroOutside(t *testing.T) {
	offered := map[int64]bool{3: true, 4: true}
	long := strings.Repeat("é", 400) // 800 bytes
	entry := func(about, tasks, text string) string {
		return `{"about":"` + about + `","tasks":` + tasks + `,"text":"` + text + `"}`
	}
	raw := "[" + strings.Join([]string{
		entry("brigada", "[3]", "the contract"),
		entry("compiler", "[3]", "unknown about"),
		entry("project", "[9]", "names no offered task"),
		entry("agent", `[9, "#4", 4, 3]`, long),
		`"not an entry"`,
		entry("brigada", "[4]", "sixth, valid but past the fifth"),
		entry("brigada", "[4]", "seventh"),
	}, ",") + "]"
	kept, dropped := keepRetroOutside(json.RawMessage(raw), offered)
	if len(kept) != 2 || dropped != 5 {
		t.Fatalf("kept %d, dropped %d; want 2 kept and 5 dropped: %+v", len(kept), dropped, kept)
	}
	if k := kept[0]; k.About != "brigada" || !equalIDs(k.Tasks, []int64{3}) || k.Text != "the contract" {
		t.Errorf("first kept = %+v, want the entry as given", k)
	}
	k := kept[1]
	if k.About != "agent" || !equalIDs(k.Tasks, []int64{4, 3}) {
		t.Errorf("second kept = %+v, want the offered tasks alone, each once", k)
	}
	if len(k.Text) > 512 || !strings.HasSuffix(k.Text, retroOutsideCut) || !utf8.ValidString(k.Text) {
		t.Errorf("cut text = %d bytes %q, want at most 512 with the cut marked", len(k.Text), k.Text)
	}
	var five []string
	for i := 0; i < 6; i++ {
		five = append(five, entry("project", "[3]", fmt.Sprint("entry ", i+1)))
	}
	kept, dropped = keepRetroOutside(json.RawMessage("["+strings.Join(five, ",")+"]"), offered)
	if len(kept) != 5 || dropped != 1 || kept[4].Text != "entry 5" {
		t.Errorf("six valid entries: kept %+v, dropped %d; want the first five and one dropped", kept, dropped)
	}
	if kept, dropped := keepRetroOutside(json.RawMessage(`"no list"`), offered); kept != nil || dropped != 1 {
		t.Errorf("no list: kept %v, dropped %d; want none kept and one dropped", kept, dropped)
	}
	if kept, dropped := keepRetroOutside(nil, offered); kept != nil || dropped != 0 {
		t.Errorf("absent: kept %v, dropped %d; want nothing", kept, dropped)
	}
}

// retroOutsideResult is a done result carrying outside findings on the
// offered task given and one entry the engine drops.
func retroOutsideResult(task int64, extra string) string {
	return fmt.Sprintf(`{"status":"done","summary":"s","commit_message":"retro: s"%s,"outside":[{"about":"agent","tasks":[%d],"text":"the CLI drops the last line"},{"about":"weather","tasks":[%d],"text":"x"}]}`,
		extra, task, task)
}

// TestRetroOutsideRecordedOnNoChange: a retro that changed nothing
// records retro_outside from the result that ended it, marked not
// reviewed (§14.2), before its retirement; a plain log record.
func TestRetroOutsideRecordedOnNoChange(t *testing.T) {
	e := newEnv(t)
	author := e.retroAgented("author", "anthropic", "implement")
	ids := e.offerOpen(1)
	task := e.createPlan([]PlanTask{retroTask()}).Tasks[0].TaskID
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("no work job to lease")
	}
	c := Completion{Result: retroOutsideResult(ids[0], `,"unchanged":true`), CheckResult: passCheck}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete: %s", ans)
	}
	p, ok := e.taskEvent(task, evRetroOutside)
	if !ok || len(p.Outside) != 1 || p.Count != 1 || !p.NotReviewed {
		t.Fatalf("retro_outside = %+v (%v), want one finding, one dropped, not reviewed", p, ok)
	}
	if f := p.Outside[0]; f.About != "agent" || !equalIDs(f.Tasks, ids) || f.Text != "the CLI drops the last line" {
		t.Errorf("finding = %+v, want the result's", f)
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox fi JOIN events ev ON ev.id = fi.event_id WHERE ev.kind = ?", evRetroOutside); n != 0 {
		t.Errorf("retro_outside is in the foreman's inbox %d times, want a plain log record", n)
	}
	if got := e.str("SELECT state FROM tasks WHERE id = ?", task); got != taskRetired {
		t.Errorf("state = %q, want retired", got)
	}
	// The plan's close carries the findings, and the foreman's wake line
	// gives them as data (§14.5, §1.4).
	done := e.retroEvents(evPlanDone)
	if len(done) == 0 {
		t.Fatal("no plan_done")
	}
	last := done[len(done)-1]
	if len(last.Outside) != 1 || last.Count != 1 || !last.NotReviewed {
		t.Errorf("plan_done outside = %+v, want the finding, one dropped, not reviewed", last)
	}
	b, err := json.Marshal(last)
	if err != nil {
		t.Fatal(err)
	}
	line := wakeEventText(evPlanDone, string(b))
	want := fmt.Sprintf("\n- about agent; tasks #%d: the CLI drops the last line", ids[0])
	if !strings.Contains(line, "Outside findings of the retro (not reviewed)") || !strings.HasSuffix(line, want) {
		t.Errorf("wake line = %q, want the finding %q", line, want)
	}
}

// TestRetroOutsideRecordedOnLanding: a landed retro records retro_outside
// from the result behind its approved head, reviewed (§14.2); a retro
// whose result carries none, and an ordinary task, record nothing.
func TestRetroOutsideRecordedOnLanding(t *testing.T) {
	for _, carries := range []bool{true, false} {
		e, author := retroApplyEnv(t, "")
		e.exec(`UPDATE retro_offers SET tasks = '[{"task_id":41,"flags":["marked"]}]' WHERE retro_task_id = ?`, e.task)
		if carries {
			b, err := json.Marshal(map[string]string{"result": retroOutsideResult(41, "")})
			if err != nil {
				t.Fatal(err)
			}
			e.exec(`UPDATE jobs SET result = ? WHERE id = (SELECT MAX(id) FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix'))`, string(b), e.task)
		}
		e.landRetro(author, "pushed", retroTexts())
		p, ok := e.taskEvent(e.task, evRetroOutside)
		if !carries {
			if ok {
				t.Errorf("a result with no findings recorded retro_outside %+v", p)
			}
			continue
		}
		if !ok || len(p.Outside) != 1 || p.Count != 1 || p.NotReviewed {
			t.Fatalf("retro_outside = %+v (%v), want one reviewed finding, one dropped", p, ok)
		}
		if f := p.Outside[0]; f.About != "agent" || !equalIDs(f.Tasks, []int64{41}) {
			t.Errorf("finding = %+v, want the approved result's", f)
		}
		done := e.retroEvents(evPlanDone)
		if len(done) != 1 || len(done[0].Outside) != 1 || done[0].NotReviewed {
			t.Errorf("plan_done = %+v, want the landed retro's finding", done)
		}
	}
}

// retroOutsideLandingEnv is retroApplyEnv with the retro's offer holding
// task 41 and its approved result carrying outside findings on it.
func retroOutsideLandingEnv(t *testing.T, gate string) (*env, int64) {
	t.Helper()
	e, author := retroApplyEnv(t, gate)
	e.exec(`UPDATE retro_offers SET tasks = '[{"task_id":41,"flags":["marked"]}]' WHERE retro_task_id = ?`, e.task)
	b, err := json.Marshal(map[string]string{"result": retroOutsideResult(41, "")})
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET result = ? WHERE id = (SELECT MAX(id) FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix'))`, string(b), e.task)
	return e, author
}

// outsideEvents reads a task's retro_outside events, oldest first.
func (e *env) outsideEvents(task int64) []eventPayload {
	e.t.Helper()
	var out []eventPayload
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT payload FROM events WHERE kind = ? AND task_id = ? ORDER BY id", evRetroOutside, task)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			var p eventPayload
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// TestRetroOutsideFollowsTheLandingThatStands: a waiting retro landing
// that is forgotten withdraws its findings, and the landing written again
// records them anew, so the latest record stands (§14.2, §9); a repeat of
// the standing record records nothing.
func TestRetroOutsideFollowsTheLandingThatStands(t *testing.T) {
	e, author := retroOutsideLandingEnv(t, GateAsk)
	e.landRetro(author, "waiting", retroTexts())
	if evs := e.outsideEvents(e.task); len(evs) != 1 || len(evs[0].Outside) != 1 {
		t.Fatalf("after the landing: retro_outside = %+v, want one with the finding", evs)
	}
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return recordLandedRetroOutsideTx(tx, e.project, e.task, e.clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if evs := e.outsideEvents(e.task); len(evs) != 1 {
		t.Fatalf("a repeat of the standing record recorded again: %+v", evs)
	}
	// The stale waiting ref forgets the landing and lands it again.
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return e.eng.forgetWaitingLandingsTx(tx, e.project, "main", 0, e.clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	evs := e.outsideEvents(e.task)
	if len(evs) != 2 || !evs[1].Withdrawn || len(evs[1].Outside) != 0 {
		t.Fatalf("after the forget: retro_outside = %+v, want the findings withdrawn", evs)
	}
	e.landRetro(author, "waiting", retroTexts())
	evs = e.outsideEvents(e.task)
	if len(evs) != 3 || evs[2].Withdrawn || len(evs[2].Outside) != 1 || evs[2].Outside[0].Text != "the CLI drops the last line" {
		t.Fatalf("after the re-land: retro_outside = %+v, want the findings standing again", evs)
	}
	// Forgetting again withdraws once, however often it runs.
	for i := 0; i < 2; i++ {
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			return withdrawRetroOutsideTx(tx, e.project, e.task, e.clock.Now())
		}); err != nil {
			t.Fatal(err)
		}
	}
	if evs := e.outsideEvents(e.task); len(evs) != 4 || !evs[3].Withdrawn {
		t.Errorf("withdrawn twice: retro_outside = %+v, want one withdrawal", evs)
	}
}

// TestRetroOutsideRecordedOnTrailerLanding: a retro the user landed by
// hand, found by its trailer, records its findings from the result
// behind its approved head (§14.2).
func TestRetroOutsideRecordedOnTrailerLanding(t *testing.T) {
	e, _ := retroOutsideLandingEnv(t, GateNever)
	e.trailerOK(e.task)
	// trailerOK names the head in the result; the findings ride with it.
	branch := e.str("SELECT branch FROM tasks WHERE id = ?", e.task)
	b, err := json.Marshal(map[string]string{"result": retroOutsideResult(41, `,"head":"`+trailerHead+`","branch":"`+branch+`"`)})
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET result = ? WHERE id = (SELECT MAX(id) FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix'))`, string(b), e.task)
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	evs := e.outsideEvents(e.task)
	if len(evs) != 1 || len(evs[0].Outside) != 1 || evs[0].Count != 1 || evs[0].NotReviewed {
		t.Fatalf("retro_outside = %+v, want one reviewed finding, one dropped", evs)
	}
}

// TestRetroReviewCarriesTheOutsideFindings: a retro's review prompt
// carries the outside findings of the result under review (§14.2), and
// its re-review those of the fix round.
func TestRetroReviewCarriesTheOutsideFindings(t *testing.T) {
	e := newEnv(t)
	ids := e.offerOpen(1)
	task := e.createPlan([]PlanTask{retroTask()}).Tasks[0].TaskID
	author := e.retroAgented("author", "anthropic", "implement")
	reviewer := e.retroAgented("reviewer", "google", "implement", "review")
	g := e.leaseAny(author)
	if g == nil || g.TaskID != task {
		t.Fatalf("the retro's work was not leased: %+v", g)
	}
	if ans := e.complete(g, Completion{Result: retroOutsideResult(ids[0], `,"head":"h1","branch":"`+branchOf(task)+`"`), CheckResult: passCheck, SessionID: "hs-author-1"}); ans != AnsOK {
		t.Fatalf("complete the retro's work: %s", ans)
	}
	rp := e.str("SELECT prompt FROM jobs WHERE task_id = ? AND kind = 'review'", task)
	want := fmt.Sprintf("<retro-outside>\n1. about agent; tasks #%d:\nthe CLI drops the last line\n(1 entries dropped", ids[0])
	if !strings.Contains(rp, want) {
		t.Errorf("review prompt lacks the outside findings %q", want)
	}
	if !strings.Contains(rp, "Judge each one: a\n  finding a listed file could fix") {
		t.Error("review prompt lacks the reviewer's outside contract line")
	}
	if strings.Count(rp, "<retro-outside>") != 1 {
		t.Errorf("review prompt carries %d outside sections, want one", strings.Count(rp, "<retro-outside>"))
	}
	rg := e.leaseAny(reviewer)
	if rg == nil || rg.Kind != KindReview {
		t.Fatalf("the review was not leased: %+v", rg)
	}
	if ans := e.complete(rg, Completion{Result: changesVerdict, SessionID: "hs-reviewer-1"}); ans != AnsOK {
		t.Fatalf("complete the review: %s", ans)
	}
	fix := e.authorLease(author)
	if fix == nil || fix.Kind != KindFix {
		t.Fatalf("the fix round was not leased: %+v", fix)
	}
	fixed := `{"status":"done","summary":"s","head":"h2","branch":"` + branchOf(task) + `","outside":[{"about":"project","tasks":[` + fmt.Sprint(ids[0]) + `],"text":"the check is slow"}]}`
	if ans := e.complete(fix, Completion{Result: fixed, CheckResult: passCheck, SessionID: "hs-author-2"}); ans != AnsOK {
		t.Fatalf("complete the fix round: %s", ans)
	}
	rr := e.str("SELECT prompt FROM jobs WHERE task_id = ? AND kind = 'review' ORDER BY id DESC LIMIT 1", task)
	if mode := e.str("SELECT mode FROM jobs WHERE task_id = ? AND kind = 'review' ORDER BY id DESC LIMIT 1", task); mode != string(ModeSession) {
		t.Fatalf("second review mode = %q, want the reviewer's session resumed", mode)
	}
	if !strings.Contains(rr, "about project; tasks #"+fmt.Sprint(ids[0])+":\nthe check is slow") || strings.Contains(rr, "the CLI drops") {
		t.Errorf("re-review prompt does not carry the fix round's findings alone: %.300q", rr[max(0, len(rr)-600):])
	}
}
