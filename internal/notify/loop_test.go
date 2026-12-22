package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/store"
)

func TestLoopCursorSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")

	st := openStore(t, ctx, path)
	seedProject(t, ctx, st)
	// A log the engine might have written: routine events interleaved
	// with the two kinds that notify.
	appendEvent(t, ctx, st, "job_created", 0, 0, "{}")
	appendEvent(t, ctx, st, KindTaskCheckFailed, 0, 1, `{"status":"needs_user","reason":"exit 1"}`)
	appendEvent(t, ctx, st, "task_running", 0, 1, "{}")
	appendEvent(t, ctx, st, KindPlanDone, 0, 2, `{"status":"done"}`)

	fake := &Fake{}
	if err := NewLoop(st, fake, nil).Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 2 {
		t.Fatalf("delivered %d notifications %v, want 2", len(notes), notes)
	}
	if notes[0] != (Note{"brigada", "task #1 needs you: exit 1"}) {
		t.Errorf("note 0 = %+v", notes[0])
	}
	if notes[1] != (Note{"brigada", "plan #1 done: Ship it"}) {
		t.Errorf("note 1 = %+v", notes[1])
	}
	if got := cursorOf(t, ctx, st); got != 4 {
		t.Fatalf("cursor = %d, want 4 (the last event read)", got)
	}
	st.Close()

	// A restart with the cursor already persisted: nothing old is
	// re-notified, and a new event is neither missed nor duplicated.
	st = openStore(t, ctx, path)
	defer st.Close()
	fresh := &Fake{}
	if err := NewLoop(st, fresh, nil).Flush(ctx); err != nil {
		t.Fatalf("flush after restart: %v", err)
	}
	if n := fresh.Notes(); len(n) != 0 {
		t.Fatalf("restart re-notified %v, want nothing old", n)
	}
	appendEvent(t, ctx, st, KindTaskNeedsHelp, 0, 2, `{"status":"needs_user","question":"which way?"}`)
	if err := NewLoop(st, fresh, nil).Flush(ctx); err != nil {
		t.Fatalf("flush the new event: %v", err)
	}
	if n := fresh.Notes(); len(n) != 1 || n[0] != (Note{"brigada", "task #2 needs you: which way?"}) {
		t.Fatalf("after restart: notes %v, want exactly the new event once", n)
	}
}

func TestLoopFlushDeliversPending(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)

	appendEvent(t, ctx, st, KindReviewChanges, 0, 1, `{"status":"needs_user","findings":"the retry loop"}`)
	appendEvent(t, ctx, st, KindReviewNoVerdict, 0, 1, `{"status":"needs_user","reason":"empty verdict"}`)

	fake := &Fake{}
	loop := NewLoop(st, fake, nil)
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 2 ||
		notes[0] != (Note{"brigada", "task #1 needs you: the retry loop"}) ||
		notes[1] != (Note{"brigada", "task #1 needs you: empty verdict"}) {
		t.Fatalf("notes %v, want both pending events in order", notes)
	}
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if n := fake.Notes(); len(n) != 2 {
		t.Fatalf("second flush delivered %d more: %v", len(n)-2, n)
	}
}

func TestLoopFailingNotifierDoesNotStall(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)

	for i := 0; i < 3; i++ {
		appendEvent(t, ctx, st, KindTaskCheckFailed, 0, 1,
			fmt.Sprintf(`{"status":"needs_user","reason":"failure %d"}`, i+1))
	}

	fake := &Fake{Err: errors.New("no banner service")}
	loop := NewLoop(st, fake, nil)
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush with a broken notifier = %v, want the failure logged, not fatal", err)
	}
	if n := fake.Notes(); len(n) != 3 {
		t.Fatalf("attempted %d notifications, want 3", len(n))
	}
	if got := cursorOf(t, ctx, st); got != 3 {
		t.Fatalf("cursor = %d, want 3: it advances past failed deliveries", got)
	}

	// The notifier heals; only what arrived since the cursor notifies —
	// the broken three never repeat.
	fake.Err = nil
	appendEvent(t, ctx, st, KindTaskFailed, 0, 1, `{"status":"needs_user","reason":"still down"}`)
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush after healing: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 4 || notes[3] != (Note{"brigada", "task #1 needs you: still down"}) {
		t.Fatalf("notes %v, want only the new event after the cursor", notes)
	}
}

