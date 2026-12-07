package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestStatusAndHistoryShowTheRetro: `brigada status` shows a project's
// open retro offer with its tasks and flags, and `brigada history` the
// retro events — an offer with its tasks and flags, an application with
// its commit and digests (§14.5) — over a real engine and its API. The
// MCP status and history tools print the same lines
// (internal/mcp's TestServeCallStatusAndHistoryShowTheRetro).
func TestStatusAndHistoryShowTheRetro(t *testing.T) {
	ctx := context.Background()
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(ctx, st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(engine.TimeLayout)
	err = st.Update(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			q    string
			args []any
		}{
			{`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
				VALUES (1, 'example.invalid/org/app', 'main', '{}', 'claude', 'sonnet', ?, ?)`, []any{now, now}},
			{`INSERT INTO plans (id, project_id, title, state, created_at, updated_at) VALUES (1, 1, 'flaky work', 'done', ?, ?)`, []any{now, now}},
			{`INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, caps, skills, settled_at, created_at, updated_at)
				VALUES (1, 1, 'fix the parser', 'the spec', 'implement', 'retired', 'main', '{}', '[{"name":"go"}]', ?, ?, ?)`, []any{now, now, now}},
			{`INSERT INTO retro_offers (project_id, tasks, offered_at)
				VALUES (1, '[{"task_id":1,"flags":["needs_help","discoveries"]}]', '2026-11-01T10:00:00.000000000Z')`, nil},
			{`INSERT INTO events (kind, project_id, payload, created_at) VALUES ('retro_lapsed', 1, '{"plan":1,"tasks":[1]}', ?)`, []any{now}},
			{`INSERT INTO events (kind, project_id, payload, created_at) VALUES ('retro_offered', 1, ?, ?)`,
				[]any{`{"plan":1,"tasks":[1],"count":1,"reason":"task 1 \"fix the parser\"; skills: go; flags: needs_help, discoveries"}`, now}},
			{`INSERT INTO events (kind, project_id, payload, created_at) VALUES ('retro_declined', 1, '{"tasks":[1],"reason":"the runner was at fault"}', ?)`, []any{now}},
			{`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_applied', 1, 1, ?, ?)`,
				[]any{`{"commit":"c0ffee1234567890","reason":"applied instructions.worker","retro_texts":[{"key":"instructions.worker","old":"aaaaaaaaaaaaaaaa","new":"bbbbbbbbbbbbbbbb"}]}`, now}},
			{`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_apply_failed', 1, 1, ?, ?)`,
				[]any{`{"commit":"c0ffee1234567890","reason":"the retro's texts were not applied: the landing carried no texts for the retro"}`, now}},
			{`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_outside', 1, 1, ?, ?)`,
				[]any{`{"outside":[{"about":"agent","tasks":[1],"text":"the CLI drops the last line"}]}`, now}},
		} {
			if _, err := tx.Exec(q.q, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed the retro record: %v", err)
	}
	oldConnect := connectClient
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
		if err != nil {
			return nil, fail(stderr, err)
		}
		return api.NewClientWithHTTPClient(&http.Client{Transport: historyTransport{handler: srv.Handler()}}, token), 0
	}
	t.Cleanup(func() { connectClient = oldConnect })

	runOut := func(args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		full := append(args, "--state-dir", state, "--no-start")
		if code := run(ctx, full, &out, &errb); code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errb.String())
		}
		return out.String()
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"status"}, []string{
			"retro offer (project #1): 1 flagged task, offered 2026-11-01T10:00:00.000000000Z; plan_create with one retro task takes it\n",
			"  task #1 fix the parser skills:go flags:needs_help,discoveries\n",
		}},
		{[]string{"history"}, []string{
			"  retro      offered       #1 needs_help, discoveries\n",
			"  retro      lapsed        #1\n",
			"  retro      declined      #1: the runner was at fault\n",
			"  retro      applied       c0ffee1 instructions.worker\n",
			"  retro      apply failed  c0ffee1\n",
			"  retro  #1  outside       agent #1: the CLI drops the last line\n",
		}},
		{[]string{"history", "--raw"}, []string{
			`retro_offered project 1: plan=1 tasks=1 count=1 reason=task 1 "fix the parser"; skills: go; flags: needs_help, discoveries`,
			"retro_lapsed project 1: plan=1 tasks=1",
			"retro_declined project 1: tasks=1 reason=the runner was at fault",
			"retro_applied task 1: commit=c0ffee1234567890 texts=instructions.worker:aaaaaaaaaaaa->bbbbbbbbbbbb reason=applied instructions.worker",
			"retro_apply_failed task 1: commit=c0ffee1234567890 reason=the retro's texts were not applied",
			"retro_outside task 1: outside=agent #1: the CLI drops the last line",
		}},
	} {
		got := runOut(tc.args...)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%v lacks %q:\n%s", tc.args, want, got)
			}
		}
	}
}

