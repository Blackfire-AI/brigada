package engine

import (
	"database/sql"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func shellArgs(t *testing.T, command string) []string {
	t.Helper()
	out, err := exec.Command("sh", "-c", `brigada() { printf '%s\n' "$@"; }; `+command).CombinedOutput()
	if err != nil {
		t.Fatalf("sh refuses %q: %v: %s", command, err, out)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
}

// rotateForeman rotates the foreman's session as rotateSessionTx does: the
// key's session id cleared, the generation bumped and the event logged.
func (e *env) rotateForeman() {
	e.t.Helper()
	c := foremanSession("", e.project, ForemanInbox{})
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE sessions SET harness_session_id = NULL WHERE key = ?", c.key); err != nil {
			return err
		}
		if err := c.bumpGen(tx); err != nil {
			return err
		}
		gen, err := c.gen(tx)
		if err != nil {
			return err
		}
		return c.rotated(tx, 450000, defaultForemanRotateTokens, gen, e.clock.Now())
	}); err != nil {
		e.t.Fatalf("rotate the foreman: %v", err)
	}
}

// setForemanSession puts a session id on the foreman's key.
func (e *env) setForemanSession(sid string) {
	e.t.Helper()
	e.exec(`INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, ?, 'active', ?)
		ON CONFLICT (key) DO UPDATE SET harness_session_id = excluded.harness_session_id`,
		fmt.Sprintf("foreman:%d", e.project), sid, seedTS)
}

// TestValidForgeUser pins the form of a forge_user login:
// letters, digits, '.', '_' and '-', starting and ending with a letter or
// digit, at most 40 characters.
func TestValidForgeUser(t *testing.T) {
	for _, bad := range []string{"-alice", "alice-", "al ice", "al/ice", "a@b", strings.Repeat("a", 41), "älice"} {
		if ValidForgeUser(bad) {
			t.Errorf("ValidForgeUser(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"a", "alice", "Alice.B_c-" + strings.Repeat("d", 30)} {
		if !ValidForgeUser(good) {
			t.Errorf("ValidForgeUser(%q) = false, want true", good)
		}
	}
}
