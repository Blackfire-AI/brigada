package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
)

// RetroText is one listed file a landed retro member's squashed commit
// changed, as the runner read it from that commit (§12.3, §14.4) and the
// land job's completion carries it in the member's landing record. Path
// is the repo-relative file. A role file's Text is its text without the
// header; a SKILL.md's Skill is the skill as an import sends it, tree
// digest included. Removed marks a file the commit deleted, and Error a
// file the runner could not read as an import would (a frontmatter it
// refuses): neither has a text, so either fails the application.
type RetroText struct {
	Path    string `json:"path"`
	Text    string `json:"text,omitempty"`
	Skill   *Skill `json:"skill,omitempty"`
	Removed bool   `json:"removed,omitempty"`
	Error   string `json:"error,omitempty"`
}

// retroTextDigest is one text an application changed, in the
// retro_applied event (§9, §14.5): its key as an import names it
// (instructions.<role>, skill.<name>), the digest of the text it replaced
// (” for a skill the retro added) and the new text's.
type retroTextDigest struct {
	Key string `json:"key"`
	Old string `json:"old,omitempty"`
	New string `json:"new"`
}

// retroTextsMissing is the reason an application fails on a landing that
// carried no texts (§14.3, §14.4).
const retroTextsMissing = "the landing carried no texts for the retro"

// keepRetroTextsTx keeps a landed retro's texts with its landing record
// until its commit is published (§14.4): the landing waits with
// retro_pending set, the texts as the completion carried them, none when
// it carried none. A task that is no retro keeps nothing.
func keepRetroTextsTx(tx *sql.Tx, taskID int64, texts []RetroText) error {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return err
	}
	raw := ""
	if len(texts) > 0 {
		b, err := json.Marshal(texts)
		if err != nil {
			return fmt.Errorf("encode the retro texts of task %d: %w", taskID, err)
		}
		raw = string(b)
	}
	if _, err := tx.Exec("UPDATE landings SET retro_texts = ?, retro_pending = 1 WHERE task_id = ?", raw, taskID); err != nil {
		return fmt.Errorf("keep the retro texts of task %d: %w", taskID, err)
	}
	return nil
}

// applyPublishedRetrosTx applies the texts of every landed retro of the
// project whose commit is now published on the land target (§14.4) — at
// brigada's own push, or when the trailer scan finds the commit there —
// each once: the landing's retro_pending is spent whatever the outcome.
// A landing still waiting at the push gate, or left to the user's push,
// keeps its texts and the store keeps its own.
func (e *Engine) applyPublishedRetrosTx(tx *sql.Tx, project int64, now time.Time) error {
	rows, err := tx.Query(`SELECT task_id, commit_sha, retro_texts FROM landings
		WHERE project_id = ? AND retro_pending = 1 AND pushed = 'pushed' ORDER BY id`, project)
	if err != nil {
		return fmt.Errorf("read the published retros of project %d: %w", project, err)
	}
	type pending struct {
		task   int64
		commit string
		raw    string
	}
	var due []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.task, &p.commit, &p.raw); err != nil {
			rows.Close()
			return fmt.Errorf("read the published retros of project %d: %w", project, err)
		}
		due = append(due, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("read the published retros of project %d: %w", project, err)
	}
	for _, p := range due {
		if _, err := tx.Exec("UPDATE landings SET retro_pending = 0 WHERE task_id = ?", p.task); err != nil {
			return fmt.Errorf("spend the retro texts of task %d: %w", p.task, err)
		}
		var texts []RetroText
		if p.raw != "" {
			if err := json.Unmarshal([]byte(p.raw), &texts); err != nil {
				return fmt.Errorf("read the retro texts of task %d: %w", p.task, err)
			}
		}
		if err := e.applyRetroTx(tx, project, p.task, p.commit, texts, now); err != nil {
			return err
		}
	}
	return nil
}

// retroWrite is one text an application stores: a role's or a skill's.
type retroWrite struct {
	role     string // the role, for a role file
	path     string // the role file the text came from
	skill    *Skill // the skill, for a SKILL.md
	replaced string // the digest of the text it replaces, '' for none
	key      string
}

