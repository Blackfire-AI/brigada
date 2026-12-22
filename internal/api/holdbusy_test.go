package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestSubmitForemanHoldBusy pins the 409 hold_busy answer: a live foreman
// attach hold on the project keeps a headless foreman turn from starting
// (§4.6), and the same submit goes through once the hold has expired, so
// the 409 is pinned to the live hold rather than to any error.
func TestSubmitForemanHoldBusy(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now().UTC().Format(engine.TimeLayout)
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (?, 'live', ?, ?)`,
			e.project1, e.clock.Now().Add(time.Hour).UTC().Format(engine.TimeLayout), now)
		return err
	}); err != nil {
		t.Fatalf("seed the attach hold: %v", err)
	}
	body := fmt.Sprintf(`{"key":"foreman:1","project_id":%d,"kind":"foreman","mode":"fresh","prompt":"wake up"}`, e.project1)

	// A live hold holds the foreman slot: the headless turn is refused.
	code, _, data := e.do(http.MethodPost, "/v1/jobs", "root", "", []byte(body))
	if code != http.StatusConflict {
		t.Fatalf("submit beside a live hold = %d %s, want 409", code, data)
	}
	if eb := decode[errBody](t, data); eb.Code != codeHoldBusy {
		t.Errorf("hold code = %q, want %q", eb.Code, codeHoldBusy)
	}

	// Once the hold expires the same submit goes through.
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE attach_holds SET expires_at = ? WHERE project_id = ?`,
			e.clock.Now().Add(-time.Hour).UTC().Format(engine.TimeLayout), e.project1)
		return err
	}); err != nil {
		t.Fatalf("expire the attach hold: %v", err)
	}
	code, _, data = e.do(http.MethodPost, "/v1/jobs", "root", "", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("submit after the hold expired = %d %s, want 200", code, data)
	}
	if res := decode[struct {
		Answer string `json:"answer"`
	}](t, data); res.Answer != "created" {
		t.Errorf("submit after expiry answered %q, want created", res.Answer)
	}
}
