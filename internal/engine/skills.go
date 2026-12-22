package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// Task skills (design §5.10) and the snapshot a task records of what its
// prompts carry (§5.9 'Versioning', §5.10 'Resolved once'). The project's
// skills are the last import of its skills directory, text the client
// read, never a path. A task copies the effective worker and reviewer
// texts and its ordered skills once, at creation, so a later change to a
// setting or a re-import never alters a created task.

// The bounds of §5.9 and §5.10, in bytes of UTF-8: one skill, and what a
// worker and a reviewer prompt may carry of instructions plus skills (one
// role text and two skills at their maxima for a worker, two role texts
// and two skills for a reviewer). Above a bound the import or the task is
// refused, never truncated.
const (
	MaxSkillBytes          = 4096
	MaxWorkerPromptBytes   = 16384
	MaxReviewerPromptBytes = 24576
)

// maxSkillDescriptionBytes and maxSkillTreeDigestBytes bound the import's
// smaller fields: a description is a line the foreman reads (the Agent
// Skills format caps it at 1024 characters), a tree digest a hash.
const (
	maxSkillDescriptionBytes = 1024
	maxSkillTreeDigestBytes  = 128
)

// The audiences a skill's 'for:' frontmatter names (§5.10): a worker
// skill is omitted from the reviewer's text, a reviewer skill from the
// worker prompt. Both is the default.
const (
	SkillForWorker   = "worker"
	SkillForReviewer = "reviewer"
	SkillForBoth     = "both"
)

// skillName is the Agent Skills name: lowercase letters, digits and
// hyphens, 64 at most.
var skillName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ErrTaskInstructions reports a task whose skills or prompt bounds the
// resolver refuses: an unknown or repeated skill, or instructions plus
// skills over a prompt's bound. The whole call that named the task is
// refused.
var ErrTaskInstructions = errors.New("task instructions refused")

// Skill is one of the project's imported skills.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// For is the frontmatter's 'for:' — worker, reviewer or both; empty
	// on an import means both.
	For        string `json:"for,omitempty"`
	Text       string `json:"text"`
	Digest     string `json:"digest,omitempty"`
	TreeDigest string `json:"tree_digest,omitempty"`
	// Source is where the stored text came from: imported, or retro for
	// a SKILL.md a landed retro stored (§14.4), with the landed commit
	// and the digest of the text it replaced ('' for a skill the retro
	// added). The store sets them; an import's skill carries none.
	Source         string `json:"source,omitempty"`
	RetroCommit    string `json:"retro_commit,omitempty"`
	ReplacedDigest string `json:"replaced_digest,omitempty"`
}

// validateSkill checks one skill of an import and fills its defaults: a
// skill name, a known audience, a text of valid UTF-8 with no NUL and at
// most MaxSkillBytes, and a digest that matches the text when the client
// sent one. The refusal names the skill, and for the bound the size and
// the limit.
func validateSkill(s *Skill) error {
	if !skillName.MatchString(s.Name) {
		return fmt.Errorf("%w: skill name %q must be lowercase letters, digits and hyphens, at most 64", ErrInvalidSetting, s.Name)
	}
	switch s.For {
	case "":
		s.For = SkillForBoth
	case SkillForWorker, SkillForReviewer, SkillForBoth:
	default:
		return fmt.Errorf("%w: skill %s: for %q must be worker, reviewer or both", ErrInvalidSetting, s.Name, s.For)
	}
	if len(s.Text) > MaxSkillBytes {
		return fmt.Errorf("%w: skill %s is %d bytes, over the %d byte limit; shorten it (nothing is truncated)",
			ErrInvalidSetting, s.Name, len(s.Text), MaxSkillBytes)
	}
	for field, v := range map[string]string{"text": s.Text, "description": s.Description, "tree digest": s.TreeDigest} {
		if !utf8.ValidString(v) {
			return fmt.Errorf("%w: skill %s: the %s is not valid UTF-8", ErrInvalidSetting, s.Name, field)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("%w: skill %s: the %s holds a NUL byte", ErrInvalidSetting, s.Name, field)
		}
	}
	if s.Text == "" {
		return fmt.Errorf("%w: skill %s has no text", ErrInvalidSetting, s.Name)
	}
	if len(s.Description) > maxSkillDescriptionBytes {
		return fmt.Errorf("%w: skill %s: the description is %d bytes, over the %d byte limit",
			ErrInvalidSetting, s.Name, len(s.Description), maxSkillDescriptionBytes)
	}
	if len(s.TreeDigest) > maxSkillTreeDigestBytes {
		return fmt.Errorf("%w: skill %s: the tree digest is %d bytes, over the %d byte limit",
			ErrInvalidSetting, s.Name, len(s.TreeDigest), maxSkillTreeDigestBytes)
	}
	digest := instructionsDigest(s.Text)
	if s.Digest != "" && !strings.EqualFold(s.Digest, digest) {
		return fmt.Errorf("%w: skill %s: digest %s does not match the text's %s", ErrInvalidSetting, s.Name, s.Digest, digest)
	}
	s.Digest = digest
	return nil
}

