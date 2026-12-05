package engine

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// setBaseAll writes instructions_base into the project's stored settings,
// naming base for every role and keeping every other setting as it is.
func (e *env) setBaseAll(base string) {
	e.t.Helper()
	row := map[string]json.RawMessage{}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); raw != "" {
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			e.t.Fatal(err)
		}
	}
	m := map[string]string{}
	for _, role := range RoleKeys {
		m[role] = base
	}
	b, _ := json.Marshal(m)
	row[configKeyInstructionsBase] = b
	out, _ := json.Marshal(row)
	e.exec("UPDATE projects SET settings = ? WHERE id = ?", string(out), e.project)
}

// TestRetroPromptsCarryTheBase: on base: default a retro's work and
// review prompts carry, after the evidence, the base of each listed role
// as read-only reference data in its own <retro-base> section naming the
// role's rules file, and the job's meta names the defaults version
// (§14.2). A role under a local override or not configured is not listed
// and carries none. On base: none the prompts carry no base at all.
func TestRetroPromptsCarryTheBase(t *testing.T) {
	for _, base := range []string{InstructionsBaseDefault, InstructionsBaseNone} {
		t.Run(base, func(t *testing.T) {
			e := newEnv(t)
			e.offerOpen(2)
			e.seedRoleFiles()
			e.setBaseAll(base)
			res := e.createPlan([]PlanTask{retroTask()})
			task := res.Tasks[0].TaskID
			work := e.jobPrompt(res.Tasks[0].JobID)
			var review, meta string
			if err := e.st.Update(e.ctx, func(tx *sql.Tx) (err error) {
				review, meta, err = freshReviewPromptTx(tx, task)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for name, p := range map[string]string{"work": work, "review": review} {
				if base == InstructionsBaseNone {
					if strings.Contains(p, "<retro-base") {
						t.Errorf("%s prompt on none carries a base", name)
					}
					continue
				}
				for role, file := range map[string]string{RoleForeman: "docs/foreman.md", RoleWorker: ".brigada/instructions/worker.md"} {
					open := "\n<retro-base role=\"" + role + "\">\nrules file: " + file + "\n\n"
					assertBefore(t, p, "\n</retro-evidence>\n", open)
					if _, rest, _ := strings.Cut(p, open); !strings.Contains(rest, "\n</retro-base>\n") {
						t.Errorf("%s prompt: the %s base is not closed", name, role)
					}
					first := strings.TrimSpace(strings.SplitN(liveBase(t, role), "\n", 2)[0])
					if !strings.Contains(p, first) {
						t.Errorf("%s prompt lacks the %s base's text", name, role)
					}
				}
				for _, role := range []string{RoleReviewer, RolePlanReview} {
					if strings.Contains(p, "<retro-base role=\""+role+"\">") {
						t.Errorf("%s prompt carries the base of %s, which is not listed", name, role)
					}
				}
				if n := strings.Count(p, "</retro-base>"); n != 2 {
					t.Errorf("%s prompt has %d closing base tags, want one per listed role", name, n)
				}
				if strings.Contains(p, "<worker-default>") || strings.Contains(p, "<foreman-default>") {
					t.Errorf("%s prompt carries a base as instructions", name)
				}
			}
			wantVersion := ""
			if base == InstructionsBaseDefault {
				wantVersion = defaults.Version
			}
			if m := e.jobMeta(res.Tasks[0].JobID); m.Template != prompt.RetroWorkerTemplateVersion || m.BaseVersion != wantVersion {
				t.Errorf("work meta = %+v, want the retro worker's template and base version %q", m, wantVersion)
			}
			if want := marshalPromptMeta(promptMeta{Template: prompt.RetroReviewTemplateVersion, BaseVersion: wantVersion}); meta != want {
				t.Errorf("review meta = %s, want %s", meta, want)
			}
		})
	}
}

// TestRetroBasesWithinTheirBound: the four shipped bases together fit the
// 32768 bytes a retro's prompt carries on top of its evidence (§14.2).
func TestRetroBasesWithinTheirBound(t *testing.T) {
	total := 0
	for _, role := range RoleKeys {
		total += len(liveBase(t, role))
	}
	if total > prompt.RetroBasesBound {
		t.Errorf("the four bases are %d bytes, over the %d-byte bound", total, prompt.RetroBasesBound)
	}
}

// TestRetroEditsRulesNeverTheBase: whatever the base, a retro's listed
// files are the role files alone, and its application stores each role's
// text as the project's rules, byte for byte, and leaves instructions_base
// as it was: on default the next task composes the binary's base followed
// by the retro's rules, on none the rules alone (§5.9, §14.2, §14.4). A
// text for the binary's default file is no listed file, and the
// application refuses it.
func TestRetroEditsRulesNeverTheBase(t *testing.T) {
	for _, base := range []string{InstructionsBaseDefault, InstructionsBaseNone} {
		t.Run(base, func(t *testing.T) {
			e, author := retroApplyEnv(t, "")
			e.setBaseAll(base)
			var files []string
			if err := e.st.Update(e.ctx, func(tx *sql.Tx) (err error) {
				files, err = retroFilesTx(tx, e.task)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if want := "docs/foreman.md .brigada/instructions/worker.md .brigada/skills/*/SKILL.md"; strings.Join(files, " ") != want {
				t.Errorf("listed files = %v, want %s", files, want)
			}
			settings := e.str("SELECT settings FROM projects WHERE id = ?", e.project)
			e.landRetro(author, "pushed", retroTexts())
			e.assertApplied()
			var before, after map[string]json.RawMessage
			_ = json.Unmarshal([]byte(settings), &before)
			_ = json.Unmarshal([]byte(e.str("SELECT settings FROM projects WHERE id = ?", e.project)), &after)
			if string(after[configKeyInstructionsBase]) != string(before[configKeyInstructionsBase]) {
				t.Errorf("instructions_base = %s after the retro, want %s", after[configKeyInstructionsBase], before[configKeyInstructionsBase])
			}

			res := e.createPlan([]PlanTask{{Spec: "next"}})
			if got := e.taskInstructions(res.Tasks[0].TaskID); got != "a rule\nrun the tests first\n" {
				t.Errorf("the next task's rules = %q, want the retro's text alone", got)
			}
			p := e.jobPrompt(res.Tasks[0].JobID)
			if base == InstructionsBaseDefault {
				assertBefore(t, p, "\n<worker-default>\n", "\n</worker-default>\n", "\n<worker-instructions>\na rule\nrun the tests first\n\n</worker-instructions>\n")
			} else if strings.Contains(p, "<worker-default>") {
				t.Errorf("the next task on none carries a base")
			}
		})
	}
	e, author := retroApplyEnv(t, "")
	e.setBaseAll(InstructionsBaseDefault)
	e.landRetro(author, "pushed", append(retroTexts(), RetroText{Path: "internal/defaults/foreman.md", Text: "a new default"}))
	e.assertNotApplied("after a text for the default's file")
	if p, ok := e.taskEvent(e.task, evRetroApplyFailed); !ok || !strings.Contains(p.Reason, "internal/defaults/foreman.md") {
		t.Errorf("retro_apply_failed = %+v (%v), want the default's file named", p, ok)
	}
}
