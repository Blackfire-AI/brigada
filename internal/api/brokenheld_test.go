package api

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestBrokenAgentHeldLine: the status's line of a foreman's and a role's
// turn that waits for a broken agent, from the agent's stored reason to
// the text: the pair, what is wrong and what ends the wait, with the
// command at most once, and never the provider's or the CLI's words in
// the line or in the JSON.
func TestBrokenAgentHeldLine(t *testing.T) {
	const secret = "words of the provider"
	// The dsh adapter's refusal of the whole harness, the Error of its
	// adapter.SettingError{Var: "harness=dsh"}: what settingReason carries
	// whole for an agent refused as a harness. brokenWord reads the prefix
	// alone, so the table's pair claude/sonnet stands in.
	const dshRefusal = "unusable setting harness=dsh: run this agent on another harness (claude, codex, kimi, opencode or qwen-code); brigada refuses every dsh job until a verified isolation mechanism exists, because it cannot isolate the dsh CLI from the user's own dsh configuration and an unisolated job never runs"
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format("2006-01-02T15:04:05.000000000Z") }
	const reset = "`brigada agents reset claude/sonnet`"
	for _, tc := range []struct {
		name, health, reason, probe string
		want                        string
		hidden                      string // words of the reason itself that must not show
	}{
		{"auth", "broken", "auth", "",
			"waiting: claude/sonnet is broken, its login is refused; log in again, then " + reset, ""},
		{"model", "broken", "model rejected: " + secret, "",
			"waiting: claude/sonnet is broken, its model is rejected; fix it, then " + reset, ""},
		{"setting", "broken", secret + "; fix it, then " + reset, "",
			"waiting: claude/sonnet is broken, a setting is refused; fix it, then " + reset, ""},
		{"harness", "broken", dshRefusal + "; the agent stays out of rotation until brigada can isolate this harness; once one exists, bring it back with " + reset, "",
			"waiting: claude/sonnet is broken, brigada refuses this harness; once brigada isolates it, " + reset, dshRefusal},
		{"too_old", "broken", "CLI too old: " + secret + "; update it, then " + reset, "",
			"waiting: claude/sonnet is broken, Claude Code is too old; update it, then " + reset, ""},
		{"failures", "broken", "repeated failures", at(time.Hour),
			"waiting: claude/sonnet is broken by repeated failures; brigada tries it again by itself, next at " + at(time.Hour), ""},
		{"failures, the probe time passed", "broken", "repeated failures", at(-time.Hour),
			"waiting: claude/sonnet is broken by repeated failures; brigada tries it again by itself, when its runner next polls", ""},
		{"failures, the probe time is now", "broken", "repeated failures", at(0),
			"waiting: claude/sonnet is broken by repeated failures; brigada tries it again by itself, when its runner next polls", ""},
		{"failures, no probe time", "broken", "repeated failures", "",
			"waiting: claude/sonnet is broken by repeated failures; brigada tries it again by itself, when its runner next polls", ""},
		{"stale", "broken", "runner stale", "",
			"waiting: the runner of claude/sonnet is away; the turn runs when the runner is back", ""},
		{"ready again", "ready", "", "",
			"waiting: claude/sonnet was broken and is back; the turn is released shortly", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testsupport.OpenStore(t)
			eng := engine.New(st, engine.Config{Now: func() time.Time { return now }})
			exec := func(query string, args ...any) {
				t.Helper()
				if err := st.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.Exec(query, args...)
					return err
				}); err != nil {
					t.Fatalf("%s: %v", query, err)
				}
			}
			ts := at(0)
			exec(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
				VALUES (1, 'https://example.invalid/r.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, ts, ts)
			exec(`INSERT INTO roles (id, name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
				VALUES (1, 'qa', 1, '/tmp/qa.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, ts, ts)
			exec(`INSERT INTO runners (id, name, created_at, last_seen_at) VALUES (1, 'runner', ?, ?)`, ts, ts)
			exec(`INSERT INTO agents (id, runner_id, adapter, harness, model, family, account, classes, health, health_reason, probe_at, created_at, updated_at)
				VALUES (1, 1, 'claude', 'claude', 'sonnet', 'claude', 'work', '[]', 'broken', ?, ?, ?, ?)`, tc.reason, tc.probe, ts, ts)
			for kind, key := range map[string]string{"foreman": "foreman:1", "role": "role:1"} {
				exec(`INSERT INTO jobs (project_id, kind, key, mode, prompt, status, harness, model, queued_at, created_at, updated_at)
					VALUES (1, ?, ?, 'session', 'p', 'queued', 'claude', 'sonnet', ?, ?, ?)`, kind, key, ts, ts, ts)
			}
			if _, err := eng.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			exec("UPDATE agents SET health = ?, health_reason = ?", tc.health, tc.reason)
			info, err := eng.Status(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(info.Held) != 2 {
				t.Fatalf("held = %+v, want the foreman's and the role's turn", info.Held)
			}
			for _, h := range info.Held {
				got := HeldWait(h)
				if got != tc.want {
					t.Errorf("%s: HeldWait =\n%q, want\n%q", h.Kind, got, tc.want)
				}
				if strings.Contains(tc.want, reset) && strings.Count(got, reset) != 1 {
					t.Errorf("%s: the reset command shows %d times:\n%q", h.Kind, strings.Count(got, reset), got)
				}
			}
			text := StatusSections(Status{Held: info.Held})
			for _, who := range []string{" foreman: ", " role: "} {
				if !strings.Contains(text, who+tc.want) {
					t.Errorf("the status lacks %q:\n%s", who+tc.want, text)
				}
			}
			raw, err := json.Marshal(info.Held)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(text+string(raw), secret) {
				t.Errorf("the provider's words show:\n%s\n%s", text, raw)
			}
			if tc.hidden != "" && strings.Contains(text+string(raw), tc.hidden) {
				t.Errorf("the reason's own words show:\n%s\n%s", text, raw)
			}
		})
	}
	// An entry whose agent has left the registry still reads as a sentence.
	if got, want := HeldWait(engine.HeldJob{ID: 1, Kind: "role", Layer: "broken"}), "waiting: every agent that could take the turn is broken"; got != want {
		t.Errorf("HeldWait with no agent = %q, want %q", got, want)
	}
}