// ValidateSkill checks a skill the way an import does (validateSkill),
// leaving s as it is. A client calls it to refuse before it sends; the
// engine checks again.
func ValidateSkill(s Skill) error { return validateSkill(&s) }

// validateSkills returns the import's skills with their defaults filled,
// and their names in order.
func validateSkills(skills []Skill) ([]Skill, []string, error) {
	in := make([]Skill, len(skills))
	copy(in, skills)
	seen := map[string]bool{}
	names := make([]string, 0, len(in))
	for i := range in {
		if err := validateSkill(&in[i]); err != nil {
			return nil, nil, err
		}
		if seen[in[i].Name] {
			return nil, nil, fmt.Errorf("%w: skill %s is given twice", ErrInvalidSetting, in[i].Name)
		}
		seen[in[i].Name] = true
		names = append(names, in[i].Name)
	}
	return in, names, nil
}

// importSkillsTx is the import's skills step inside one transaction,
// with the skills already validated (validateSkills fills their
// defaults), so the whole-project import (ImportProject) shares the
// transaction the skills write rides and rolls back with it. It replaces
// the repo's project's skills with an import of its skills directory
// (§5.10): every SKILL.md as text, with its name, description, digest
// and tree digest, read and sent by the client; a skill absent from the
// import is gone after it. A refused skill — over the 4096 byte bound,
// not UTF-8, a NUL, a bad name, a name given twice — refuses the import
// whole before this step, truncates nothing and leaves the previous
// skills in effect. A re-import changes future resolutions only, never a
// created task. A skill whose stored text a landed retro wrote follows
// §14.4 (RetroPrecedence, with ancestors the client's answer on the
// retro's commit): unchanged, it keeps the retro
// text and source and takes the file's tree digest; behind, it keeps the
// stored row whole and is returned in behind; an edit applies and is
// returned in applied, naming the retro text it replaces. A skill a
// retro added (no replaced digest) that the import lacks is behind the
// retro when the working copy lacks its commit, and stays as stored;
// with the commit present its file was deleted or the retro reverted,
// and it goes as any skill missing from an import does.
func (e *Engine) importSkillsTx(tx *sql.Tx, repoURL, branch string, in []Skill, names []string, ancestors RetroAncestors) (applied []ConfigChange, behind []RetroBehindItem, err error) {
	now := e.cfg.Now()
	if _, err := e.sweepTx(tx, now); err != nil {
		return nil, nil, err
	}
	var project int64
	err = lookupProjectTx(tx, repoURL, "id", &project)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		project, err = createProjectTx(tx, repoURL, branch, "", "", now)
		if err != nil {
			return nil, nil, err
		}
	case err != nil:
		return nil, nil, fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	if err := activeProjectTx(tx, project); err != nil {
		return nil, nil, err
	}
	prev, err := projectSkillsTx(tx, project)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec("DELETE FROM skills WHERE project_id = ?", project); err != nil {
		return nil, nil, fmt.Errorf("replace the skills of project %d: %w", project, err)
	}
	for _, s := range in {
		row := s
		row.Source, row.RetroCommit, row.ReplacedDigest = SourceImported, "", ""
		if p, ok := prev[s.Name]; ok && p.Source == SourceRetro {
			switch RetroPrecedence(p.Digest, p.ReplacedDigest, s.Digest, ancestors.Has(p.RetroCommit)) {
			case RetroUnchanged:
				row = p
				row.TreeDigest = s.TreeDigest
			case RetroBehind:
				row = p
				behind = append(behind, RetroBehindItem{Key: "skill." + s.Name, Commit: p.RetroCommit})
			default:
				applied = append(applied, ConfigChange{Key: "skill." + s.Name, Old: retroReplacedLine(p.RetroCommit, p.Text), New: instructionsSummary(s.Text)})
			}
		}
		if _, err := tx.Exec(`INSERT INTO skills (project_id, name, description, for_role, text, digest, tree_digest, source, retro_commit, replaced_digest)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, project, row.Name, row.Description, row.For, row.Text, row.Digest, row.TreeDigest,
			row.Source, row.RetroCommit, row.ReplacedDigest); err != nil {
			return nil, nil, fmt.Errorf("import skill %s of project %d: %w", s.Name, project, err)
		}
	}
	inFile := make(map[string]bool, len(in))
	for _, s := range in {
		inFile[s.Name] = true
	}
	kept := make([]Skill, 0, len(prev))
	for _, p := range prev {
		kept = append(kept, p)
	}
	sortSkills(kept)
	for _, p := range kept {
		if inFile[p.Name] || p.Source != SourceRetro || p.ReplacedDigest != "" || ancestors.Has(p.RetroCommit) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO skills (project_id, name, description, for_role, text, digest, tree_digest, source, retro_commit, replaced_digest)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, project, p.Name, p.Description, p.For, p.Text, p.Digest, p.TreeDigest,
			p.Source, p.RetroCommit, p.ReplacedDigest); err != nil {
			return nil, nil, fmt.Errorf("keep skill %s of project %d: %w", p.Name, project, err)
		}
		behind = append(behind, RetroBehindItem{Key: "skill." + p.Name, Commit: p.RetroCommit})
	}
	reason := "skills: none (imported)"
	if len(names) > 0 {
		reason = fmt.Sprintf("skills: %s (imported)", strings.Join(names, ","))
	}
	if _, err = appendEventTx(tx, evProjectSettingSet, project, 0, 0, eventPayload{Reason: reason}, now); err != nil {
		return nil, nil, err
	}
	return applied, behind, nil
}

// Skills lists the repo's project's imported skills by name. A repo with
// no project has none.
func (e *Engine) Skills(ctx context.Context, repoURL string) ([]Skill, error) {
	if repoURL == "" {
		return nil, fmt.Errorf("%w: repo URL is required (product §5 rule 4: repos are addressed by URL)", ErrInvalidSetting)
	}
	var out []Skill
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var project int64
		err := lookupProjectTx(tx, repoURL, "id", &project)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
		}
		all, err := projectSkillsTx(tx, project)
		if err != nil {
			return err
		}
		for _, s := range all {
			out = append(out, s)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortSkills(out)
	return out, nil
}

// setSkillRetroTx stores one SKILL.md as a landed retro applies it
// (§14.4): validated as an import's skill, with the source retro, the
// landed commit and the digest of the text it replaced
// (skills.retro_commit, .replaced_digest; ” for a skill the retro
// added). The skill's other rows stand: a retro never touches a skill
// it did not change.
func setSkillRetroTx(tx *sql.Tx, project int64, s Skill, commit, replacedDigest string) error {
	if err := validateSkill(&s); err != nil {
		return err
	}
	if commit == "" {
		return fmt.Errorf("%w: skill %s of a retro needs its landed commit", ErrInvalidSetting, s.Name)
	}
	if _, err := tx.Exec(`INSERT INTO skills (project_id, name, description, for_role, text, digest, tree_digest, source, retro_commit, replaced_digest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, name) DO UPDATE SET
			description = excluded.description, for_role = excluded.for_role, text = excluded.text,
			digest = excluded.digest, tree_digest = excluded.tree_digest, source = excluded.source,
			retro_commit = excluded.retro_commit, replaced_digest = excluded.replaced_digest`,
		project, s.Name, s.Description, s.For, s.Text, s.Digest, s.TreeDigest, SourceRetro, commit, replacedDigest); err != nil {
		return fmt.Errorf("store the retro skill %s of project %d: %w", s.Name, project, err)
	}
	return nil
}

// projectSkillsTx reads a project's stored skills, keyed by name, each
// with its source: imported, or retro with its commit (§14.4).
func projectSkillsTx(tx *sql.Tx, project int64) (map[string]Skill, error) {
	rows, err := tx.Query(`SELECT name, description, for_role, text, digest, tree_digest, source, retro_commit, replaced_digest FROM skills WHERE project_id = ?`, project)
	if err != nil {
		return nil, fmt.Errorf("read the skills of project %d: %w", project, err)
	}
	defer rows.Close()
	out := map[string]Skill{}
	for rows.Next() {
		var s Skill
		if err := rows.Scan(&s.Name, &s.Description, &s.For, &s.Text, &s.Digest, &s.TreeDigest, &s.Source, &s.RetroCommit, &s.ReplacedDigest); err != nil {
			return nil, fmt.Errorf("read the skills of project %d: %w", project, err)
		}
		out[s.Name] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the skills of project %d: %w", project, err)
	}
	return out, nil
}

func sortSkills(s []Skill) {
	slices.SortFunc(s, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
}

// RoleSnapshot is a role text as a task recorded it: the project's
// rules and their provenance — source, settings version, digest and
// size — and, for a role on instructions_base: default, the base the
// rules follow with its defaults version and digest (§5.9 'Versioning').
type RoleSnapshot struct {
	Text    string `json:"text,omitempty"`
	Source  string `json:"source,omitempty"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Bytes   int    `json:"bytes"`
	// Base is the base the task resolved at creation; nil for a role on
	// none and for every task that predates the base.
	Base *RoleBase `json:"base,omitempty"`
}

// Effective is the role's effective text as the task recorded it: the
// recorded base followed by the rules, or the rules alone with no base.
func (rs RoleSnapshot) Effective() string {
	return EffectiveRoleText(rs.Base, rs.Text)
}

// baseMeta is the provenance a task records beside a base it copied
// (tasks.instructions_base_meta, tasks.reviewer_instructions_base_meta).
type baseMeta struct {
	Version string `json:"version"`
	Digest  string `json:"digest"`
	Bytes   int    `json:"bytes"`
}

// encodeBase is a recorded base's text and meta columns: both empty for
// none.
func encodeBase(b *RoleBase) (string, string, error) {
	if b == nil {
		return "", "", nil
	}
	m, err := json.Marshal(baseMeta{Version: b.Version, Digest: b.Digest, Bytes: b.Bytes})
	if err != nil {
		return "", "", err
	}
	return b.Text, string(m), nil
}

// parseBase reads a recorded base back; nil when the meta is empty.
func parseBase(text, raw string) (*RoleBase, error) {
	if raw == "" {
		return nil, nil
	}
	var m baseMeta
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return &RoleBase{Text: text, Version: m.Version, Digest: m.Digest, Bytes: m.Bytes}, nil
}

// roleTextMeta is the provenance a task records beside a role text it
// copied (tasks.instructions_meta, tasks.reviewer_instructions_meta).
type roleTextMeta struct {
	// Source is where the text came from: SourceDefault, SourceGenerated,
	// SourceLocal or SourceImported.
	Source string `json:"source"`
	// Version is the settings version the text was resolved from: the
	// defaults version for a generated text, the import hash for an
	// imported one; empty for a local override or the live default.
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest"`
	Bytes   int    `json:"bytes"`
}

// TaskSkill is one skill as a task recorded it, in the order given.
type TaskSkill struct {
	Name   string `json:"name"`
	For    string `json:"for"`
	Text   string `json:"text"`
	Digest string `json:"digest"`
	// Description is the skill's frontmatter line, recorded beside the
	// text so a plan review can judge the pick without the store.
	Description string `json:"description,omitempty"`
	TreeDigest  string `json:"tree_digest,omitempty"`
}

// TaskInstructions is the snapshot a task takes at creation of what its
// prompts carry: the worker and reviewer texts and the ordered skills.
type TaskInstructions struct {
	Worker   RoleSnapshot `json:"worker"`
	Reviewer RoleSnapshot `json:"reviewer"`
	Skills   []TaskSkill  `json:"skills,omitempty"`
	// SkillsDir is the project's effective skills_dir when the task was
	// resolved; the directory line of every prompt of the task names it.
	SkillsDir string `json:"skills_dir,omitempty"`
}

// WorkerBytes is what the worker prompt carries of instructions plus
// skills: the worker text and every skill not meant for the reviewer
// alone.
// A recorded base is not counted: the per-prompt bounds count the
// project's texts only, and the base rides on top of them (§5.9 'Bounds').
func (ti TaskInstructions) WorkerBytes() int {
	n := len(ti.Worker.Text)
	for _, s := range ti.Skills {
		if s.For != SkillForReviewer {
			n += len(s.Text)
		}
	}
	return n
}

// ReviewerBytes is what the reviewer prompt carries of instructions plus
// skills: the reviewer text, the worker text as the convention the
// author followed, and every skill not meant for the worker alone.
// The bases are not counted, as for WorkerBytes.
func (ti TaskInstructions) ReviewerBytes() int {
	n := len(ti.Reviewer.Text) + len(ti.Worker.Text)
	for _, s := range ti.Skills {
		if s.For != SkillForWorker {
			n += len(s.Text)
		}
	}
	return n
}

// snapshotOf records a role's effective text as a task's copy of it.
func snapshotOf(ri RoleInstruction) RoleSnapshot {
	return RoleSnapshot{Text: ri.Text, Source: ri.Source, Version: ri.Version,
		Digest: instructionsDigest(ri.Text), Bytes: len(ri.Text)}
}

// resolveTaskInstructionsTx resolves what a task's prompts will carry
// (§5.9 'Versioning', §5.10 'Resolved once'): the project's effective
// worker and reviewer texts with their provenance, and the named skills
// copied in the order given. A role with no row resolves to no text —
// the snapshot records the not-configured source and the prompt carries
// no instructions section (§5.9 'Three states, no hidden fallback') —
// and an empty-by-choice row to no text recorded as empty. An unknown
// skill or one named twice refuses the task whole; so does a worker
// prompt whose instructions plus skills pass MaxWorkerPromptBytes or a
// reviewer prompt passing MaxReviewerPromptBytes, a 'for:' skill
// counting only in the prompt it appears in. The refusal names the
// task, and for a bound the size and the limit; nothing is truncated.
func resolveTaskInstructionsTx(tx *sql.Tx, project int64, task string, skillNames []string) (TaskInstructions, error) {
	var out TaskInstructions
	dir, err := projectSkillsDirTx(tx, project)
	if err != nil {
		return TaskInstructions{}, err
	}
	out.SkillsDir = dir
	if len(skillNames) > 0 {
		have, err := projectSkillsTx(tx, project)
		if err != nil {
			return TaskInstructions{}, err
		}
		seen := map[string]bool{}
		for _, name := range skillNames {
			if seen[name] {
				return TaskInstructions{}, fmt.Errorf("%w: task %q names skill %q twice", ErrTaskInstructions, task, name)
			}
			seen[name] = true
			s, ok := have[name]
			if !ok {
				return TaskInstructions{}, fmt.Errorf("%w: task %q names skill %q, which the project has not imported; known skills: %s",
					ErrTaskInstructions, task, name, knownSkills(have))
			}
			out.Skills = append(out.Skills, TaskSkill{Name: s.Name, For: s.For, Text: s.Text, Digest: s.Digest, Description: s.Description, TreeDigest: s.TreeDigest})
		}
	}
	worker, err := roleInstructionTx(tx, project, "", RoleWorker)
	if err != nil {
		return TaskInstructions{}, err
	}
	reviewer, err := roleInstructionTx(tx, project, "", RoleReviewer)
	if err != nil {
		return TaskInstructions{}, err
	}
	out.Worker, out.Reviewer = snapshotOf(worker), snapshotOf(reviewer)
	// The base is resolved once, here, from the running binary (§5.9
	// 'Versioning'); the per-prompt bounds below count the project's
	// texts only, and the bases ride on top of them.
	if out.Worker.Base, err = roleBaseTx(tx, project, RoleWorker); err != nil {
		return TaskInstructions{}, err
	}
	if out.Reviewer.Base, err = roleBaseTx(tx, project, RoleReviewer); err != nil {
		return TaskInstructions{}, err
	}
	if n := out.WorkerBytes(); n > MaxWorkerPromptBytes {
		return TaskInstructions{}, fmt.Errorf("%w: task %q: the worker prompt's instructions and skills are %d bytes, over the %d byte limit; pick fewer or shorter skills (nothing is truncated)",
			ErrTaskInstructions, task, n, MaxWorkerPromptBytes)
	}
	if n := out.ReviewerBytes(); n > MaxReviewerPromptBytes {
		return TaskInstructions{}, fmt.Errorf("%w: task %q: the reviewer prompt's instructions and skills are %d bytes, over the %d byte limit; pick fewer or shorter skills (nothing is truncated)",
			ErrTaskInstructions, task, n, MaxReviewerPromptBytes)
	}
	return out, nil
}

// knownSkills names a project's skills for a refusal, "none" for none.
func knownSkills(have map[string]Skill) string {
	if len(have) == 0 {
		return "none"
	}
	all := make([]Skill, 0, len(have))
	for _, s := range have {
		all = append(all, s)
	}
	sortSkills(all)
	names := make([]string, len(all))
	for i, s := range all {
		names[i] = s.Name
	}
	return strings.Join(names, ", ")
}

// recordTaskInstructionsTx writes a resolved snapshot onto a task: the
// worker text into the task's instructions columns, which every job of
// the task reads, the reviewer text and the ordered skills beside it.
func recordTaskInstructionsTx(tx *sql.Tx, taskID int64, ti TaskInstructions, now time.Time) error {
	wm, err := json.Marshal(roleTextMeta{Source: ti.Worker.Source, Version: ti.Worker.Version, Digest: ti.Worker.Digest, Bytes: ti.Worker.Bytes})
	if err != nil {
		return fmt.Errorf("encode the worker instructions of task %d: %w", taskID, err)
	}
	rm, err := json.Marshal(roleTextMeta{Source: ti.Reviewer.Source, Version: ti.Reviewer.Version, Digest: ti.Reviewer.Digest, Bytes: ti.Reviewer.Bytes})
	if err != nil {
		return fmt.Errorf("encode the reviewer instructions of task %d: %w", taskID, err)
	}
	wBase, wBaseMeta, err := encodeBase(ti.Worker.Base)
	if err != nil {
		return fmt.Errorf("encode the worker base of task %d: %w", taskID, err)
	}
	rBase, rBaseMeta, err := encodeBase(ti.Reviewer.Base)
	if err != nil {
		return fmt.Errorf("encode the reviewer base of task %d: %w", taskID, err)
	}
	skills := ""
	if len(ti.Skills) > 0 {
		b, err := json.Marshal(ti.Skills)
		if err != nil {
			return fmt.Errorf("encode the skills of task %d: %w", taskID, err)
		}
		skills = string(b)
	}
	if _, err := tx.Exec(`UPDATE tasks SET instructions = ?, instructions_meta = ?, reviewer_instructions = ?,
		reviewer_instructions_meta = ?, instructions_base = ?, instructions_base_meta = ?,
		reviewer_instructions_base = ?, reviewer_instructions_base_meta = ?, skills = ?, skills_dir = ?, updated_at = ? WHERE id = ?`,
		ti.Worker.Text, string(wm), ti.Reviewer.Text, string(rm), wBase, wBaseMeta, rBase, rBaseMeta,
		skills, ti.SkillsDir, fmtTime(now), taskID); err != nil {
		return fmt.Errorf("record the instructions of task %d: %w", taskID, err)
	}
	return nil
}

// promptMeta is what a job records beside its composed prompt (§5.9
// 'Versioning'): the template's version and the digests of the
// instruction and skill texts the prompt carried, so a recorded prompt
// is reproducible from the recorded snapshot.
type promptMeta struct {
	// Template is the version of the template the prompt was composed
	// from: the worker's, the review's, the re-review's, the plan
	// review's or the foreman turn's.
	Template int `json:"template"`
	// Instructions is the digest of the instruction text the prompt
	// carried — the worker snapshot for the author's jobs, the
	// convention the author followed for a review, the foreman text a
	// plan review or a turn carries.
	Instructions string `json:"instructions,omitempty"`
	// Reviewer is the digest of the reviewer's own role text, on the
	// prompts that carry one.
	Reviewer string `json:"reviewer,omitempty"`
	// Skills holds the digests of the skills the prompt carried, in
	// the order it carried them.
	Skills []string `json:"skills,omitempty"`
	// InstructionsBase and ReviewerBase are the digests of the bases
	// (§5.9 'Two layers') the prompt carried before the texts above, and
	// BaseVersion the defaults version they came from; empty for a role
	// on base: none. A retro's prompts carry no role text, and their
	// BaseVersion names the version of the base references (§14.2).
	InstructionsBase string `json:"instructions_base,omitempty"`
	ReviewerBase     string `json:"reviewer_base,omitempty"`
	BaseVersion      string `json:"base_version,omitempty"`
}

// withBases records the bases a prompt carried (§5.9 'Versioning'): the
// base of the role whose digest is Instructions, and the reviewer's.
func (m promptMeta) withBases(instructions, reviewer *RoleBase) promptMeta {
	if instructions != nil && instructions.Text != "" {
		m.InstructionsBase, m.BaseVersion = instructions.Digest, instructions.Version
	}
	if reviewer != nil && reviewer.Text != "" {
		m.ReviewerBase, m.BaseVersion = reviewer.Digest, reviewer.Version
	}
	return m
}

// baseText is a resolved base's text, "" for a role on none.
func baseText(b *RoleBase) string {
	if b == nil {
		return ""
	}
	return b.Text
}

// marshalPromptMeta encodes a prompt's meta for the job's column; "" is
// never a value, an empty meta still names its template.
func marshalPromptMeta(m promptMeta) string {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Sprintf(`{"template":%d}`, m.Template)
	}
	return string(b)
}

// workerPromptMeta is the meta of a prompt composed from the snapshot by
// workerGuidance: the worker template's version, the worker text's
// digest and the worker-audience skills' digests in order.
func workerPromptMeta(ti TaskInstructions) promptMeta {
	m := promptMeta{Template: prompt.WorkerTemplateVersion, Instructions: ti.Worker.Digest}.withBases(ti.Worker.Base, nil)
	for _, s := range ti.Skills {
		if s.For != SkillForReviewer {
			m.Skills = append(m.Skills, s.Digest)
		}
	}
	return m
}

// reviewerPromptMeta is the meta of a prompt composed from the snapshot
// by reviewerGuidance: the review template's version, the digests of
// both role texts and the reviewer-audience skills' digests in order.
func reviewerPromptMeta(ti TaskInstructions) promptMeta {
	m := promptMeta{Template: prompt.ReviewTemplateVersion, Instructions: ti.Worker.Digest, Reviewer: ti.Reviewer.Digest}.withBases(ti.Worker.Base, ti.Reviewer.Base)
	for _, s := range ti.Skills {
		if s.For != SkillForWorker {
			m.Skills = append(m.Skills, s.Digest)
		}
	}
	return m
}

// workerGuidance turns a recorded snapshot into the options a worker
// prompt takes (§5.10): the worker's recorded base and text (§5.9) and
// the skills not for the reviewer alone, in the order recorded.
func workerGuidance(ti TaskInstructions) []prompt.Option {
	return []prompt.Option{prompt.WithWorkerDefault(baseText(ti.Worker.Base)), prompt.WithInstructions(ti.Worker.Text),
		prompt.WithSkills(workerPromptSkills(ti))}
}

// reviewerGuidance turns a recorded snapshot into the options a review
// prompt takes (§5.10): the reviewer's own text, the worker text as the
// convention the author followed, and the skills not for the worker
// alone.
func reviewerGuidance(ti TaskInstructions) []prompt.Option {
	return []prompt.Option{prompt.WithWorkerDefault(baseText(ti.Worker.Base)), prompt.WithInstructions(ti.Worker.Text),
		prompt.WithReviewerDefault(baseText(ti.Reviewer.Base)), prompt.WithReviewerInstructions(ti.Reviewer.Text),
		prompt.WithSkills(reviewerPromptSkills(ti))}
}

// workerPromptSkills preserves the audience for prompt filtering.
func workerPromptSkills(ti TaskInstructions) []prompt.Skill {
	var out []prompt.Skill
	for _, s := range ti.Skills {
		out = append(out, prompt.Skill{Name: s.Name, For: s.For, Text: s.Text})
	}
	return out
}

// reviewerPromptSkills also carries worker-only names for the omission note.
func reviewerPromptSkills(ti TaskInstructions) []prompt.Skill {
	return workerPromptSkills(ti)
}

// taskSkillsDirTx reads the skills_dir a task recorded at creation. A
// task with none recorded gets the default, never the project's current
// setting: migration 0070 wrote every older task's value.
func taskSkillsDirTx(tx *sql.Tx, taskID int64) (string, error) {
	var dir string
	if err := tx.QueryRow(`SELECT skills_dir FROM tasks WHERE id = ?`, taskID).Scan(&dir); err != nil {
		return "", fmt.Errorf("read the skills_dir of task %d: %w", taskID, err)
	}
	if dir == "" {
		return DefaultSkillsDir, nil
	}
	return dir, nil
}

// projectSkillsDirTx reads a project's effective skills_dir: the setting,
// or the default when unset. Only task creation and re-resolution call
// it; prompts read the task's recorded value.
func projectSkillsDirTx(tx *sql.Tx, project int64) (string, error) {
	var raw string
	if err := tx.QueryRow(`SELECT settings FROM projects WHERE id = ?`, project).Scan(&raw); err != nil {
		return "", err
	}
	var settings map[string]json.RawMessage
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &settings); err != nil {
			return "", err
		}
	}
	if dir, ok := rawString(settings[configKeySkillsDir]); ok && dir != "" {
		return dir, nil
	}
	return DefaultSkillsDir, nil
}