// applyRetroTx applies one published retro's texts (§14.4), all or
// nothing: every text is checked first — a listed file, a role file
// against the file the store names for the role, a SKILL.md against the
// task's skills_dir and its directory's name, each validated as an
// import's — and only when all pass are they stored, with the source
// retro, the landed commit and the digest of the text each replaced. A
// role under a local override keeps its text, as against an import. The
// worker's text is the instructions setting too (§5.9), so both are
// written, the setting marked as the import's so the next import meets it
// as it meets an imported text. The offer the retro answered records the
// commit (retro_offers.applied_commit), which the effect lines read
// (§14.2), and retro_applied names each text's old and new digests. Any
// failure — a text that fails validation, or none carried at all — stores
// nothing and records retro_apply_failed, a judgment event that wakes the
// foreman with the reason; the landing stands either way. A role's text is
// the project's rules alone and is stored as such: the application never
// writes a base or the instructions_base setting, so on base: default the
// role still composes the binary's base followed by the retro's rules
// (§5.9 'Two layers', §14.2), and a text for any other file — a default's
// among them — is no listed file and refuses the application.
func (e *Engine) applyRetroTx(tx *sql.Tx, project, taskID int64, commit string, texts []RetroText, now time.Time) error {
	writes, why, err := planRetroWritesTx(tx, project, taskID, texts)
	if err != nil {
		return err
	}
	if why != "" {
		return inboxEventTx(tx, evRetroApplyFailed, project, taskID, 0, eventPayload{
			Commit: commit, Reason: boundNote("the retro's texts were not applied: " + why),
		}, now)
	}
	var changed []retroTextDigest
	for _, w := range writes {
		if w.skill != nil {
			if err := setSkillRetroTx(tx, project, *w.skill, commit, w.replaced); err != nil {
				return err
			}
			changed = append(changed, retroTextDigest{Key: w.key, Old: w.replaced, New: w.skill.Digest})
			continue
		}
		text := ""
		for _, t := range texts {
			if t.Path == w.path {
				text = t.Text
			}
		}
		if err := setRoleRetroTx(tx, project, w.role, text, commit, w.replaced, now); err != nil {
			return err
		}
		// The row keeps naming the file its text came from (§14.3).
		if _, err := tx.Exec("UPDATE role_instructions SET path = ? WHERE project_id = ? AND role = ?", w.path, project, w.role); err != nil {
			return fmt.Errorf("record the %s file of project %d: %w", w.role, project, err)
		}
		if w.role == RoleWorker {
			if err := setWorkerSettingRetroTx(tx, project, text, now); err != nil {
				return err
			}
		}
		changed = append(changed, retroTextDigest{Key: w.key, Old: w.replaced, New: instructionsDigest(text)})
	}
	if _, err := tx.Exec("UPDATE retro_offers SET applied_commit = ? WHERE retro_task_id = ?", commit, taskID); err != nil {
		return fmt.Errorf("record the applied commit of retro task %d: %w", taskID, err)
	}
	keys := make([]string, len(changed))
	for i, c := range changed {
		keys[i] = c.Key
	}
	reason := "no text changed"
	if len(keys) > 0 {
		reason = "applied " + strings.Join(keys, ", ")
	}
	_, err = appendEventTx(tx, evRetroApplied, project, taskID, 0, eventPayload{
		Commit: commit, Reason: boundNote(reason), RetroTexts: changed,
	}, now)
	return err
}

