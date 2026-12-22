package engine

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/planfile"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// A pre-recovery lease is refused once recover has run (§6.4): the runner
// that kept working through the outage cannot write into the rebuilt
// store, and its lease-scoped token is gone with the epoch.
func TestPreRecoveryLeaseRefusedAfterRecover(t *testing.T) {
	e := newEnv(t)
	e.submit(e.work())
	g := e.leaseAny(e.runner1)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	epoch, err := e.eng.MarkRecovered(e.ctx)
	if err != nil {
		t.Fatalf("mark recovered: %v", err)
	}
	if epoch != 2 {
		t.Errorf("epoch after recover = %d, want 2", epoch)
	}
	if ans := e.heartbeat(g); ans != AnsStaleEpoch {
		t.Errorf("heartbeat = %s; want stale_epoch", ans)
	}
	if ans := e.complete(g, done()); ans != AnsStaleEpoch {
		t.Errorf("complete = %s; want stale_epoch", ans)
	}
	if ans := e.release(e.runner1, g, ""); ans != AnsStaleEpoch {
		t.Errorf("release = %s; want stale_epoch", ans)
	}
	kinds := strings.Join(e.eventKinds(), " ")
	if !strings.Contains(kinds, evFenceEpochBumped) || !strings.Contains(kinds, evStoreRecovered) {
		t.Errorf("events = %s; want the bump and the recovery", kinds)
	}
}

// Dispatch waits one lease TTL after a recover, on the engine's clock.
func TestDispatchHeldOneLeaseWindowAfterRecover(t *testing.T) {
	e := newEnv(t)
	if _, err := e.eng.MarkRecovered(e.ctx); err != nil {
		t.Fatal(err)
	}
	r := e.submit(e.work())
	ttl := e.eng.LeaseTTL()

	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased at the moment of the recovery: %+v", g)
	}
	e.clock.Advance(ttl - time.Second)
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %s after the recovery, inside the window", ttl-time.Second)
	}
	if status := e.str("SELECT status FROM jobs WHERE id = ?", r.JobID); status != statusQueued {
		t.Errorf("held job status = %q, want queued", status)
	}
	e.clock.Advance(time.Second)
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != r.JobID {
		t.Fatalf("lease after the window = %+v, want the job", g)
	}
}

// A store never recovered holds nothing back.
func TestNoHoldWithoutRecover(t *testing.T) {
	e := newEnv(t)
	e.submit(e.work())
	if g := e.leaseAny(e.runner1); g == nil {
		t.Fatal("a store that was never recovered held dispatch")
	}
}

// recoverEnv is an env whose project names a local bare remote, with a
// helper to put plan files on its plans branch.
type recoverEnv struct {
	*env
	remote string
}

func newRecoverEnv(t *testing.T) *recoverEnv {
	r := &recoverEnv{env: newEnv(t), remote: testsupport.NewGitRemote(t)}
	r.exec("UPDATE projects SET repo_url = ? WHERE id = ?", r.remote, r.project)
	return r
}

func (r *recoverEnv) pushFile(p planfile.Plan) {
	r.t.Helper()
	p.Repo = r.remote
	if err := planfile.Push(context.Background(), planfile.Target{URL: r.remote, Branch: defaultPlanFileBranch}, p); err != nil {
		r.t.Fatalf("push the plan file: %v", err)
	}
}

func (r *recoverEnv) recoverPlans() []PlanRecovery {
	r.t.Helper()
	res, warns, err := r.eng.RecoverPlans(r.ctx, nil)
	if err != nil {
		r.t.Fatalf("recover plans: %v", err)
	}
	if len(warns) > 0 {
		r.t.Fatalf("warnings: %v", warns)
	}
	return res
}

