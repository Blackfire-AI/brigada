package engine

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
)

// liveBase reads a role's shipped default, the base a role on base:
// default carries.
func liveBase(t *testing.T, role string) string {
	t.Helper()
	text, err := defaults.LiveRoleText(role)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// jobMeta reads a job's recorded prompt meta.
func (e *env) jobMeta(id int64) promptMeta {
	e.t.Helper()
	var m promptMeta
	if err := json.Unmarshal([]byte(e.str("SELECT prompt_meta FROM jobs WHERE id = ?", id)), &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// assertBefore fails unless each part is in p, in the order given.
func assertBefore(t *testing.T, p string, parts ...string) {
	t.Helper()
	at := -1
	for _, part := range parts {
		i := strings.Index(p, part)
		if i <= at {
			t.Fatalf("%q out of order or absent in:\n%s", part, p)
		}
		at = i
	}
}

// TestBasePlacedInPrompts: on base: default the worker, reviewer and
// foreman prompts carry each role's base in its own <role-default>
// section before the role's rules (§5.9 'Prompt placement and bounds'),
// and the job's meta records the base's digest and defaults version.
// A role the map leaves out (plan_review here) gets no base.
func TestBasePlacedInPrompts(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "openai", "review")
	e.importBase("instructions_base:\n  worker: default\n  reviewer: default\n  foreman: default\n")
	e.setRole(RoleWorker, "our worker rule")
	e.setRole(RoleReviewer, "our reviewer rule")
	e.setRole(RoleForeman, "our foreman rule")
	worker, reviewer, foremanBase := liveBase(t, RoleWorker), liveBase(t, RoleReviewer), liveBase(t, RoleForeman)

	res := e.createPlan([]PlanTask{{Spec: "do it"}})
	p := e.jobPrompt(res.Tasks[0].JobID)
	assertBefore(t, p, "End your final message", "\n<worker-default>\n", "\n</worker-default>\n", "\n<worker-instructions>\nour worker rule\n</worker-instructions>\n", "\n<task-spec>\n")
	if !strings.Contains(p, strings.TrimSpace(strings.SplitN(worker, "\n", 2)[0])) {
		t.Errorf("work prompt lacks the worker base's text:\n%s", p)
	}
	if m := e.jobMeta(res.Tasks[0].JobID); m.InstructionsBase != instructionsDigest(worker) || m.BaseVersion != defaults.Version || m.Instructions != instructionsDigest("our worker rule") {
		t.Errorf("work job meta = %+v, want the worker base %s recorded beside the rules", m, defaults.Version)
	}

	branch := e.authored(author)
	rv, err := e.reviewBranch(branch)
	if err != nil {
		t.Fatal(err)
	}
	rp := e.jobPrompt(rv.JobID)
	assertBefore(t, rp, "End your final message", "\n<reviewer-default>\n", "\n<reviewer-instructions>\nour reviewer rule\n", "\n<worker-default>\n", "\n<worker-instructions>\nour worker rule\n", "\n<task-spec>\n")
	if m := e.jobMeta(rv.JobID); m.InstructionsBase != instructionsDigest(worker) || m.ReviewerBase != instructionsDigest(reviewer) {
		t.Errorf("review job meta = %+v, want both bases' digests", m)
	}

	var fp string
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		var err error
		fp, err = foremanPromptTx(tx, "", e.project, ForemanInbox{}, e.clock.Now())
		return err
	}); err != nil {
		t.Fatalf("foreman prompt: %v", err)
	}
	assertBefore(t, fp, "\n<foreman-default>\n", "\n</foreman-default>\n", "\n<foreman-instructions>\nour foreman rule\n</foreman-instructions>\n", "You are waking up")
	if !strings.Contains(fp, strings.TrimSpace(strings.SplitN(foremanBase, "\n", 2)[0])) {
		t.Errorf("foreman prompt lacks the foreman base's text:\n%s", fp)
	}
}

// TestNoBaseLeavesPromptsAlone: with instructions_base unset no prompt
// gains a base section, and no job meta names a base (§5.9 'Upgrade to
// the base layer').
func TestNoBaseLeavesPromptsAlone(t *testing.T) {
	e := newEnv(t)
	e.agented("author", "anthropic", "implement")
	e.setRole(RoleWorker, "our worker rule")
	res := e.createPlan([]PlanTask{{Spec: "do it"}})
	p := e.jobPrompt(res.Tasks[0].JobID)
	if strings.Contains(p, "-default>") || strings.Contains(p, "brigada's default") || !strings.Contains(p, "\n<worker-instructions>\nour worker rule\n</worker-instructions>\n") {
		t.Errorf("work prompt with no base:\n%s", p)
	}
	if m := e.jobMeta(res.Tasks[0].JobID); m.InstructionsBase != "" || m.ReviewerBase != "" || m.BaseVersion != "" {
		t.Errorf("work job meta = %+v, want no base", m)
	}
}

// TestPromptBoundsCountProjectTextsOnly: the per-prompt bounds count the
// project's texts alone (§5.9 'Bounds'): a recorded base rides on top of
// them and never spends the project's budget.
func TestPromptBoundsCountProjectTextsOnly(t *testing.T) {
	base := &RoleBase{Text: strings.Repeat("b", 8192), Version: defaults.Version, Bytes: 8192}
	ti := TaskInstructions{
		Worker:   RoleSnapshot{Text: "rules", Base: base},
		Reviewer: RoleSnapshot{Text: "review", Base: base},
		Skills:   []TaskSkill{{Name: "s", Text: "skill"}},
	}
	if got, want := ti.WorkerBytes(), len("rules")+len("skill"); got != want {
		t.Errorf("WorkerBytes = %d, want %d: the base counted", got, want)
	}
	if got, want := ti.ReviewerBytes(), len("rules")+len("review")+len("skill"); got != want {
		t.Errorf("ReviewerBytes = %d, want %d: a base counted", got, want)
	}
}
