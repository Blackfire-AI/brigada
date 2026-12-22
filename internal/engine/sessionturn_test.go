package engine

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// testRole is a session turn's caller other than the foreman (§4.2): its
// own key, threshold, generation, hold, rotated event and prompt, all
// held here — no column or table of its own.
type testRole struct {
	e          *env
	threshold  int64
	gen        int64
	hold       bool
	rotations  []int64 // the generation each rotation opened
	lastTokens int64
}

func (r *testRole) key() string { return fmt.Sprintf("testrole:%d", r.e.project) }

func (r *testRole) caller() sessionCaller {
	return sessionCaller{
		project:   r.e.project,
		key:       r.key(),
		name:      "testrole",
		kind:      KindForeman, // the one taskless kind the jobs table takes before step 2
		placement: func(*sql.Tx) (string, string, error) { return "fake", "fake-model", nil },
		rotateTokens: func(*sql.Tx) (int64, error) {
			return r.threshold, nil
		},
		gen:     func(*sql.Tx) (int64, error) { return r.gen, nil },
		bumpGen: func(*sql.Tx) error { r.gen++; return nil },
		held:    func(*sql.Tx, time.Time) (bool, error) { return r.hold, nil },
		lastTurn: func(tx *sql.Tx, gen int64) (in, cached sql.NullInt64, found bool, err error) {
			err = tx.QueryRow(`SELECT input_tokens, cached_input_tokens FROM jobs
				WHERE key = ? AND session_gen = ? AND status IN (?, ?, ?) ORDER BY id DESC LIMIT 1`,
				r.key(), gen, statusDone, statusFailed, statusStalled).Scan(&in, &cached)
			if err == sql.ErrNoRows {
				return in, cached, false, nil
			}
			return in, cached, err == nil, err
		},
		rotated: func(_ *sql.Tx, tokens, _ int64, gen int64, _ time.Time) error {
			r.rotations, r.lastTokens = append(r.rotations, gen), tokens
			return nil
		},
		lastRotation: func(*sql.Tx) (int64, bool, error) {
			if len(r.rotations) == 0 {
				return 0, false, nil
			}
			return r.rotations[len(r.rotations)-1], true, nil
		},
		prompt: func(*sql.Tx, time.Time) (string, error) { return "the test role's turn", nil },
		meta:   func(*sql.Tx) (promptMeta, error) { return promptMeta{Template: 42}, nil },
	}
}

func newTestRole(t *testing.T) *testRole {
	e := newEnv(t)
	r := &testRole{e: e, threshold: 1000}
	for _, key := range []string{r.key(), fmt.Sprintf("foreman:%d", e.project)} {
		e.exec("INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, ?, 'active', ?)", key, "sid-"+key, seedTS)
	}
	return r
}

// submit queues one turn of the test role's session.
func (r *testRole) submit() SubmitResult {
	r.e.t.Helper()
	var res SubmitResult
	if err := r.e.st.Update(r.e.ctx, func(tx *sql.Tx) error {
		var err error
		res, err = r.e.eng.submitSessionTurnTx(tx, r.caller(), time.Time{}, r.e.clock.Now())
		return err
	}); err != nil {
		r.e.t.Fatalf("submit the test role's turn: %v", err)
	}
	return res
}

// finish ends job as a finished turn of the current generation that
// read in input tokens; a negative in leaves the usage unknown.
func (r *testRole) finish(job, in int64) {
	r.e.t.Helper()
	var usage any
	if in >= 0 {
		usage = in
	}
	r.e.exec("UPDATE jobs SET status = ?, input_tokens = ?, session_gen = ? WHERE id = ?", statusDone, usage, r.gen, job)
}

// rotate runs the shared rotation for the test role.
func (r *testRole) rotate() bool {
	r.e.t.Helper()
	var rotated bool
	if err := r.e.st.Update(r.e.ctx, func(tx *sql.Tx) error {
		var err error
		rotated, err = rotateSessionTx(tx, r.caller(), r.e.clock.Now())
		return err
	}); err != nil {
		r.e.t.Fatalf("rotate the test role's session: %v", err)
	}
	return rotated
}

func (r *testRole) digestDue() bool {
	r.e.t.Helper()
	var due bool
	if err := r.e.st.Update(r.e.ctx, func(tx *sql.Tx) error {
		var err error
		due, err = sessionDigestDueTx(tx, r.caller())
		return err
	}); err != nil {
		r.e.t.Fatalf("digest due: %v", err)
	}
	return due
}

func (r *testRole) rotatedGen() bool {
	r.e.t.Helper()
	var rotated bool
	if err := r.e.st.Update(r.e.ctx, func(tx *sql.Tx) error {
		var err error
		rotated, err = sessionRotatedTx(tx, r.caller())
		return err
	}); err != nil {
		r.e.t.Fatalf("rotated: %v", err)
	}
	return rotated
}