func TestRecoverRebuildsPlanNewerThanSnapshotAndKeepsOlder(t *testing.T) {
	t.Parallel()
	r := newRecoverEnv(t)
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC) // seedTS: what the snapshot holds of r.plan

	// Plan 40: not in the store at all. Its file is rebuilt whole.
	r.pushFile(planfile.Plan{
		ID: 40, Title: "the lost plan", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{
			{ID: 401, Tier: "heavy", Effort: "high", Name: "api", Title: "build the api", Class: "implement", State: "done", Branch: "brigada/task-401", Rounds: 1},
			{ID: 402, Name: "ui", Title: "build the ui", Class: "implement", Deps: []string{"api"}, State: "needs_foreman", Question: "which palette?"},
			{ID: 403, Title: "midflight", Class: "implement", State: "running"},
		},
	})
	// The plan the snapshot holds, whose file is OLDER: left alone.
	r.pushFile(planfile.Plan{
		ID: r.plan, Title: "an older title", State: "cancelled",
		Created: stored.Add(-48 * time.Hour), Updated: stored.Add(-24 * time.Hour),
	})

	res := r.recoverPlans()
	actions := map[int64]string{}
	for _, p := range res {
		actions[p.PlanID] = p.Action
	}
	if actions[40] != PlanRebuilt || actions[r.plan] != PlanKept {
		t.Fatalf("actions = %v; want plan 40 rebuilt and plan %d kept", actions, r.plan)
	}

	if got := r.str("SELECT title FROM plans WHERE id = ?", r.plan); got != "a plan" {
		t.Errorf("the older file overwrote the store's plan: title %q", got)
	}
	for id, want := range map[int]string{401: "heavy|heavy|high", 402: "standard|standard|"} {
		if got := r.str("SELECT tier || '|' || effective_tier || '|' || effort FROM tasks WHERE id = ?", id); got != want {
			t.Errorf("recovered task %d settings = %q, want %q", id, got, want)
		}
	}
	if got := r.str("SELECT state FROM plans WHERE id = 40"); got != "active" {
		t.Errorf("rebuilt plan state = %q", got)
	}
	if got := r.str("SELECT title FROM plans WHERE id = 40"); got != "the lost plan" {
		t.Errorf("rebuilt plan title = %q", got)
	}
	if got := r.int("SELECT project_id FROM plans WHERE id = 40"); got != r.project {
		t.Errorf("rebuilt plan project = %d, want %d", got, r.project)
	}
	if got := r.int("SELECT COUNT(*) FROM tasks WHERE plan_id = 40"); got != 3 {
		t.Errorf("rebuilt tasks = %d, want 3", got)
	}
	if got := r.str("SELECT name || '|' || state || '|' || COALESCE(branch, '') FROM tasks WHERE id = 401"); got != "api|done|brigada/task-401" {
		t.Errorf("task 401 = %q", got)
	}
	if got := r.int("SELECT COUNT(*) FROM task_deps WHERE plan_id = 40 AND task_id = 402 AND depends_on_task_id = 401"); got != 1 {
		t.Errorf("the edge ui -> api was not rebuilt")
	}
	if got := r.str("SELECT state FROM tasks WHERE id = 403"); got != "needs_foreman" {
		t.Errorf("a mid-flight task with no job = %q, want needs_foreman", got)
	}
	// The open question is back where the plan file mirror reads it from.
	snap := r.planSnapshot(40)
	if q := taskByName(t, snap, "ui").Question; q != "which palette?" {
		t.Errorf("open question = %q", q)
	}

	// A second run changes nothing: the store is now as new as the files.
	for _, p := range r.recoverPlans() {
		if p.Action != PlanKept {
			t.Errorf("second run: plan %d %s, want kept", p.PlanID, p.Action)
		}
	}
}