// TestRetroCommand: `brigada retro` and `brigada retro <id>` over a real
// engine and its API (§14.5): an empty project, then a lapsed, a
// declined, a bound and applied, and an open offer, the comparison's
// sides marked too few to compare; --json on both; the usage errors.
func TestRetroCommand(t *testing.T) {
	ctx := context.Background()
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(ctx, st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	oldConnect := connectClient
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
		if err != nil {
			return nil, fail(stderr, err)
		}
		return api.NewClientWithHTTPClient(&http.Client{Transport: historyTransport{handler: srv.Handler()}}, token), 0
	}
	t.Cleanup(func() { connectClient = oldConnect })
	const repo = "example.invalid/org/app"
	seed := func(query string, args ...any) {
		t.Helper()
		if err := st.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(query, args...)
			return err
		}); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	retro := func(args ...string) (string, string, int) {
		var out, errb bytes.Buffer
		full := append([]string{"retro", "--state-dir", state, "--no-start"}, args...)
		code := run(ctx, full, &out, &errb)
		return out.String(), errb.String(), code
	}
	golden := func(want string, args ...string) {
		t.Helper()
		got, errs, code := retro(args...)
		if code != 0 || got != want {
			t.Errorf("retro %v: exit %d, stderr %q\ngot:\n%s\nwant:\n%s", args, code, errs, got, want)
		}
	}

	const ts = "2026-11-01T09:00:00.000000000Z"
	seed(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES (1, ?, 'main', '{}', 'claude', 'sonnet', ?, ?)`, repo, ts, ts)
	golden("no retro offers: example.invalid/org/app (project #1)\n", "--repo", repo)
	golden(`{"project_id":1,"repo_url":"example.invalid/org/app","offers":[]}`+"\n", "--repo", repo, "--json")

	seed(`INSERT INTO plans (id, project_id, title, state, created_at, updated_at) VALUES (1, 1, 'flaky work', 'done', ?, ?)`, ts, ts)
	seed(`INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, caps, skills, settled_at, created_at, updated_at)
		VALUES (1, 1, 'fix the parser', 'the spec', 'implement', 'retired', 'main', '{}', '[{"name":"go"}]', ?, ?, ?)`, ts, ts, ts)
	const offered = `[{"task_id":1,"flags":["needs_help","restarted"]}]`
	seed(`INSERT INTO retro_offers (project_id, tasks, offered_at, lapsed_at) VALUES (1, ?, '2026-11-01T10:00:00Z', '2026-11-02T10:00:00Z')`, offered)
	const task = "  task #1 fix the parser skills:go flags:needs_help,restarted\n"
	const head = "retro offers: example.invalid/org/app (project #1)\n"
	lapsed := "\noffered 2026-11-01T10:00:00Z — lapsed 2026-11-02T10:00:00Z\n" + task
	golden(head+lapsed, "--repo", repo)

	seed(`INSERT INTO retro_offers (project_id, tasks, offered_at, declined_at, decline_reason)
		VALUES (1, ?, '2026-11-03T10:00:00Z', '2026-11-04T10:00:00Z', ?)`, offered, "the runner was\nat fault")
	declined := "\noffered 2026-11-03T10:00:00Z — declined 2026-11-04T10:00:00Z: the runner was at fault\n" + task
	golden(head+declined+lapsed, "--repo", repo)

	seed(`INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, caps, retro, created_at, updated_at)
		VALUES (2, 1, 'retro', 'look at the questions', 'implement', 'done', 'main', '{}', 1, ?, ?)`, ts, ts)
	seed(`INSERT INTO retro_offers (project_id, tasks, offered_at, retro_task_id) VALUES (1, ?, '2026-11-05T10:00:00Z', 2)`, offered)
	seed(`INSERT INTO jobs (id, project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
		VALUES (7, 1, 2, 'work', 'task:2', 'fresh', '', 'done', ?, ?, ?)`,
		`{"result":"{\"status\":\"done\",\"commit_message\":\"retro: ask early\\n\\nAdded: ask early (task 1).\"}"}`, ts, ts)
	seed(`INSERT INTO jobs (id, project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
		VALUES (8, 1, 2, 'review', 'task:2', 'fresh', '', 'done', ?, ?, ?)`,
		`{"result":"{\"verdict\":\"approve\",\"findings\":\"\\u001b[2Jthe rule answers task 1\"}"}`, ts, ts)
	seed(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_applied', 1, 2, ?, '2026-11-06T09:00:00.000000000Z')`,
		`{"commit":"c0ffee1234567890","retro_texts":[{"key":"instructions.worker","old":"aaaaaaaaaaaaaaaa","new":"bbbbbbbbbbbbbbbb"},{"key":"skill.go","new":"cccccccccccccccc"}]}`)
	const applied = "  applied c0ffee1234567890\n" +
		"    instructions.worker: removed\n" +
		"      with it: 0 tasks (too few to compare), 0 flagged, 0 fix rounds, 0 needs_help, 0 failed landings\n" +
		"      before it: 1 tasks (too few to compare), 0 flagged, 0 fix rounds, 0 needs_help, 0 failed landings\n" +
		"    skill.go: removed\n" +
		"      with it: 0 tasks (too few to compare), 0 flagged, 0 fix rounds, 0 needs_help, 0 failed landings\n" +
		"      before it: no tasks: the retro added the text\n"
	bound := "\noffered 2026-11-05T10:00:00Z — retro task #2 done\n" + task + "  outside findings: 0\n" + applied
	seed(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (1, ?, '2026-11-07T10:00:00Z')`,
		`[{"task_id":1,"flags":["needs_help","marked"]}]`)
	open := "\noffered 2026-11-07T10:00:00Z — open\n  task #1 fix the parser skills:go flags:needs_help,marked\n"
	golden(head+open+bound+declined+lapsed, "--repo", repo)

	golden("retro task #2 done (project #1): retro\n"+
		"\noffered 2026-11-05T10:00:00Z\n"+task+
		"\nspec:\n  look at the questions\n"+
		"\ncommit: c0ffee1234567890\n"+
		"\ncommit message:\n  retro: ask early\n\n  Added: ask early (task 1).\n"+
		"\nreview job 8, approve:\n  [2Jthe rule answers task 1\n"+
		"\n"+applied, "2")
	// Outside findings (§14.2): the list counts them, the one retro shows
	// them, and --json carries them on both.
	seed(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_outside', 1, 2, ?, '2026-11-06T10:00:00.000000000Z')`,
		`{"outside":[{"about":"agent","tasks":[1],"text":"the CLI drops\n\u001bthe last line"}],"count":2,"not_reviewed":true}`)
	counted := strings.Replace(bound, "outside findings: 0\n", "outside findings: 1 (not reviewed)\n", 1)
	golden(head+open+counted+declined+lapsed, "--repo", repo)
	shown, errs, code := retro("2")
	const findings = "\noutside findings (not reviewed):\n  about agent; tasks #1: the CLI drops the last line\n  dropped by the engine: 2\n"
	if code != 0 || !strings.Contains(shown, findings) {
		t.Errorf("retro 2: exit %d, stderr %q, lacks %q:\n%s", code, errs, findings, shown)
	}
	for _, args := range [][]string{{"2", "--json"}, {"--repo", repo, "--json"}} {
		out, errs, code := retro(args...)
		if code != 0 || !strings.Contains(out, `"outside":{"findings":[{"about":"agent","tasks":[1],`) ||
			!strings.Contains(out, `"dropped":2,"not_reviewed":true}`) {
			t.Errorf("retro %v: exit %d, stderr %q, got %s", args, code, errs, out)
		}
	}
	// A flag after the id is read too.
	got, errs, code := retro("2", "--json")
	var detail engine.RetroDetail
	if code != 0 || json.Unmarshal([]byte(got), &detail) != nil || detail.TaskID != 2 ||
		detail.Applied == nil || !detail.Applied.Texts[0].With.TooFewToCompare {
		t.Errorf("retro 2 --json: exit %d, stderr %q, got %s", code, errs, got)
	}

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"1"}, 1, "task 1 is not a retro task"},
		{[]string{"--repo", "example.invalid/org/other"}, 1, "no project for repo"},
		{[]string{"two"}, 2, "task id must be a positive integer"},
		{[]string{"2", "3"}, 2, "retro takes at most one task id"},
		{[]string{"--repo", repo, "2"}, 2, "--repo cannot be combined with a task id"},
		{[]string{"--jsn"}, 2, "flag provided but not defined: -jsn"},
	} {
		if _, errs, code := retro(tc.args...); code != tc.code || !strings.Contains(errs, tc.want) {
			t.Errorf("retro %v: exit %d, stderr %q; want %d and %q", tc.args, code, errs, tc.code, tc.want)
		}
	}
}

// TestRetroAppliedMarksAnUncertainComparison: the view marks the with
// side of an uncertain comparison, and no other line (§14.5).
func TestRetroAppliedMarksAnUncertainComparison(t *testing.T) {
	var b bytes.Buffer
	renderRetroApplied(&b, &engine.RetroViewApplied{Commit: "abc123", Texts: []engine.RetroViewText{
		{Text: "instructions.foreman", State: "in effect", Uncertain: true},
	}})
	const counts = "0 tasks (too few to compare), 0 flagged, 0 fix rounds, 0 needs_help, 0 failed landings"
	want := "  applied abc123\n    instructions.foreman: in effect\n" +
		"      with it: " + counts + " (uncertain: an older event does not say which text it stored)\n" +
		"      before it: " + counts + "\n"
	if b.String() != want {
		t.Errorf("rendered\n%s\nwant\n%s", b.String(), want)
	}
}
