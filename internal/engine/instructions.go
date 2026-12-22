package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/defaults"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// Project instructions (design §5.9): the project's one instruction text
// is a setting (SettingInstructions); a task copies the effective text at
// creation, with its provenance, so a later change to the setting never
// alters a recorded task and a recorded prompt is reproducible.

// instructionsMeta is the provenance a task records beside its copy of the
// text (tasks.instructions_meta).
type instructionsMeta struct {
	// Source is where the text came from: SourceLocal or SourceImported.
	Source string `json:"source"`
	// Hash is the hash of the imported project.yaml (plus text) the value
	// came from; it is the settings version of an imported value.
	Hash   string `json:"hash,omitempty"`
	Digest string `json:"digest"`
	Bytes  int    `json:"bytes"`
}

// projectInstructionsTx reads a project's effective instruction text and
// its provenance; "" with a zero meta when the project has none.
func projectInstructionsTx(tx *sql.Tx, project int64) (string, instructionsMeta, error) {
	var raw, rawProv string
	if err := tx.QueryRow("SELECT settings, settings_prov FROM projects WHERE id = ?", project).Scan(&raw, &rawProv); err != nil {
		return "", instructionsMeta{}, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	if raw == "" {
		return "", instructionsMeta{}, nil
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return "", instructionsMeta{}, fmt.Errorf("parse the settings of project %d: %w", project, err)
	}
	cur, ok := row[SettingInstructions]
	if !ok {
		return "", instructionsMeta{}, nil
	}
	text, ok := rawString(cur)
	if !ok || text == "" {
		return "", instructionsMeta{}, nil
	}
	prov, err := parseProv(rawProv)
	if err != nil {
		return "", instructionsMeta{}, fmt.Errorf("parse the provenance of project %d: %w", project, err)
	}
	meta := instructionsMeta{Source: SourceLocal, Digest: instructionsDigest(text), Bytes: len(text)}
	if prov.isImported(SettingInstructions, cur) {
		meta.Source, meta.Hash = SourceImported, prov.Hash
	}
	return text, meta, nil
}

// StatusInstructions is how a project's instructions show in status
// (§5.9): the source, version, size and digest, and the full text only
// when the caller asked for it.
type StatusInstructions struct {
	ProjectID int64  `json:"project_id"`
	RepoURL   string `json:"repo_url"`
	Source    string `json:"source"`
	// Version is the hash of the import the text came from; empty for a
	// local override.
	Version string `json:"version,omitempty"`
	Bytes   int    `json:"bytes"`
	Digest  string `json:"digest"`
	Text    string `json:"text,omitempty"`
}

// statusInstructionsTx lists the projects in scope that have instructions.
func statusInstructionsTx(tx *sql.Tx, project int64, withText bool) ([]StatusInstructions, error) {
	query := "SELECT id, repo_url FROM projects WHERE archived_at IS NULL"
	var args []any
	if project != 0 {
		query += " AND id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(query+" ORDER BY id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the projects for the instructions: %w", err)
	}
	type proj struct {
		id   int64
		repo string
	}
	var projs []proj
	for rows.Next() {
		var p proj
		if err := rows.Scan(&p.id, &p.repo); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the projects for the instructions: %w", err)
		}
		projs = append(projs, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list the projects for the instructions: %w", err)
	}
	rows.Close()
	var out []StatusInstructions
	for _, p := range projs {
		text, meta, err := projectInstructionsTx(tx, p.id)
		if err != nil {
			return nil, err
		}
		if text == "" {
			continue
		}
		si := StatusInstructions{ProjectID: p.id, RepoURL: RedactRepoURL(p.repo), Source: meta.Source, Version: meta.Hash, Bytes: meta.Bytes, Digest: meta.Digest}
		if withText {
			si.Text = text
		}
		out = append(out, si)
	}
	return out, nil
}

// StatusRoleInstructions describes one effective role text. A nil comparison
// means its baseline or the client's current file digest is unknown.
type StatusRoleInstructions struct {
	ProjectID     int64  `json:"project_id"`
	RepoURL       string `json:"repo_url"`
	Role          string `json:"role"`
	State         string `json:"state"`
	Source        string `json:"source,omitempty"`
	Bytes         int    `json:"bytes"`
	Digest        string `json:"digest,omitempty"`
	GeneratedFrom string `json:"generated_from,omitempty"`
	// Convert: the role is on base none and `brigada instructions convert
	// <role>` applies (§5.9 'Upgrade to the base layer'). Two triggers: the
	// row is a generated one, or its text came from a brigada header that
	// names a shipped default: the header an import recorded on the row
	// (role_instructions.header_version) with archived text in this binary,
	// or one the stored text still carries (RoleConvertible).
	Convert bool `json:"convert,omitempty"`
	// RetroCommit is the landed commit of the retro that stored the
	// text, set when Source is retro (§14.4, §14.5), and ReplacedDigest
	// the digest of the text it replaced.
	RetroCommit    string `json:"retro_commit,omitempty"`
	ReplacedDigest string `json:"replaced_digest,omitempty"`
	Edited         *bool  `json:"edited"`
	// ChangedSinceImport compares the client's current file digest with
	// the stored text's; BehindRetro stands in for it on a file still
	// holding the text a retro replaced, in a working copy without the
	// retro's commit (§14.4).
	ChangedSinceImport *bool  `json:"changed_since_import"`
	BehindRetro        bool   `json:"behind_retro,omitempty"`
	Text               string `json:"text,omitempty"`
	// Base is the role's base setting, default or none (§5.9 'Visible');
	// on default BaseVersion, BaseDigest and BaseBytes name the shipped
	// text in this binary's defaults it composes. Bytes is the rules'
	// size. BaseText and RulesText are the two layers, set only when the
	// text was asked for: `brigada instructions show` prints them.
	Base        string `json:"base"`
	BaseVersion string `json:"base_version,omitempty"`
	BaseDigest  string `json:"base_digest,omitempty"`
	BaseBytes   int    `json:"base_bytes,omitempty"`
	BaseText    string `json:"base_text,omitempty"`
	RulesText   string `json:"rules_text,omitempty"`
	// RetroGuidanceMissing marks a configured foreman text on base: none
	// with no retro-offer guidance: a text kept from before retro offers
	// existed. It is set only while the project's retro_min_tasks is above
	// 0; on base: default the base carries the guidance (§14.5).
	RetroGuidanceMissing bool `json:"retro_guidance_missing,omitempty"`
}

type StatusSkill struct {
	ProjectID   int64  `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Digest      string `json:"digest"`
	TimesUsed   int    `json:"times_used"`
	TreeDigest  string `json:"tree_digest,omitempty"`
	// Source is imported, or retro for a text a landed retro stored,
	// with RetroCommit its landed commit and ReplacedDigest the digest of
	// the text it replaced, '' for a skill it added (§14.4, §14.5).
	Source         string `json:"source,omitempty"`
	RetroCommit    string `json:"retro_commit,omitempty"`
	ReplacedDigest string `json:"replaced_digest,omitempty"`
	// ChangedSinceImport compares the client's current file and tree
	// digests with the imported ones; nil when the client sent none.
	// BehindRetro stands in for it as for a role (§14.4).
	ChangedSinceImport *bool `json:"changed_since_import"`
	BehindRetro        bool  `json:"behind_retro,omitempty"`
}

func statusGuidanceTx(tx *sql.Tx, project int64, withText bool) ([]StatusRoleInstructions, []StatusSkill, error) {
	q := "SELECT id, repo_url FROM projects WHERE archived_at IS NULL"
	var args []any
	if project != 0 {
		q += " AND id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(q+" ORDER BY id", args...)
	if err != nil {
		return nil, nil, err
	}
	type proj struct {
		id   int64
		repo string
	}
	var projects []proj
	for rows.Next() {
		var p proj
		if err = rows.Scan(&p.id, &p.repo); err != nil {
			rows.Close()
			return nil, nil, err
		}
		projects = append(projects, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	var roles []StatusRoleInstructions
	var skills []StatusSkill
	for _, p := range projects {
		retroMin, err := retroMinTasksTx(tx, p.id)
		if err != nil {
			return nil, nil, err
		}
		for _, role := range RoleKeys {
			ri, err := roleInstructionTx(tx, p.id, p.repo, role)
			if err != nil {
				return nil, nil, err
			}
			s := StatusRoleInstructions{ProjectID: p.id, RepoURL: RedactRepoURL(p.repo), Role: role, State: ri.State, Base: InstructionsBaseNone}
			base, err := roleBaseTx(tx, p.id, role)
			if err != nil {
				return nil, nil, err
			}
			if base != nil {
				s.Base, s.BaseVersion, s.BaseDigest, s.BaseBytes = InstructionsBaseDefault, base.Version, base.Digest, base.Bytes
			}
			// A role that is not configured runs nothing (§5.9 'Three
			// states, no hidden fallback'): its state is all it shows,
			// with no size or digest of empty text, no provenance and no
			// edited flag. The row's Source stays default for the readers
			// of the text.
			if ri.State != RoleStateNotConfigured {
				s.Source, s.Bytes, s.Digest = ri.Source, ri.Bytes, ri.Digest
				s.RetroCommit, s.ReplacedDigest = ri.RetroCommit, ri.ReplacedDigest
				// On base: default the base carries the retro-offer
				// guidance, and the rules hold only what the project adds
				// (§14.5), so only a text on none can lack it.
				s.RetroGuidanceMissing = role == RoleForeman && base == nil && retroMin > 0 && !strings.Contains(ri.Text, "retro_offered")
			}
			// A generated row is convertible by its recorded version, not
			// its text. An imported text is stored without its header
			// (§5.9): the import records the header's version on the row,
			// and the text itself may still carry one (RoleConvertible).
			if s.Base == InstructionsBaseNone && ri.State != RoleStateNotConfigured {
				s.Convert = ri.Source == SourceGenerated || RoleConvertible(role, ri.Text)
				if !s.Convert {
					hv, err := roleHeaderVersionTx(tx, p.id, role)
					if err != nil {
						return nil, nil, err
					}
					if hv != "" {
						_, aerr := defaults.ArchiveRoleText(hv, role)
						s.Convert = aerr == nil
					}
				}
			}
			if ri.Source == SourceGenerated {
				// A seeded row names the defaults version it was recorded
				// with, never the version this binary ships.
				s.GeneratedFrom = ri.Version
				baseline, err := defaults.ArchiveRoleText(ri.Version, role)
				if err == nil {
					edited := instructionsDigest(ri.Text) != instructionsDigest(baseline)
					s.Edited = &edited
				}
			}
			if withText {
				s.BaseText, s.RulesText = baseText(base), ri.Text
				s.Text = prompt.RoleInstructionsSection(role, baseText(base), ri.Text)
			}
			roles = append(roles, s)
		}
		// Each skill's use count comes from one grouped pass over the
		// project's tasks: every task's skills are parsed once, not once
		// per skill, and a task naming a skill twice counts once.
		sr, err := tx.Query(`SELECT s.name, s.description, s.digest, s.tree_digest, s.source, s.retro_commit, s.replaced_digest,
   COALESCE(u.n, 0)
   FROM skills s LEFT JOIN (
    SELECT json_extract(j.value, '$.name') AS name, count(DISTINCT t.id) AS n
    FROM tasks t JOIN plans p ON p.id = t.plan_id, json_each(t.skills) j
    WHERE p.project_id = ? AND t.skills != '' GROUP BY 1) u ON u.name = s.name
   WHERE s.project_id = ? ORDER BY s.name`, p.id, p.id)
		if err != nil {
			return nil, nil, err
		}
		for sr.Next() {
			s := StatusSkill{ProjectID: p.id}
			if err := sr.Scan(&s.Name, &s.Description, &s.Digest, &s.TreeDigest, &s.Source, &s.RetroCommit, &s.ReplacedDigest, &s.TimesUsed); err != nil {
				sr.Close()
				return nil, nil, err
			}
			skills = append(skills, s)
		}
		err = sr.Err()
		sr.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	return roles, skills, nil
}