// TestRecoverCarriesIssueLines: a recovered task keeps its closes and
// refs, a task with none keeps '[]', the mirror reads them back out, and
// a file whose lists break the rules is refused as plan creation refuses
// it.
func TestRecoverCarriesIssueLines(t *testing.T) {
	t.Parallel()
	r := newRecoverEnv(t)
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{
		ID: 70, Title: "lines", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{
			{ID: 701, Name: "a", Title: "a", Class: "implement", State: "ready", Closes: []int64{3, 4}, Refs: []int64{9}},
			{ID: 702, Name: "b", Title: "b", Class: "implement", State: "ready"},
		},
	})
	r.recoverPlans()
	if got := r.str("SELECT closes || refs FROM tasks WHERE id = 701"); got != "[3,4][9]" {
		t.Errorf("recovered closes/refs = %q, want [3,4][9]", got)
	}
	if got := r.str("SELECT closes || refs FROM tasks WHERE id = 702"); got != "[][]" {
		t.Errorf("a task with none recovered %q, want [][]", got)
	}
	snap := r.planSnapshot(70)
	if a := taskByName(t, snap, "a"); !slices.Equal(a.Closes, []int64{3, 4}) || !slices.Equal(a.Refs, []int64{9}) {
		t.Errorf("mirrored closes/refs = %v/%v", a.Closes, a.Refs)
	}
	if b := taskByName(t, snap, "b"); len(b.Closes) != 0 || len(b.Refs) != 0 {
		t.Errorf("mirrored lines of a plain task = %v/%v", b.Closes, b.Refs)
	}

	r.pushFile(planfile.Plan{
		ID: 71, Title: "bad lines", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{{ID: 711, Name: "x", Title: "x", Class: "implement", State: "ready", Closes: []int64{5}, Refs: []int64{5}}},
	})
	for _, p := range r.recoverPlans() {
		if p.PlanID == 71 && p.Action == PlanRebuilt {
			t.Errorf("a plan with a number in both lists was rebuilt: %+v", p)
		}
	}
	if got := r.int("SELECT COUNT(*) FROM tasks WHERE id = 711"); got != 0 {
		t.Errorf("the refused plan's task was written")
	}
}

// TestRecoverCarriesCommitLines: a recovered task keeps its commit_lines,
// a task with none keeps '[]', the mirror reads them back out, and a file
// whose lines break the rules is refused as plan creation refuses it.
func TestRecoverCarriesCommitLines(t *testing.T) {
	t.Parallel()
	r := newRecoverEnv(t)
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	lines := []string{"Refs org/private#6", "second"}
	r.pushFile(planfile.Plan{
		ID: 80, Title: "lines", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{
			{ID: 801, Name: "a", Title: "a", Class: "implement", State: "ready", CommitLines: lines},
			{ID: 802, Name: "b", Title: "b", Class: "implement", State: "ready"},
		},
	})
	r.recoverPlans()
	if got := r.str("SELECT commit_lines FROM tasks WHERE id = 801"); got != `["Refs org/private#6","second"]` {
		t.Errorf("recovered commit_lines = %q", got)
	}
	if got := r.str("SELECT commit_lines FROM tasks WHERE id = 802"); got != "[]" {
		t.Errorf("a task with none recovered %q, want []", got)
	}
	snap := r.planSnapshot(80)
	if got := taskByName(t, snap, "a").CommitLines; !slices.Equal(got, lines) {
		t.Errorf("mirrored commit_lines = %q, want %q", got, lines)
	}
	if got := taskByName(t, snap, "b").CommitLines; len(got) != 0 {
		t.Errorf("mirrored commit_lines of a plain task = %q", got)
	}

	r.pushFile(planfile.Plan{
		ID: 81, Title: "bad lines", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{{ID: 811, Name: "x", Title: "x", Class: "implement", State: "ready", CommitLines: []string{""}}},
	})
	for _, p := range r.recoverPlans() {
		if p.PlanID == 81 && p.Action == PlanRebuilt {
			t.Errorf("a plan with an empty commit line was rebuilt: %+v", p)
		}
	}
	if got := r.int("SELECT COUNT(*) FROM tasks WHERE id = 811"); got != 0 {
		t.Errorf("the refused plan's task was written")
	}
}