// taskWorkerGuidanceTx reads the snapshot a task recorded as a worker
// prompt takes it, with the meta the job records beside the prompt:
// every job of the task's author — its first work, a fix round, an
// answer, a restart — composes from this, whatever the project's
// settings say now.
func taskWorkerGuidanceTx(tx *sql.Tx, taskID int64) ([]prompt.Option, string, error) {
	ti, err := taskSnapshotTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	dir, err := taskSkillsDirTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	// The task's pending note (§6.2) rides every worker prompt composed
	// for it, the next job's included, after the notes already given to
	// its earlier jobs, so a fix round or an automatic restart repeats them.
	note, err := taskNoteTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	given, err := givenNotesTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	// The lines the task requires in its commit message (§6.1).
	var rawLines string
	if err := tx.QueryRow(`SELECT commit_lines FROM tasks WHERE id = ?`, taskID).Scan(&rawLines); err != nil {
		return nil, "", fmt.Errorf("read the commit_lines of task %d: %w", taskID, err)
	}
	lines := prompt.WithCommitLines(parseCommitLines(rawLines))
	// A retro's prompts carry its evidence and no role text or skill
	// (§14.2); the notes ride them as any worker prompt's.
	if retro, baseVersion, ok, err := retroGuidanceTx(tx, taskID); err != nil {
		return nil, "", err
	} else if ok {
		return append(retro, prompt.WithGivenNotes(given), prompt.WithTaskNote(note), lines), marshalPromptMeta(promptMeta{Template: prompt.RetroWorkerTemplateVersion, BaseVersion: baseVersion}), nil
	}
	return append(workerGuidance(ti), prompt.WithSkillsDir(dir), prompt.WithGivenNotes(given), prompt.WithTaskNote(note), lines), marshalPromptMeta(workerPromptMeta(ti)), nil
}

