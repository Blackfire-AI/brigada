package engine

import (
	"database/sql"
	"errors"
	"testing"
)

// TestRetroSourceRoundTrip: a role text and a skill a landed retro
// stores (§14.4) read back with the source retro, the landed commit and
// the digest of the text each replaced, in the role read, the skills
// list and the status; the setters check the text as an import does and
// want the commit; and an import or a local set over a retro row clears
// its commit and replaced digest.
func TestRetroSourceRoundTrip(t *testing.T) {
	e := newEnv(t)
	old := mustSetRole(t, e, RoleReviewer, "Check the tests.")
	e.importSkills(Skill{Name: "bugfix", Description: "fix a bug", Text: "reproduce first"}, Skill{Name: "refactor", Text: "no API change"})
	oldSkill := e.str("SELECT digest FROM skills WHERE project_id = ? AND name = 'bugfix'", e.project)

	update := func(fn func(tx *sql.Tx) error) error {
		return e.eng.store.Store.Update(e.ctx, fn)
	}
	now := e.clock.Now()
	if err := update(func(tx *sql.Tx) error {
		if err := setRoleRetroTx(tx, e.project, RoleReviewer, "Check the tests.\nName the failing case.", "c0ffee1234567890", old.Digest, now); err != nil {
			return err
		}
		if err := setSkillRetroTx(tx, e.project, Skill{Name: "bugfix", Description: "fix a bug", Text: "reproduce first, then fix"}, "c0ffee1234567890", oldSkill); err != nil {
			return err
		}
		return setSkillRetroTx(tx, e.project, Skill{Name: "triage", Description: "sort a report", Text: "read the log"}, "c0ffee1234567890", "")
	}); err != nil {
		t.Fatalf("store the retro texts: %v", err)
	}

	ri := mustRole(t, e, RoleReviewer)
	if ri.State != RoleStateFile || ri.Source != SourceRetro || ri.RetroCommit != "c0ffee1234567890" || ri.ReplacedDigest != old.Digest ||
		ri.Text != "Check the tests.\nName the failing case." || ri.Digest != instructionsDigest(ri.Text) || ri.Version != "" ||
		ri.Provenance != "retro c0ffee1234567890" {
		t.Errorf("reviewer after the retro = %+v, want the retro text with its commit and replaced digest", ri)
	}
	skills, err := e.eng.Skills(e.ctx, envRepo)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Skill{}
	for _, s := range skills {
		byName[s.Name] = s
	}
	if s := byName["bugfix"]; s.Source != SourceRetro || s.RetroCommit != "c0ffee1234567890" || s.ReplacedDigest != oldSkill ||
		s.Text != "reproduce first, then fix" || s.Digest != instructionsDigest(s.Text) || s.For != SkillForBoth {
		t.Errorf("bugfix after the retro = %+v, want the retro text with its commit and replaced digest", s)
	}
	if s := byName["triage"]; s.Source != SourceRetro || s.RetroCommit != "c0ffee1234567890" || s.ReplacedDigest != "" {
		t.Errorf("a skill the retro added = %+v, want retro with no replaced digest", s)
	}
	if s := byName["refactor"]; s.Source != SourceImported || s.RetroCommit != "" || s.ReplacedDigest != "" {
		t.Errorf("a skill the retro left = %+v, want it imported as it was", s)
	}

	if err := e.eng.store.Store.View(e.ctx, func(tx *sql.Tx) error {
		roles, sk, err := statusGuidanceTx(tx, e.project, false)
		if err != nil {
			return err
		}
		for _, r := range roles {
			if r.Role == RoleReviewer && (r.Source != SourceRetro || r.RetroCommit != "c0ffee1234567890") {
				t.Errorf("status reviewer = %+v, want source retro with its commit", r)
			}
		}
		for _, s := range sk {
			if s.Name == "bugfix" && (s.Source != SourceRetro || s.RetroCommit != "c0ffee1234567890") {
				t.Errorf("status bugfix = %+v, want source retro with its commit", s)
			}
			if s.Name == "refactor" && (s.Source != SourceImported || s.RetroCommit != "") {
				t.Errorf("status refactor = %+v, want imported", s)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The setters check the text as an import does and want the commit.
	for name, fn := range map[string]func(tx *sql.Tx) error{
		"unknown role":   func(tx *sql.Tx) error { return setRoleRetroTx(tx, e.project, "boss", "x", "c1", "", now) },
		"NUL role text":  func(tx *sql.Tx) error { return setRoleRetroTx(tx, e.project, RoleWorker, "a\x00b", "c1", "", now) },
		"no role commit": func(tx *sql.Tx) error { return setRoleRetroTx(tx, e.project, RoleWorker, "x", "", "", now) },
		"skill name": func(tx *sql.Tx) error {
			return setSkillRetroTx(tx, e.project, Skill{Name: "Bad Name", Text: "x"}, "c1", "")
		},
		"no skill commit": func(tx *sql.Tx) error {
			return setSkillRetroTx(tx, e.project, Skill{Name: "bugfix", Text: "x"}, "", "")
		},
	} {
		if err := update(fn); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("%s: err = %v, want ErrInvalidSetting", name, err)
		}
	}
	if got := mustRole(t, e, RoleReviewer); got.RetroCommit != "c0ffee1234567890" {
		t.Errorf("reviewer after the refusals = %+v, want the retro text kept", got)
	}

	// A local set over the retro row clears its commit and replaced digest.
	ri = mustSetRole(t, e, RoleReviewer, "Mine.")
	if ri.Source != SourceLocal || ri.RetroCommit != "" || ri.ReplacedDigest != "" || ri.Provenance != SourceLocal {
		t.Errorf("reviewer after a local set = %+v, want local with no retro commit", ri)
	}
	// An import of an edited file replaces the retro skill it names with
	// an imported one. (A file still holding the text the retro replaced
	// would be behind it and keep the retro's, §14.4.) The skill the
	// retro added, which this import lacks with no word on the retro's
	// commit, is behind the retro and stays as stored (§14.4).
	for _, s := range e.importSkills(Skill{Name: "bugfix", Text: "reproduce first, step by step"}) {
		switch s.Name {
		case "triage":
			if s.Source != SourceRetro || s.RetroCommit != "c0ffee1234567890" {
				t.Errorf("the retro's added skill after an import lacking it = %+v, want it kept", s)
			}
		default:
			if s.Source != SourceImported || s.RetroCommit != "" || s.ReplacedDigest != "" {
				t.Errorf("skill after an import = %+v, want imported", s)
			}
		}
	}
}