// TestRecoverCarriesToolGrants: a recovered task keeps its grants — a
// legacy prefix pattern a file written before issue #277 holds loads and
// is recorded as its narrow form — and one with none keeps the empty
// default; a file naming a pattern outside the allowlist is refused as
// plan creation refuses it.
func TestRecoverCarriesToolGrants(t *testing.T) {
	t.Parallel()
	r := newRecoverEnv(t)
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	grants := []string{"Bash(git merge:*)", "Bash(git add:*)"}
	narrow := []string{"Bash(git merge --no-commit:*)", "Bash(git add:*)"}
	r.pushFile(planfile.Plan{
		ID: 60, Title: "grants", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{
			{ID: 601, Name: "a", Title: "a", Class: "implement", State: "ready", ToolGrants: grants},
			{ID: 602, Name: "b", Title: "b", Class: "implement", State: "ready"},
		},
	})
	r.recoverPlans()
	if got := r.str("SELECT tool_grants FROM tasks WHERE id = 601"); got != `["Bash(git merge --no-commit:*)","Bash(git add:*)"]` {
		t.Errorf("recovered grants = %q, want the narrow forms", got)
	}
	if got := r.str("SELECT tool_grants FROM tasks WHERE id = 602"); got != "" {
		t.Errorf("a task with no grants recovered %q, want the empty default", got)
	}
	// The mirror reads them back out, in the narrow forms.
	snap := r.planSnapshot(60)
	if got := taskByName(t, snap, "a").ToolGrants; !slices.Equal(got, narrow) {
		t.Errorf("mirrored grants = %v, want %v", got, narrow)
	}
	if got := taskByName(t, snap, "b").ToolGrants; len(got) != 0 {
		t.Errorf("mirrored grants of a plain task = %v", got)
	}

	r.pushFile(planfile.Plan{
		ID: 61, Title: "bad grants", State: "active",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{{ID: 611, Name: "x", Title: "x", Class: "implement", State: "ready", ToolGrants: []string{"Bash(rm:*)"}}},
	})
	for _, p := range r.recoverPlans() {
		if p.PlanID == 61 && p.Action == PlanRebuilt {
			t.Errorf("a plan with an out-of-allowlist grant was rebuilt: %+v", p)
		}
	}
	if got := r.int("SELECT COUNT(*) FROM tasks WHERE id = 611"); got != 0 {
		t.Errorf("the refused plan's task was written")
	}
}

// TestRecoverRequeuesAReviewingPlansReview: a plan the file shows
// reviewing has no plan_review job in the restored store; recovery queues
// its round again, so the plan does not wait in reviewing forever.
func TestRecoverRequeuesAReviewingPlansReview(t *testing.T) {
	r := &recoverEnv{env: newEnvCfg(t, func(c *Config) { c.PlanReview = nil }), remote: testsupport.NewGitRemote(t)}
	r.exec("UPDATE projects SET repo_url = ? WHERE id = ?", r.remote, r.project)
	r.offerForeman(r.runner1)
	r.offerReviewer()
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{
		ID: 50, Title: "the plan under review", State: "reviewing",
		Created: stored.Add(time.Hour), Updated: stored.Add(2 * time.Hour),
		Tasks: []planfile.Task{
			{ID: 501, Name: "a", Title: "build a", Class: "implement", State: "pending"},
			{ID: 502, Name: "b", Title: "build b", Class: "implement", State: "pending"},
		},
	})
	res := r.recoverPlans()
	if len(res) != 1 || res[0].Action != PlanRebuilt {
		t.Fatalf("results = %+v, want plan 50 rebuilt", res)
	}
	if got := r.str("SELECT state FROM plans WHERE id = 50"); got != planReviewing {
		t.Fatalf("plan state = %q, want %s", got, planReviewing)
	}
	if got := r.int("SELECT COUNT(*) FROM jobs WHERE key = ? AND status = 'queued'", planReviewKey(50)); got != 1 {
		t.Errorf("queued plan_review jobs = %d, want the round requeued", got)
	}
	if got := r.int("SELECT review_round FROM plans WHERE id = 50"); got != 1 {
		t.Errorf("review round = %d, want 1", got)
	}
}