// taskReviewerGuidanceTx reads the snapshot a task recorded as a review
// prompt takes it, with the meta the job records beside the prompt: the
// reviewer's own text beside the convention the author followed, the
// reviewer's skills, and the notes the work under review was given (§6.2),
// so the reviewer judges corrected work against the corrected spec.
func taskReviewerGuidanceTx(tx *sql.Tx, taskID int64) ([]prompt.Option, string, error) {
	ti, err := taskSnapshotTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	dir, err := taskSkillsDirTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	if retro, baseVersion, ok, err := retroGuidanceTx(tx, taskID); err != nil {
		return nil, "", err
	} else if ok {
		// The review judges the outside findings of the result behind
		// the head under review (§14.2).
		outside, _, err := retroReviewOutsideTx(tx, taskID)
		if err != nil {
			return nil, "", err
		}
		return append(retro, outside), marshalPromptMeta(promptMeta{Template: prompt.RetroReviewTemplateVersion, BaseVersion: baseVersion}), nil
	}
	// The given notes (§6.2) ride the review so the reviewer reads the
	// corrections the work was given; a still-pending note does not, the
	// work under review having been done without it.
	given, err := givenNotesTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	return append(reviewerGuidance(ti), prompt.WithSkillsDir(dir), prompt.WithGivenNotes(given)), marshalPromptMeta(reviewerPromptMeta(ti)), nil
}