// TestLoopRefusedSettingKeepsItsResetCommand: the banner of an agent
// broken for a setting names the variable and ends with the whole reset
// command, however long the text and with a long model name; only the text
// between them is cut. Every other broken reason keeps its old banner.
func TestLoopRefusedSettingKeepsItsResetCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil)
	banner := func(model, reason string) string {
		t.Helper()
		payload, err := json.Marshal(map[string]string{"harness": "opencode", "model": model, "reason": reason})
		if err != nil {
			t.Fatal(err)
		}
		appendEvent(t, ctx, st, KindAgentBroken, 0, 0, string(payload))
		if err := loop.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		notes := fake.Notes()
		return notes[len(notes)-1].Body
	}
	const start = "agent broken, unusable setting OPENCODE_CONFIG_CONTENT: "
	for _, model := range []string{"m", "opencode-go/glm-5.3", "a-vendor/" + strings.Repeat("long-model-", 7) + "name"} {
		end := "; fix it, then `brigada agents reset opencode/" + model + "`"
		for _, text := range []string{"not JSON", strings.Repeat("not valid JSON ", 40), strings.Repeat("кривой JSON ", 40)} {
			body := banner(model, "unusable setting OPENCODE_CONFIG_CONTENT: "+text+end)
			if !strings.HasPrefix(body, strings.TrimSpace(start)) || !strings.HasSuffix(body, end) || len(body) > bodyLimit || !utf8.ValidString(body) {
				t.Errorf("body (%d bytes) = %q\nwant %q first, %q last, at most %d bytes", len(body), body, start, end, bodyLimit)
			}
		}
		if len(start)+len("not JSON")+len(end) <= bodyLimit {
			if got, want := banner(model, "unusable setting OPENCODE_CONFIG_CONTENT: not JSON"+end), start+"not JSON"+end; got != want {
				t.Errorf("body = %q\nwant   %q", got, want)
			}
		}
	}
	if got, want := banner("m", "auth"), "agent broken, opencode/m: auth: fix it, then `brigada agent reset opencode/m`"; got != want {
		t.Errorf("body = %q\nwant   %q", got, want)
	}
	// The adapter's own Text for an unreadable OPENCODE_CONFIG_CONTENT
	// (internal/adapter/opencode), with the agent opencode/opencode-go/
	// glm-5.3: the restart stays named and the body ends with the whole
	// reset command. This case passes on the old code too — nothing of
	// this package changes with the adapter's wording.
	const opencodeText = "correct it and restart brigada; not valid JSON (comments and trailing commas are not accepted), from the environment"
	end := "; fix it, then `brigada agents reset opencode/opencode-go/glm-5.3`"
	body := banner("opencode-go/glm-5.3", "unusable setting OPENCODE_CONFIG_CONTENT: "+opencodeText+end)
	if !strings.Contains(body, "correct it and restart brigada") || !strings.HasSuffix(body, end) || len(body) > bodyLimit {
		t.Errorf("body (%d bytes) = %q\nwant the restart kept and %q last, at most %d bytes", len(body), body, end, bodyLimit)
	}
}