func TestRecoverUpdatesPlanWhoseFileIsNewer(t *testing.T) {
	r := newRecoverEnv(t)
	stored := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{
		ID: r.plan, Title: "a plan", State: "done",
		Created: stored, Updated: stored.Add(time.Hour),
		Tasks: []planfile.Task{{ID: r.task, Tier: "light", Effort: "medium", Title: "the task", Class: "implement", State: "done", Branch: "brigada/t"}},
	})
	res := r.recoverPlans()
	if len(res) != 1 || res[0].Action != PlanUpdated {
		t.Fatalf("results = %+v, want one updated", res)
	}
	if got := r.str("SELECT state FROM plans WHERE id = ?", r.plan); got != "done" {
		t.Errorf("plan state = %q, want done", got)
	}
	if got := r.str("SELECT state || '|' || branch FROM tasks WHERE id = ?", r.task); got != "done|brigada/t" {
		t.Errorf("task = %q", got)
	}
	if got := r.str("SELECT tier || '|' || effective_tier || '|' || effort FROM tasks WHERE id = ?", r.task); got != "light|light|medium" {
		t.Errorf("updated task settings = %q", got)
	}
	// The task's spec, which a file never carries, is untouched.
	if got := r.str("SELECT spec FROM tasks WHERE id = ?", r.task); got != "the spec" {
		t.Errorf("task spec = %q, want it kept", got)
	}
}

func TestRecoverSkipsAFileItCannotApply(t *testing.T) {
	r := newRecoverEnv(t)
	later := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{
		ID: 50, Title: "bad dep", State: "active", Created: later, Updated: later,
		Tasks: []planfile.Task{{ID: 501, Title: "t", Class: "implement", Deps: []string{"ghost"}, State: "pending"}},
	})
	res := r.recoverPlans()
	if len(res) != 1 || res[0].Action != PlanSkipped || !strings.Contains(res[0].Detail, "ghost") {
		t.Fatalf("results = %+v, want one skipped naming the dep", res)
	}
	if got := r.int("SELECT COUNT(*) FROM plans WHERE id = 50"); got != 0 {
		t.Error("a skipped plan was written")
	}
}

func (r *recoverEnv) planSnapshot(plan int64) planfile.Plan {
	r.t.Helper()
	var s planSnapshot
	err := r.st.View(r.ctx, func(tx *sql.Tx) error {
		var err error
		s, err = readPlanSnapshotTx(tx, plan)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return s.plan
}

func TestSnapshotRetentionKeepsSeven(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snaps")
	e := newEnvCfg(t, func(c *Config) { c.SnapshotDir = dir })

	var paths []string
	for i := 0; i < 10; i++ {
		path, err := e.eng.SnapshotIfDue(e.ctx)
		if err != nil || path == "" {
			t.Fatalf("snapshot %d = %q, %v; want one taken", i, path, err)
		}
		paths = append(paths, path)
		// Not due again until the interval passes.
		if again, err := e.eng.SnapshotIfDue(e.ctx); err != nil || again != "" {
			t.Fatalf("a second snapshot the same moment = %q, %v", again, err)
		}
		e.clock.Advance(24 * time.Hour)
	}
	left, err := ListSnapshots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 7 {
		t.Fatalf("snapshots kept = %d, want 7: %v", len(left), left)
	}
	if left[0] != paths[9] || left[6] != paths[3] {
		t.Errorf("kept %v; want the newest seven, %s down to %s", left, paths[9], paths[3])
	}
	if got := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evSnapshotTaken); got != 10 {
		t.Errorf("snapshot events = %d, want 10", got)
	}
	if got := e.str("SELECT json_extract(payload, '$.path') FROM events WHERE kind = ? ORDER BY id DESC LIMIT 1", evSnapshotTaken); got != paths[9] {
		t.Errorf("event path = %q, want %q", got, paths[9])
	}
	if got := e.int("SELECT json_extract(payload, '$.bytes') FROM events WHERE kind = ? ORDER BY id DESC LIMIT 1", evSnapshotTaken); got <= 0 {
		t.Errorf("event bytes = %d, want > 0", got)
	}
}

func TestSnapshotIsOptInAndOutsideTheStore(t *testing.T) {
	e := newEnv(t)
	if path, err := e.eng.SnapshotIfDue(e.ctx); err != nil || path != "" {
		t.Errorf("snapshot with no directory = %q, %v; want nothing", path, err)
	}

	storeDir := t.TempDir()
	e = newEnvAt(t, filepath.Join(storeDir, "store.db"), func(c *Config) { c.SnapshotDir = storeDir })
	if _, err := e.eng.SnapshotIfDue(e.ctx); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("snapshot into the store's own directory = %v, want refusal", err)
	}
	entries, _ := os.ReadDir(storeDir)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), snapshotPrefix) {
			t.Errorf("refused snapshot left %s", ent.Name())
		}
	}
}

