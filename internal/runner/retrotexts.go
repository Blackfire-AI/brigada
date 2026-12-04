package runner

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A landed retro member's completion carries the texts its squashed commit
// changed (§12.3, §14.4): the runner reads them from that commit, never
// from a working copy, and the engine applies them once the commit is
// published. A role file's text is the file without its header; a
// SKILL.md is the skill as an import sends it, its tree digest over the
// skill's directory at the commit.

// memberRetroTexts is retroTexts for a batch member: nil for a member that
// is no retro.
func (r *jobRun) memberRetroTexts(ctx context.Context, dir, commit string, m engine.LandMember) ([]engine.RetroText, error) {
	if len(m.RetroFiles) == 0 {
		return nil, nil
	}
	return r.retroTexts(ctx, dir, commit, m.RetroFiles)
}

// retroTexts reads a squashed commit's texts against its parent: see
// retroTextsOver.
func (r *jobRun) retroTexts(ctx context.Context, dir, commit string, listed []string) ([]engine.RetroText, error) {
	return r.retroTextsOver(ctx, dir, commit+"^.."+commit, commit, listed)
}

// retroTextsOver reads, from commit, every listed file the span of
// revisions (a git diff range) changed: a role file — one listed by name — as its text, a
// file matching the skills pattern as a skill, a deleted one as removed,
// and one the import's reading refuses with the refusal. A path outside
// the listed files is the path check's, never read here.
func (r *jobRun) retroTextsOver(ctx context.Context, dir, span, commit string, listed []string) ([]engine.RetroText, error) {
	out, err := r.landText(ctx, dir, "diff", "--name-status", "--no-renames", "-z", span)
	if err != nil {
		return nil, fmt.Errorf("list the retro texts of %s: %v", commit, err)
	}
	fields := strings.Split(out, "\x00")
	var texts []engine.RetroText
	for i := 0; i+1 < len(fields); i += 2 {
		status, p := strings.TrimSpace(fields[i]), fields[i+1]
		if status == "" || p == "" || len(outsideListed([]string{p}, listed)) > 0 {
			continue
		}
		t := engine.RetroText{Path: p}
		if strings.HasPrefix(status, "D") {
			t.Removed = true
			texts = append(texts, t)
			continue
		}
		raw, err := r.landText(ctx, dir, "cat-file", "blob", commit+":"+p)
		if err != nil {
			return nil, fmt.Errorf("read %s at %s: %v", p, commit, err)
		}
		if isNamed(p, listed) {
			t.Text = engine.StripRoleHeader(raw)
			texts = append(texts, t)
			continue
		}
		skillDir := path.Dir(p)
		s, err := engine.ParseSkillFile(path.Base(skillDir), raw)
		if err != nil {
			t.Error = err.Error()
			texts = append(texts, t)
			continue
		}
		if s.TreeDigest, err = r.skillTreeAt(ctx, dir, commit, skillDir); err != nil {
			return nil, err
		}
		t.Skill = &s
		texts = append(texts, t)
	}
	return texts, nil
}

// isNamed reports whether p is listed by name, as a role file is, rather
// than by the skills pattern.
func isNamed(p string, listed []string) bool {
	for _, l := range listed {
		if l == p {
			return true
		}
	}
	return false
}

// skillTreeAt is the tree digest of a skill's directory at commit, over its
// regular files as an import digests them from a working copy: a symlink
// or a submodule is no regular file.
func (r *jobRun) skillTreeAt(ctx context.Context, dir, commit, skillDir string) (string, error) {
	out, err := r.landText(ctx, dir, "ls-tree", "-r", "-z", commit, "--", skillDir+"/")
	if err != nil {
		return "", fmt.Errorf("list %s at %s: %v", skillDir, commit, err)
	}
	files := map[string]string{}
	for _, entry := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		parts := strings.Fields(meta)
		if len(parts) != 3 || parts[1] != "blob" || (parts[0] != "100644" && parts[0] != "100755") {
			continue
		}
		raw, err := r.landText(ctx, dir, "cat-file", "blob", parts[2])
		if err != nil {
			return "", fmt.Errorf("read %s at %s: %v", p, commit, err)
		}
		files[strings.TrimPrefix(p, skillDir+"/")] = raw
	}
	return engine.SkillTreeDigest(files)
}