// TestLoopCLITooOldKeepsItsResetCommand: the banner of an agent broken
// because Claude Code is too old names the pair and ends with the whole
// update-and-reset command, without a second command or a pair prefix.
func TestLoopCLITooOldKeepsItsResetCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil)
	for _, model := range []string{"opus", "a-vendor/" + strings.Repeat("long-model-", 7) + "name"} {
		reason := "CLI too old: Claude Code has no `--tools`, which limits a turn's tools; update it, then `brigada agents reset claude/" + model + "`"
		payload, err := json.Marshal(map[string]string{"harness": "claude", "model": model, "reason": reason})
		if err != nil {
			t.Fatal(err)
		}
		appendEvent(t, ctx, st, KindAgentBroken, 0, 0, string(payload))
		if err := loop.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		notes := fake.Notes()
		body := notes[len(notes)-1].Body
		end := "; update it, then `brigada agents reset claude/" + model + "`"
		if !strings.HasPrefix(body, "agent broken, CLI too old:") || !strings.HasSuffix(body, end) || len(body) > bodyLimit {
			t.Errorf("body (%d bytes) = %q, want the update-and-reset command whole and once", len(body), body)
		}
	}
}

// TestLoopRefusedHarnessKeepsItsResetCommand: the banner of an agent
// broken for a harness brigada refuses whole starts with the adapter's
// words and ends with the whole way back, for a short and a long model
// name; it says "fix it" nowhere, and carries exactly one reset command.
// The text is the dsh adapter's own (internal/adapter/dsh) and the ending
// the engine's (internal/engine): the literals are copied, as neither
// package is imported here.
func TestLoopRefusedHarnessKeepsItsResetCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil)
	const text = "unusable setting harness=dsh: run this agent on another harness (claude, codex, kimi, opencode or qwen-code); brigada refuses every dsh job until a verified isolation mechanism exists, because it cannot isolate the dsh CLI from the user's own dsh configuration and an unisolated job never runs"
	const middle = "; the agent stays out of rotation until brigada can isolate this harness"
	const start = "agent broken, unusable setting harness=dsh:"
	for _, model := range []string{"deepseek-flash", "a-vendor/" + strings.Repeat("long-model-", 7) + "name"} {
		end := "; once one exists, bring it back with `brigada agents reset dsh/" + model + "`"
		reason := text + middle + end
		payload, err := json.Marshal(map[string]string{"harness": "dsh", "model": model, "reason": reason})
		if err != nil {
			t.Fatal(err)
		}
		appendEvent(t, ctx, st, KindAgentBroken, 0, 0, string(payload))
		if err := loop.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		notes := fake.Notes()
		body := notes[len(notes)-1].Body
		// The adapter's words are cut to the room the ending leaves, so
		// only their start is pinned; the ending is pinned whole.
		if !strings.HasPrefix(body, start) || !strings.HasSuffix(body, end) {
			t.Errorf("body (%d bytes) = %q\nwant %q first, %q last", len(body), body, start, end)
		}
		if strings.Contains(body, "fix it") || strings.Count(body, "`brigada agent") != 1 {
			t.Errorf("body = %q\nwant no \"fix it\" and exactly one reset command", body)
		}
		if !utf8.ValidString(body) || len(body) > bodyLimit {
			t.Errorf("body (%d bytes, valid UTF-8 %t) is not valid UTF-8 within %d bytes: %q", len(body), utf8.ValidString(body), bodyLimit, body)
		}
	}
}

// TestLoopDeliversForemanReport covers a report's delivery (§3, §10):
// the banner carries the foreman's name and the report's first line,
// and — unlike a parked task's kinds — no gate holds it back.
func TestLoopDeliversForemanReport(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)

	appendEvent(t, ctx, st, "job_created", 0, 0, "{}")
	appendEvent(t, ctx, st, KindForemanReport, 1, 0,
		`{"report":"plan #1 done: merge task/1-1 then task/2-1\nnothing else needs you"}`)

	fake := &Fake{}
	if err := NewLoop(st, fake, nil).Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 1 || notes[0] != (Note{foremanTitle, "plan #1 done: merge task/1-1 then task/2-1"}) {
		t.Fatalf("notes %v, want the report's first line under the foreman's title", notes)
	}
}

