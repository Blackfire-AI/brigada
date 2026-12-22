package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestJobGrantFreshPrompt: a foreman turn's second prompt rides the wire
// as fresh_prompt only when set, and the composition error carried in
// process never reaches the JSON.
func TestJobGrantFreshPrompt(t *testing.T) {
	plain, err := json.Marshal(jobGrantOf(&engine.LeaseGrant{JobID: 1, Kind: engine.KindForeman}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "fresh_prompt") {
		t.Errorf("a grant without a second prompt carries fresh_prompt: %s", plain)
	}

	withFresh, err := json.Marshal(jobGrantOf(&engine.LeaseGrant{
		JobID: 2, Kind: engine.KindForeman, FreshPrompt: "<digest>where the project stands</digest>",
		FreshErr: errors.New("internal composition failure"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(withFresh), `"fresh_prompt":`) || strings.Contains(string(withFresh), "internal composition failure") {
		t.Errorf("grant with a second prompt = %s; want fresh_prompt alone", withFresh)
	}
	var g JobGrant
	if err := json.Unmarshal(withFresh, &g); err != nil {
		t.Fatal(err)
	}
	if g.FreshPrompt != "<digest>where the project stands</digest>" {
		t.Errorf("decoded fresh prompt = %q", g.FreshPrompt)
	}
}

// TestHandleLeaseLogsFreshPromptError: when composing the second prompt
// fails at the lease, the poll still answers 200 with the turn and no
// fresh_prompt, and logs one warning naming the job, the project and the
// error; the next job in the queue still leases.
func TestHandleLeaseLogsFreshPromptError(t *testing.T) {
	e := newEnv(t)
	var logs bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	runner := e.register("r1")
	e.exec(`INSERT INTO agents (runner_id, adapter, harness, model, family, account, classes, created_at, updated_at)
		VALUES (?, 'claude', 'claude', 'sonnet', 'claude', 'claude', '["implement","answer"]', ?, ?)`, runner, seedTS, seedTS)
	e.exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
		VALUES (?, 's1', 'active', ?)`, "foreman:"+strconv.FormatInt(e.project1, 10), seedTS)
	if res, err := e.eng.AskForeman(e.ctx, "https://example.invalid/one.git", "status?", "cli"); err != nil || res.Outcome != engine.WakeWoken {
		t.Fatalf("ask the foreman = %+v, %v; want a woken turn", res, err)
	}
	e.exec(`UPDATE projects SET settings = '{"instructions_base": "not-a-map"}' WHERE id = ?`, e.project1)
	work := e.submitWork()

	code, _, data := e.do(http.MethodPost, "/v1/runner/lease", "r1", "", []byte(`{"wait":0,"harnesses":["claude"]}`))
	var leased struct {
		Job *JobGrant `json:"job"`
	}
	if code != http.StatusOK {
		t.Fatalf("lease = %d: %s", code, data)
	}
	if err := json.Unmarshal(data, &leased); err != nil {
		t.Fatal(err)
	}
	if leased.Job == nil || leased.Job.Kind != string(engine.KindForeman) || leased.Job.FreshPrompt != "" ||
		strings.Contains(string(data), "fresh_prompt") {
		t.Fatalf("leased grant = %s; want the foreman turn without fresh_prompt", data)
	}
	out := logs.String()
	if strings.Count(out, "compose the foreman turn's fresh prompt failed") != 1 ||
		!strings.Contains(out, "instructions_base") {
		t.Errorf("warning log = %q, want one warning with the job, project and error", out)
	}

	code, _, data = e.do(http.MethodPost, "/v1/runner/lease", "r1", "", []byte(`{"wait":0,"harnesses":["claude"]}`))
	leased.Job = nil
	if code != http.StatusOK {
		t.Fatalf("second lease = %d: %s", code, data)
	}
	if err := json.Unmarshal(data, &leased); err != nil {
		t.Fatal(err)
	}
	if leased.Job == nil || leased.Job.JobID != work {
		t.Errorf("second leased job = %s, want work job %d", data, work)
	}
}