// TestRecoverRetroFromPlanFileAlone: a retro the plan file alone
// restores (§14.1) keeps its mark; one without an approving review is
// retired by the engine for its lost evidence, one already done keeps
// its way to the landing, and the mirror writes the mark back.
func TestRecoverRetroFromPlanFileAlone(t *testing.T) {
	r := newRecoverEnv(t)
	at := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{ID: 70, Title: "retro", State: "active", Created: at, Updated: at,
		Tasks: []planfile.Task{{ID: 701, Title: "r", Class: "implement", State: "ready", Retro: true}}})
	r.pushFile(planfile.Plan{ID: 71, Title: "approved retro", State: "active", Created: at, Updated: at,
		Tasks: []planfile.Task{{ID: 711, Title: "r", Class: "implement", State: "done", Retro: true}}})
	res := r.recoverPlans()
	if got := r.str("SELECT state FROM tasks WHERE id = 701"); got != taskRetired {
		t.Errorf("unapproved retro state = %q, want retired", got)
	}
	payload := r.str("SELECT payload FROM events WHERE kind = ? AND task_id = 701", evTaskRetired)
	if !strings.Contains(payload, `"caller":"engine"`) || !strings.Contains(payload, RetroEvidenceLost) {
		t.Errorf("task_retired = %s, want the engine's retro_evidence_lost", payload)
	}
	if got := r.str("SELECT state FROM tasks WHERE id = 711"); got != taskDone {
		t.Errorf("approved retro state = %q, want done", got)
	}
	if n := r.int("SELECT COUNT(*) FROM tasks WHERE id IN (701, 711) AND retro = 1"); n != 2 {
		t.Errorf("restored retro marks = %d, want 2", n)
	}
	for _, p := range res {
		if p.PlanID == 70 && !strings.Contains(p.Detail, "evidence was lost") {
			t.Errorf("plan 70 detail = %q, want the retirement named", p.Detail)
		}
	}
	if !taskByID(t, r.planSnapshot(71), 711).Retro {
		t.Error("the mirror lost the retro mark")
	}
}

// TestRecoverKeepsASnapshotsRetro: a retro the store holds — as a
// snapshot restored it — goes on when a newer file of its plan applies:
// its mark, its bound offer and the cursor stay as they were (§14.1).
func TestRecoverKeepsASnapshotsRetro(t *testing.T) {
	r := newRecoverEnv(t)
	r.offerOpen(2)
	res := r.createPlan([]PlanTask{retroTask()})
	task := res.Tasks[0].TaskID
	cursor := r.str("SELECT task_id || '@' || settled_at FROM retro_cursors WHERE project_id = ?", r.project)
	later := r.clock.Now().Add(time.Hour)
	r.pushFile(planfile.Plan{ID: res.PlanID, Title: "retro", State: "active", Created: later, Updated: later,
		Tasks: []planfile.Task{{ID: task, Title: "r", Class: "implement", State: "ready"}}})
	r.recoverPlans()
	if got := r.str("SELECT state || ' ' || retro FROM tasks WHERE id = ?", task); got != "ready 1" {
		t.Errorf("retro after recovery = %q, want ready and still a retro", got)
	}
	if got := r.int("SELECT COALESCE(retro_task_id, 0) FROM retro_offers WHERE project_id = ?", r.project); got != task {
		t.Errorf("offer bound to %d, want %d", got, task)
	}
	if got := r.str("SELECT task_id || '@' || settled_at FROM retro_cursors WHERE project_id = ?", r.project); got != cursor {
		t.Errorf("cursor = %s, want %s unmoved", got, cursor)
	}
}

func taskByID(t *testing.T, p planfile.Plan, id int64) planfile.Task {
	t.Helper()
	for _, x := range p.Tasks {
		if x.ID == id {
			return x
		}
	}
	t.Fatalf("plan %d has no task %d", p.ID, id)
	return planfile.Task{}
}

