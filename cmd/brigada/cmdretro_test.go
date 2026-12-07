package main

import (
	"bytes"
	"context"
	"database/sql"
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
			"  retro  offered       #1 needs_help, discoveries\n",
			"  retro  lapsed        #1\n",
			"  retro  declined      #1: the runner was at fault\n",
			"  retro  applied       c0ffee1 instructions.worker\n",
			"  retro  apply failed  c0ffee1\n",
		}},
		{[]string{"history", "--raw"}, []string{
			`retro_offered project 1: plan=1 tasks=1 count=1 reason=task 1 "fix the parser"; skills: go; flags: needs_help, discoveries`,
			"retro_lapsed project 1: plan=1 tasks=1",
			"retro_declined project 1: tasks=1 reason=the runner was at fault",
			"retro_applied task 1: commit=c0ffee1234567890 texts=instructions.worker:aaaaaaaaaaaa->bbbbbbbbbbbb reason=applied instructions.worker",
			"retro_apply_failed task 1: commit=c0ffee1234567890 reason=the retro's texts were not applied",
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
