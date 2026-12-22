package lifecycle

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestLogLegacySettingWarnings exercises startup's stored-settings scan and
// logger without starting an engine process.
func TestLogLegacySettingWarnings(t *testing.T) {
	st := testsupport.OpenStore(t)
	eng := engine.New(st, engine.Config{})
	t.Cleanup(eng.StopReleaseCI)
	ctx := context.Background()
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (7, 'https://example.invalid/legacy.git', 'main', ?, 'claude', 'sonnet', 'now', 'now'),
			(8, 'https://example.invalid/current.git', 'main', '{}', 'claude', 'sonnet', 'now', 'now')`,
			`{"requester_approval_rules":["classes"],"release_notify":["do-not-log"]}`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	warnings, err := eng.LegacySettingWarnings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logConfigWarnings(ctx, slog.New(slog.NewTextHandler(&buf, nil)), warnings)
	out := buf.String()
	if strings.Count(out, "level=WARN") != 2 ||
		!strings.Contains(out, "project 7: requester_approval_rules") ||
		!strings.Contains(out, "project 7: release_notify") ||
		!strings.Contains(out, "company roles were removed") {
		t.Errorf("logged warnings = %q, want one for each stored legacy value", out)
	}
	if strings.Contains(out, "do-not-log") || strings.Contains(out, "current.git") {
		t.Errorf("logged warnings = %q, want no legacy values or unaffected projects", out)
	}
}