// TestSessionTurnSubmit: a caller other than the foreman queues one
// session job on its own key with its placement and prompt (§4.2 item
// 2, §8), and a second submit while it is live coalesces (§12.1).
func TestSessionTurnSubmit(t *testing.T) {
	r := newTestRole(t)
	res := r.submit()
	if res.Answer != AnsCreated {
		t.Fatalf("submit = %+v, want created", res)
	}
	e := r.e
	if got := e.str("SELECT key || ' ' || kind || ' ' || mode || ' ' || harness || ' ' || model || ' ' || prompt || ' ' || prompt_meta FROM jobs WHERE id = ?", res.JobID); got != r.key()+` foreman session fake fake-model the test role's turn {"template":42}` {
		t.Errorf("queued job = %q", got)
	}
	again := r.submit()
	if again.Answer != AnsPending || again.JobID != res.JobID {
		t.Errorf("second submit = %+v, want pending on job %d", again, res.JobID)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE key = ?", r.key()); n != 1 {
		t.Errorf("%d jobs on the key, want 1", n)
	}
	if f := e.int("SELECT followup FROM jobs WHERE id = ?", res.JobID); f != 1 {
		t.Errorf("followup = %d, want 1", f)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE key = ?", fmt.Sprintf("foreman:%d", e.project)); n != 0 {
		t.Errorf("%d foreman jobs, want none", n)
	}
}

// TestSessionTurnRotation: past the caller's threshold, rotation clears
// the caller's key and bumps the caller's generation, once, and leaves
// the foreman's generation and session alone (§4.2); the digest is due
// whenever the key holds no session id, and the rotation reads as
// opening the session only on the generation it opened.
func TestSessionTurnRotation(t *testing.T) {
	r := newTestRole(t)
	e := r.e
	if r.digestDue() {
		t.Error("digest due before any rotation")
	}
	r.finish(r.submit().JobID, 1500)
	if !r.rotate() {
		t.Fatal("a turn past the threshold did not rotate")
	}
	if r.gen != 1 || len(r.rotations) != 1 || r.rotations[0] != 1 || r.lastTokens != 1500 {
		t.Errorf("gen %d, rotations %v, tokens %d; want gen 1 rotated once at 1500", r.gen, r.rotations, r.lastTokens)
	}
	if sid := e.str("SELECT harness_session_id FROM sessions WHERE key = ?", r.key()); sid != "" {
		t.Errorf("the test role's session id = %q, want cleared", sid)
	}
	foremanKey := fmt.Sprintf("foreman:%d", e.project)
	if sid := e.str("SELECT harness_session_id FROM sessions WHERE key = ?", foremanKey); sid != "sid-"+foremanKey {
		t.Errorf("the foreman's session id = %q, want it untouched", sid)
	}
	if gen := e.int("SELECT foreman_session_gen FROM projects WHERE id = ?", e.project); gen != 0 {
		t.Errorf("foreman_session_gen = %d, want 0", gen)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evForemanSessionRotated); n != 0 {
		t.Errorf("%d foreman rotation events, want none", n)
	}
	if !r.digestDue() || !r.rotatedGen() {
		t.Error("digest not due, or no rotation read, on the rotated session's first turn")
	}
	if r.rotate() {
		t.Error("rotated twice for one turn")
	}
	e.exec("UPDATE sessions SET harness_session_id = 'sid-new' WHERE key = ?", r.key())
	if r.digestDue() {
		t.Error("digest still due once the new session left an id")
	}
	e.exec("UPDATE sessions SET harness_session_id = NULL WHERE key = ?", r.key())
	r.gen++ // a generation the last rotation did not open
	if !r.digestDue() {
		t.Error("digest not due on a session fresh for another reason than a rotation")
	}
	if r.rotatedGen() {
		t.Error("a generation no rotation opened reads as rotated")
	}
}

// TestSessionTurnNoRotation: no rotation under the caller's threshold,
// with it at 0, on unknown usage, while the caller's hold blocks, or
// while a turn is live.
func TestSessionTurnNoRotation(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *testRole)
	}{
		{"under the threshold", func(r *testRole) { r.finish(r.submit().JobID, 1000) }},
		{"threshold 0", func(r *testRole) { r.threshold = 0; r.finish(r.submit().JobID, 1500) }},
		{"unknown usage", func(r *testRole) { r.finish(r.submit().JobID, -1) }},
		{"held", func(r *testRole) { r.hold = true; r.finish(r.submit().JobID, 1500) }},
		{"live turn", func(r *testRole) {
			r.finish(r.submit().JobID, 1500)
			// A turn queued on the key without the submit's own rotation.
			if err := r.e.st.Update(r.e.ctx, func(tx *sql.Tx) error {
				_, err := r.e.eng.submitTx(tx, SubmitParams{Key: r.key(), ProjectID: r.e.project, Kind: KindForeman, Mode: ModeSession, Prompt: "live"}, r.e.clock.Now())
				return err
			}); err != nil {
				r.e.t.Fatalf("queue a live turn: %v", err)
			}
		}},
		{"no turn", func(*testRole) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRole(t)
			tc.setup(r)
			if r.rotate() {
				t.Fatal("rotated")
			}
			if r.gen != 0 || len(r.rotations) != 0 {
				t.Errorf("gen %d, rotations %v; want none", r.gen, r.rotations)
			}
			if sid := r.e.str("SELECT harness_session_id FROM sessions WHERE key = ?", r.key()); sid != "sid-"+r.key() {
				t.Errorf("session id = %q, want it kept", sid)
			}
		})
	}
}