// planRetroWritesTx checks a retro's texts against the store and returns
// what the application writes, or the reason it refuses them all. A text
// equal to the stored one, or a role under a local override, is no write.
func planRetroWritesTx(tx *sql.Tx, project, taskID int64, texts []RetroText) ([]retroWrite, string, error) {
	if len(texts) == 0 {
		return nil, retroTextsMissing, nil
	}
	type roleRow struct {
		role, source, digest string
	}
	byPath := map[string]roleRow{}
	rows, err := tx.Query("SELECT role, source, digest, path FROM role_instructions WHERE project_id = ? AND path <> ''", project)
	if err != nil {
		return nil, "", fmt.Errorf("read the role files of project %d: %w", project, err)
	}
	for rows.Next() {
		var r roleRow
		var p string
		if err := rows.Scan(&r.role, &r.source, &r.digest, &p); err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("read the role files of project %d: %w", project, err)
		}
		byPath[p] = r
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", fmt.Errorf("read the role files of project %d: %w", project, err)
	}
	skillsDir, err := taskSkillsDirTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	have, err := projectSkillsTx(tx, project)
	if err != nil {
		return nil, "", err
	}
	var writes []retroWrite
	seen := map[string]bool{}
	for _, t := range texts {
		switch {
		case seen[t.Path]:
			return nil, fmt.Sprintf("%s is carried twice", t.Path), nil
		case t.Error != "":
			return nil, fmt.Sprintf("%s: %s", t.Path, t.Error), nil
		case t.Removed:
			return nil, fmt.Sprintf("%s was removed, which only an import applies", t.Path), nil
		}
		seen[t.Path] = true
		if r, ok := byPath[t.Path]; ok {
			if t.Skill != nil {
				return nil, fmt.Sprintf("%s is the %s role file, not a skill", t.Path, r.role), nil
			}
			if err := ValidateRoleText(r.role, t.Text); err != nil {
				return nil, fmt.Sprintf("%s: %s", t.Path, strings.TrimPrefix(err.Error(), ErrInvalidSetting.Error()+": ")), nil
			}
			digest := instructionsDigest(t.Text)
			if r.source == SourceLocal || digest == r.digest {
				continue
			}
			writes = append(writes, retroWrite{role: r.role, path: t.Path, replaced: r.digest, key: configKeyInstructions + "." + r.role})
			continue
		}
		pattern := path.Join(skillsDir, retroSkillFile)
		if ok, err := path.Match(pattern, t.Path); err != nil || !ok {
			return nil, fmt.Sprintf("%s is no role file and does not match %s", t.Path, pattern), nil
		}
		name := path.Base(path.Dir(t.Path))
		if t.Skill == nil {
			return nil, fmt.Sprintf("%s carries no skill", t.Path), nil
		}
		s := *t.Skill
		s.Source, s.RetroCommit, s.ReplacedDigest = "", "", ""
		if s.Name != name {
			return nil, fmt.Sprintf("%s: the skill is named %q, not %q", t.Path, s.Name, name), nil
		}
		if err := validateSkill(&s); err != nil {
			return nil, fmt.Sprintf("%s: %s", t.Path, strings.TrimPrefix(err.Error(), ErrInvalidSetting.Error()+": ")), nil
		}
		old, had := have[name]
		if had && old.Digest == s.Digest && old.Description == s.Description && old.For == s.For && old.TreeDigest == s.TreeDigest {
			continue
		}
		replaced := ""
		if had {
			replaced = old.Digest
		}
		writes = append(writes, retroWrite{skill: &s, replaced: replaced, key: "skill." + name})
	}
	return writes, "", nil
}

// setWorkerSettingRetroTx writes a retro's worker text into the
// instructions setting (§5.9), so the settings view and the worker row
// name one text, and marks it the import's own: the next import meets it
// as an imported value, never as a local override in conflict with the
// file. An empty text removes the setting, as the empty-by-choice row
// stands for no instructions.
func setWorkerSettingRetroTx(tx *sql.Tx, project int64, text string, now time.Time) error {
	var rawSettings, rawProv string
	if err := tx.QueryRow("SELECT settings, settings_prov FROM projects WHERE id = ?", project).Scan(&rawSettings, &rawProv); err != nil {
		return fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	row := map[string]json.RawMessage{}
	if rawSettings != "" {
		if err := json.Unmarshal([]byte(rawSettings), &row); err != nil {
			return fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
	}
	prov, err := parseProv(rawProv)
	if err != nil {
		return fmt.Errorf("parse the provenance of project %d: %w", project, err)
	}
	if text == "" {
		delete(row, SettingInstructions)
		delete(prov.Imported, SettingInstructions)
	} else {
		raw, err := json.Marshal(text)
		if err != nil {
			return fmt.Errorf("encode the worker instructions of project %d: %w", project, err)
		}
		row[SettingInstructions] = raw
		prov.Imported[SettingInstructions] = raw
	}
	b, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("encode the settings of project %d: %w", project, err)
	}
	pb, err := prov.encode()
	if err != nil {
		return fmt.Errorf("encode the provenance of project %d: %w", project, err)
	}
	if _, err := tx.Exec("UPDATE projects SET settings = ?, settings_prov = ?, updated_at = ? WHERE id = ?", string(b), pb, fmtTime(now), project); err != nil {
		return fmt.Errorf("store the settings of project %d: %w", project, err)
	}
	return nil
}
