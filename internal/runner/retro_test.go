package runner

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// TestRunnerAdvertisesRetro: the runner registers with the retro
// capability (§14.3), and the engine records it on the runner's row.
func TestRunnerAdvertisesRetro(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	p := e.startRunner(writeWorkerScript(t, slowWorker), time.Second)
	defer p.stop(t)
	e.waitUntil("the runner to register with retro", func() bool {
		var raw string
		err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT capabilities FROM runners WHERE name = 'r1'").Scan(&raw)
		})
		return err == nil && raw == `["retro"]`
	})
}

// TestRetroGrantNamesTheListedFiles: a retro's work job leases only to a
// runner that advertised retro, and the grant the runner reads names the
// retro's listed files (§14.3): the role files, then the skills pattern.
func TestRetroGrantNamesTheListedFiles(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	task := e.seedTask("", "true")
	if err := e.update(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE tasks SET retro = 1, skills_dir = 'kit/skills' WHERE id = ?", task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at, path)
			VALUES (?, 'worker', 'a rule', 'imported', '', '', ?, '.brigada/instructions/worker.md')`, e.project, e2eSeedTS)
		return err
	}); err != nil {
		t.Fatalf("mark the task a retro: %v", err)
	}
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Change the rules.", "", ""))

	plain := api.NewClient(e.socket, e.secrets["r2"])
	if err := plain.Register(e.ctx, nil, 0); err != nil {
		t.Fatalf("register: %v", err)
	}
	if g, err := plain.Lease(e.ctx, 200*time.Millisecond, nil, nil); err != nil || g != nil {
		t.Fatalf("a runner without retro leased %+v (err %v), want nothing", g, err)
	}
	if err := plain.Register(e.ctx, nil, 0, api.CapabilityRetro); err != nil {
		t.Fatalf("register with retro: %v", err)
	}
	g, err := plain.Lease(e.ctx, 5*time.Second, nil, nil)
	if err != nil || g == nil || g.JobID != job {
		t.Fatalf("the retro runner leased %+v (err %v), want job %d", g, err, job)
	}
	want := []string{".brigada/instructions/worker.md", "kit/skills/*/SKILL.md"}
	if !slices.Equal(g.RetroFiles, want) {
		t.Errorf("grant files = %q, want %q", g.RetroFiles, want)
	}
}