// TestLoopReportEndsWithTheHistoryPointer covers the pointer a cut
// report view ends with (§9, §10): the banner keeps the report's first
// line and names the job whose history holds the whole text.
func TestLoopReportEndsWithTheHistoryPointer(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)

	// The report's event names the foreman job that wrote it, the way
	// the engine's own writes do.
	execSQL(t, st, `INSERT INTO jobs (id, project_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (9, 1, 'foreman', 'report:9', 'fresh', '', 'done', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
	execSQL(t, st, `INSERT INTO events (kind, project_id, job_id, payload, created_at)
		VALUES ('`+KindForemanReport+`', 1, 9, '{"report":"plan #1 done: merge task/1-1 then task/2-1\nnothing else needs you"}', '2026-10-13T00:00:00Z')`)

	fake := &Fake{}
	if err := NewLoop(st, fake, nil).Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	notes := fake.Notes()
	want := "plan #1 done: merge task/1-1 then task/2-1… (full: brigada history --job 9)"
	if len(notes) != 1 || notes[0] != (Note{foremanTitle, want}) {
		t.Fatalf("notes %v, want the first line with the pointer to job 9", notes)
	}
}

func TestLoopNoneNotifierStillAdvances(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	appendEvent(t, ctx, st, KindTaskCheckFailed, 0, 1, `{"status":"needs_user","reason":"exit 9"}`)

	if err := NewLoop(st, None{}, nil).Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := cursorOf(t, ctx, st); got != 1 {
		t.Fatalf("cursor = %d, want 1 even with notifications off", got)
	}
}

// cancelAfterK cancels the flush's context from inside the k-th
// notification — what a shutdown mid-pass looks like from inside the
// loop, landing between two events.
type cancelAfterK struct {
	fake   *Fake
	k      int
	seen   int
	cancel context.CancelFunc
}

func (c *cancelAfterK) Notify(ctx context.Context, title, body string) error {
	err := c.fake.Notify(ctx, title, body)
	c.seen++
	if c.seen == c.k {
		c.cancel()
	}
	return err
}

// TestLoopCursorAdvancesPerEvent stops the flush right after the third
// of five banners: the cursor must be at that third event — it advances
// one row at a time — so a crash mid-pass re-delivers at most the
// in-flight banner. The next flush delivers the remainder once: no
// duplicates, no gaps.
func TestLoopCursorAdvancesPerEvent(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	var ids []int64
	for i := 0; i < 5; i++ {
		ids = append(ids, appendEvent(t, ctx, st, KindTaskCheckFailed, 0, 1,
			fmt.Sprintf(`{"status":"needs_user","reason":"failure %d"}`, i+1)))
	}

	flushCtx, cancel := context.WithCancel(ctx)
	fake := &Fake{}
	loop := NewLoop(st, &cancelAfterK{fake: fake, k: 3, cancel: cancel}, nil)
	if err := loop.Flush(flushCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("flush with a cancelled context = %v, want context.Canceled", err)
	}
	if n := fake.Notes(); len(n) != 3 {
		t.Fatalf("delivered %d notifications before the cancel, want 3", len(n))
	}
	if got := cursorOf(t, ctx, st); got != ids[2] {
		t.Fatalf("cursor = %d, want %d: it stops at the last event processed", got, ids[2])
	}

	// The unprocessed events are not lost and nothing repeats: the next
	// flush delivers exactly the remainder.
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush after the cancel: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 5 {
		t.Fatalf("notes %v, want all five events delivered across the two flushes", notes)
	}
	for i, note := range notes {
		if want := fmt.Sprintf("task #1 needs you: failure %d", i+1); note.Body != want {
			t.Fatalf("note %d = %q, want %q: no duplicates, no gaps", i, note.Body, want)
		}
	}
	if got := cursorOf(t, ctx, st); got != ids[4] {
		t.Fatalf("cursor = %d, want %d", got, ids[4])
	}
}

// cancelErrAfterK succeeds for the first k-1 banners, then cancels the
// flush's context and returns an error — a shutdown landing inside the
// k-th banner's exec: the tool is killed mid-flight, no banner shows,
// and the loop must not advance past that event.
type cancelErrAfterK struct {
	fake   *Fake
	k      int
	seen   int
	err    error
	cancel context.CancelFunc
}

func (c *cancelErrAfterK) Notify(ctx context.Context, title, body string) error {
	c.seen++
	if c.seen == c.k {
		c.cancel()
		return c.err
	}
	return c.fake.Notify(ctx, title, body)
}

// TestLoopCancelledBannerIsNotDropped: a shutdown that kills the second
// banner's exec must not advance the cursor past that event — no banner
// showed, so advancing would lose it. The next flush delivers it once:
// no duplicates, no gaps.
func TestLoopCancelledBannerIsNotDropped(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	var ids []int64
	for i := 0; i < 3; i++ {
		ids = append(ids, appendEvent(t, ctx, st, KindTaskCheckFailed, 0, 1,
			fmt.Sprintf(`{"status":"needs_user","reason":"failure %d"}`, i+1)))
	}

	flushCtx, cancel := context.WithCancel(ctx)
	fake := &Fake{}
	loop := NewLoop(st, &cancelErrAfterK{fake: fake, k: 2,
		err: errors.New("killed by shutdown"), cancel: cancel}, nil)
	if err := loop.Flush(flushCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("flush = %v, want context.Canceled", err)
	}
	if got := cursorOf(t, ctx, st); got != ids[0] {
		t.Fatalf("cursor = %d, want %d: the killed banner's event stays past the cursor", got, ids[0])
	}

	// The killed event is not lost: the next flush delivers it and the
	// rest, exactly once each.
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush after the shutdown: %v", err)
	}
	notes := fake.Notes()
	if len(notes) != 3 {
		t.Fatalf("notes %v, want all three events delivered across the two flushes", notes)
	}
	for i, note := range notes {
		if want := fmt.Sprintf("task #1 needs you: failure %d", i+1); note.Body != want {
			t.Fatalf("note %d = %q, want %q: no duplicates, no gaps", i, note.Body, want)
		}
	}
	if got := cursorOf(t, ctx, st); got != ids[2] {
		t.Fatalf("cursor = %d, want %d", got, ids[2])
	}
}

func openStore(t *testing.T, ctx context.Context, path string) *store.Store {
	t.Helper()
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

// seedProject installs one project (id 1) with one plan (id 1, "Ship
// it") and two tasks (ids 1, 2), the shapes the loop's query joins to.
func seedProject(t *testing.T, ctx context.Context, st *store.Store) {
	t.Helper()
	execSQL(t, st, `INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES ('https://example.com/r.git', 'main', '{}', 'claude', 'sonnet', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
	execSQL(t, st, `INSERT INTO plans (id, project_id, title, state, created_at, updated_at)
		VALUES (1, 1, 'Ship it', 'done', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
	execSQL(t, st, `INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, created_at, updated_at)
		VALUES (1, 1, 'First', 'spec', 'implement', 'needs_foreman', 'main', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
	execSQL(t, st, `INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, created_at, updated_at)
		VALUES (2, 1, 'Second', 'spec', 'implement', 'done', 'main', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
}

// appendEvent adds one row to the log the way the engine writes it:
// kind, the task it names, and the payload JSON. It returns the row's
// id, for tests that pin the cursor's position.
// TestLoopPlanDoneNamesPlanFromPayload: a plan that finishes by an
// amendment or an approval has no task to resolve its plan through; the
// event's payload names it.
func TestLoopPlanDoneNamesPlanFromPayload(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	appendEvent(t, ctx, st, KindPlanDone, 0, 0, `{"status":"done","plan":1}`)

	fake := &Fake{}
	if err := NewLoop(st, fake, nil).Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if notes := fake.Notes(); len(notes) != 1 || notes[0] != (Note{"brigada", "plan #1 done: Ship it"}) {
		t.Fatalf("notes = %v, want the plan named from the payload", notes)
	}
}

func appendEvent(t *testing.T, ctx context.Context, st *store.Store, kind string, project, task int64, payload string) int64 {
	t.Helper()
	var projectRef, taskRef any
	if project != 0 {
		projectRef = project
	}
	if task != 0 {
		taskRef = task
	}
	var id int64
	err := st.Update(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES (?, ?, ?, NULL, ?, '2026-10-13T00:00:00Z')`, kind, projectRef, taskRef, payload)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("append event %s: %v", kind, err)
	}
	return id
}

func cursorOf(t *testing.T, ctx context.Context, st *store.Store) int64 {
	t.Helper()
	var cursor int64
	err := st.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT COALESCE(notify_cursor, 0) FROM meta WHERE id = 1`).Scan(&cursor)
	})
	if err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	return cursor
}

func execSQL(t *testing.T, st *store.Store, q string) {
	t.Helper()
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(q)
		return err
	}); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func TestLoopPlanUnattendedDelivery(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	appendEvent(t, ctx, st, "plan_reviewed", 1, 0, `{"plan":1,"status":"changes"}`)
	appendEvent(t, ctx, st, KindPlanUnattended, 1, 0, `{"plan":1,"reason":"fix the plan"}`)
	appendEvent(t, ctx, st, "plan_verdict_unanswered", 1, 0, `{"plan":1,"job":9}`)
	appendEvent(t, ctx, st, KindPlanUnattended, 1, 0, `{"plan":1,"reason":"foreman turn 9 ended without answering the changes verdict: fix it"}`)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil)
	if err := loop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	appendEvent(t, ctx, st, "plan_reviewed", 1, 0, `{"plan":1,"status":"changes"}`)
	appendEvent(t, ctx, st, KindPlanUnattended, 1, 0, `{"plan":1,"reason":"still wrong"}`)
	if err := loop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	want := []Note{{"brigada", "plan #1 needs you: fix the plan"}, {"brigada", "plan #1 needs you: foreman turn 9 ended without answering the changes verdict: fix it"}, {"brigada", "plan #1 needs you: still wrong"}}
	got := fake.Notes()
	if len(got) != len(want) {
		t.Fatalf("notes = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("note %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestLoopReleaseHeldOnce: a held release raises one banner and one
// webhook post per hold; a second hold after an approval raises a
// second, and a later flush or a fresh loop over the same store (an
// engine restart) repeats nothing.
func TestLoopReleaseHeldOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")
	st := openStore(t, ctx, path)
	seedProject(t, ctx, st)
	r := newRelay(t)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil).WithWebhook(r.hook())
	payload := `{"release":5,"sha":"0123456789abcdef0123456789abcdef01234567","commit":"fedcba9876543210fedcba9876543210fedcba98","land_target":"staging","default_branch":"main","reason":"gate_release is ask"}`
	want := "release 5 needs your approval: staging@0123456789ab -> main: `brigada release approve 5` or `brigada release reject 5`"
	appendEvent(t, ctx, st, KindReleaseHeld, 1, 0, payload)
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if notes := fake.Notes(); len(notes) != 1 || notes[0] != (Note{"brigada", want}) {
		t.Fatalf("notes = %v, want one hold banner", notes)
	}
	waitFor(t, "the hold's one post", func() bool { return len(r.received()) >= 1 })
	if posts := r.received(); len(posts) != 1 || posts[0].Body.Kind != "release_held" || posts[0].Body.Text != want {
		t.Fatalf("posts = %+v, want one post of the banner's line", posts)
	}

	// A later flush repeats nothing.
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if n := fake.Notes(); len(n) != 1 {
		t.Fatalf("second flush delivered %d more: %v", len(n)-1, n)
	}

	// A fresh loop over the same store repeats nothing.
	st.Close()
	st = openStore(t, ctx, path)
	defer st.Close()
	fresh := &Fake{}
	loop = NewLoop(st, fresh, nil).WithWebhook(r.hook())
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush after restart: %v", err)
	}
	if n := fresh.Notes(); len(n) != 0 {
		t.Fatalf("restart re-notified %v, want nothing old", n)
	}
	if p := r.received(); len(p) != 1 {
		t.Fatalf("restart re-posted %d, want nothing old", len(p)-1)
	}

	// A second hold after an approval notifies again.
	appendEvent(t, ctx, st, "release_approved", 1, 0, `{"release":5}`)
	appendEvent(t, ctx, st, KindReleaseHeld, 1, 0, strings.Replace(payload, `"gate_release is ask"`, `"gate_release is now never"`, 1))
	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush the second hold: %v", err)
	}
	want2 := want + "; gate_release is now never"
	if notes := fresh.Notes(); len(notes) != 1 || notes[0] != (Note{"brigada", want2}) {
		t.Fatalf("notes = %v, want the second hold's banner alone", notes)
	}
	waitFor(t, "the second hold's post", func() bool { return len(r.received()) >= 2 })
	if posts := r.received(); len(posts) != 2 || posts[1].Body.Text != want2 {
		t.Fatalf("posts = %+v, want the second hold's one post", posts)
	}
}

// TestLoopReleaseSettled: a release the user asked for raises one banner
// saying how it ended, naming the commit; one a role asked for raises none.
// After a push with no clear answer the banner says where the candidate may
// be, whole, and an after_release command's output stays out of it.
func TestLoopReleaseSettled(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("long words ", 100)
	for _, c := range []struct{ name, payload, want string }{
		{"released", `{"caller":"user","release":5,"sha":"0123456789abcdef","commit":"fedcba9876543210","default_branch":"main","outcome":"released","reason":"` + long + `"}`,
			"release 5: released 0123456789ab to main"},
		{"never resolved", `{"caller":"user","release":5,"sha":"0123abc","default_branch":"main","outcome":"not_on_target","reason":"no such\ncommit"}`,
			"release 5: not on target 0123abc: no such commit"},
		{"after failed", `{"caller":"user","release":5,"sha":"0123abc","default_branch":"main","outcome":"released","after_release":"failed: exit 3: secret"}`,
			"release 5: released 0123abc to main; after_release failed"},
		{"after not run", `{"caller":"user","release":5,"sha":"0123abc","default_branch":"main","outcome":"released","after_release":"not run (after_release is no longer set)"}`,
			"release 5: released 0123abc to main; after_release not run (after_release is no longer set)"},
		{"unclear", `{"caller":"user","release":5,"sha":"0123abc","commit":"fedcba9876543210","default_branch":"main","outcome":"error","push_unclear":true,"reason":"the remote is away"}`,
			"release 5: error 0123abc: main may already hold fedcba987654, look at that branch: the remote is away"},
		{"unclear and gone", `{"caller":"user","release":5,"sha":"0123abc","commit":"fedcba9876543210","default_branch":"main","outcome":"push_refused","push_unclear":true,"reason":"` + long + `"}`,
			"release 5: push refused 0123abc: main is not on the remote; an earlier push may have reached it with fedcba987654"},
		{"a role's", `{"caller":"role","from":"a/lead","release":5,"sha":"0123abc","default_branch":"main","outcome":"red","reason":"why"}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
			defer st.Close()
			seedProject(t, ctx, st)
			appendEvent(t, ctx, st, KindReleaseSettled, 1, 0, c.payload)
			fake := &Fake{}
			if err := NewLoop(st, fake, nil).Flush(ctx); err != nil {
				t.Fatalf("flush: %v", err)
			}
			var want []Note
			if c.want != "" {
				want = []Note{{"brigada", c.want}}
			}
			if notes := fake.Notes(); !slices.Equal(notes, want) {
				t.Errorf("notes = %v, want %v", notes, want)
			}
		})
	}
}