// TestRecoverPlanApprovedShapeBaseline (§6.3): recovery keeps a stored
// approved-shape baseline verbatim, gives a plan restored active without
// one the kept shape of its restored tasks, and leaves a plan restored in
// any other state without one until it is activated. The kept shape's
// three estimate highs are in the baseline when a cohort of five stands
// behind each kept class, and left out when none does.
func TestRecoverPlanApprovedShapeBaseline(t *testing.T) {
	created := time.Date(2026, 10, 12, 13, 0, 0, 0, time.UTC) // past seedTS, so each file is newer
	updated := created.Add(time.Hour)
	file := func(id int64, state string, tasks ...planfile.Task) planfile.Plan {
		return planfile.Plan{ID: id, Title: "a plan", State: state, Created: created, Updated: updated, Tasks: tasks}
	}
	task := func(id int64, class, state string) planfile.Task {
		return planfile.Task{ID: id, Title: "t", Class: class, State: state}
	}
	recovered := func(r *recoverEnv, action string) {
		r.t.Helper()
		res := r.recoverPlans()
		if len(res) != 1 || res[0].Action != action {
			r.t.Fatalf("results = %+v, want one %s", res, action)
		}
	}

	t.Run("a stored baseline is kept verbatim", func(t *testing.T) {
		r := newRecoverEnv(t)
		const stored = `{"tasks": 9, "verification_runs": 4, "est_tokens_high": 1200}`
		r.exec("UPDATE plans SET approved_shape_json = ? WHERE id = ?", stored, r.plan)
		r.pushFile(file(r.plan, "active", task(r.task, "implement", "done"), task(901, "review", "pending")))
		recovered(r, PlanUpdated)
		r.wantBaseline(r.plan, "after recovery", stored)
	})

	t.Run("an updated active plan without one", func(t *testing.T) {
		r := newRecoverEnv(t)
		r.pushFile(file(r.plan, "active", task(r.task, "implement", "done"), task(901, "review", "pending")))
		recovered(r, PlanUpdated)
		r.wantBaseline(r.plan, "after recovery", `{"tasks":2,"verification_runs":1}`)
	})

	t.Run("an updated active plan with history behind it", func(t *testing.T) {
		// A cohort of five stands behind each of the plan's classes, so
		// the kept shape's three highs are known and join the baseline:
		// 500 tokens, 300 wall seconds and 1.25 dollars per task's p85.
		r := newRecoverEnv(t)
		f := newCohortFixture(r.env)
		f.cohort(classImplement, "standard", 5, theLadder)
		f.cohort(classReview, "standard", 5, theLadder)
		r.pushFile(file(r.plan, "active", task(r.task, "implement", "done"), task(901, "review", "pending")))
		recovered(r, PlanUpdated)
		r.wantBaseline(r.plan, "after recovery", `{"tasks":2,"verification_runs":1,"est_tokens_high":1000,"est_usd_high":2.5,"est_wall_seconds_high":600}`)
	})

	t.Run("a rebuilt active plan", func(t *testing.T) {
		r := newRecoverEnv(t)
		barrier := task(604, "implement", "pending")
		barrier.WaitLanded = true
		r.pushFile(file(60, "active", task(601, "implement", "done"), task(602, "review", "cancelled"),
			task(603, "implement", "retired"), barrier))
		recovered(r, PlanRebuilt)
		r.wantBaseline(60, "after recovery", `{"tasks":3,"verification_runs":1}`)
	})

	t.Run("a plan awaiting approval", func(t *testing.T) {
		r := newRecoverEnv(t)
		r.pushFile(file(61, planAwaitingApproval, task(611, "implement", "pending"), task(612, "implement", "pending")))
		recovered(r, PlanRebuilt)
		r.wantBaseline(61, "after recovery", "")
		if _, err := r.eng.ApprovePlan(r.ctx, 0, 61); err != nil {
			t.Fatalf("approve: %v", err)
		}
		r.wantBaseline(61, "after the approval", `{"tasks":2,"verification_runs":0}`)
	})

	t.Run("a finished plan", func(t *testing.T) {
		r := newRecoverEnv(t)
		r.pushFile(file(62, planDone, task(621, "implement", "done")))
		recovered(r, PlanRebuilt)
		r.wantBaseline(62, "after recovery", "")
	})
}