// reresolveTaskInstructionsTx re-resolves what a task that has not
// started carries (§5.9 'Versioning', §5.10): the current role texts,
// with the skills the caller names — nil keeps the names the task
// recorded, any list, empty included, replaces them — and the fresh
// resolution recorded over the old one.
func reresolveTaskInstructionsTx(tx *sql.Tx, project, taskID int64, task string, skills []string, now time.Time) error {
	names := skills
	if names == nil {
		snap, err := taskSnapshotTx(tx, taskID)
		if err != nil {
			return err
		}
		names = make([]string, len(snap.Skills))
		for i, s := range snap.Skills {
			names[i] = s.Name
		}
	}
	ti, err := resolveTaskInstructionsTx(tx, project, task, names)
	if err != nil {
		return err
	}
	return recordTaskInstructionsTx(tx, taskID, ti, now)
}

// taskStartedTx reports whether a task has queued or run any job: only
// a task with none may have its snapshot re-resolved by an amendment.
func taskStartedTx(tx *sql.Tx, taskID int64) (bool, error) {
	var started bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs WHERE task_id = ?)`, taskID).Scan(&started); err != nil {
		return false, fmt.Errorf("read the jobs of task %d: %w", taskID, err)
	}
	return started, nil
}

// taskSnapshotTx reads the snapshot a task recorded. A task recorded
// before the skills arrived carries its worker text with the older
// provenance, whose settings version is the import hash, an explicitly
// empty reviewer text and no skills.
func taskSnapshotTx(tx *sql.Tx, taskID int64) (TaskInstructions, error) {
	var wText, wMeta, rText, rMeta, wBase, wBaseMeta, rBase, rBaseMeta, skills string
	if err := tx.QueryRow(`SELECT instructions, instructions_meta, reviewer_instructions, reviewer_instructions_meta,
		instructions_base, instructions_base_meta, reviewer_instructions_base, reviewer_instructions_base_meta, skills
		FROM tasks WHERE id = ?`, taskID).Scan(&wText, &wMeta, &rText, &rMeta, &wBase, &wBaseMeta, &rBase, &rBaseMeta, &skills); err != nil {
		return TaskInstructions{}, fmt.Errorf("read the instructions of task %d: %w", taskID, err)
	}
	var out TaskInstructions
	var err error
	if out.Worker, err = parseRoleSnapshot(wText, wMeta); err != nil {
		return TaskInstructions{}, fmt.Errorf("parse the worker instructions of task %d: %w", taskID, err)
	}
	if out.Reviewer, err = parseRoleSnapshot(rText, rMeta); err != nil {
		return TaskInstructions{}, fmt.Errorf("parse the reviewer instructions of task %d: %w", taskID, err)
	}
	if out.Worker.Base, err = parseBase(wBase, wBaseMeta); err != nil {
		return TaskInstructions{}, fmt.Errorf("parse the worker base of task %d: %w", taskID, err)
	}
	if out.Reviewer.Base, err = parseBase(rBase, rBaseMeta); err != nil {
		return TaskInstructions{}, fmt.Errorf("parse the reviewer base of task %d: %w", taskID, err)
	}
	if skills != "" {
		if err := json.Unmarshal([]byte(skills), &out.Skills); err != nil {
			return TaskInstructions{}, fmt.Errorf("parse the skills of task %d: %w", taskID, err)
		}
	}
	return out, nil
}

// parseRoleSnapshot reads a recorded text and its provenance, either
// shape: the role meta's version, or the older instructions meta's hash.
func parseRoleSnapshot(text, raw string) (RoleSnapshot, error) {
	rs := RoleSnapshot{Text: text, Bytes: len(text)}
	if raw == "" {
		return rs, nil
	}
	var m struct {
		roleTextMeta
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return RoleSnapshot{}, err
	}
	rs.Source, rs.Version, rs.Digest = m.Source, m.Version, m.Digest
	if rs.Version == "" {
		rs.Version = m.Hash
	}
	return rs, nil
}
