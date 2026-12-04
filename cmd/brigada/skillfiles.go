package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The role and skill files' header and frontmatter are read as the
// engine's shared readers read them (engine.StripRoleHeader and kin), so
// the runner reading a landed retro's commit sends the texts an import
// would (§14.4).

// headerRe matches a header at the start of its input, with its line end.
var headerRe = engine.FileHeaderRe

// maxHeaderBytes is the room a header may take on top of a text's bound.
const maxHeaderBytes = 512

// maxSkillFileBytes bounds a file the client reads under a skill directory
// before the engine's own bound applies.
const maxSkillFileBytes = 1 << 20

// textDigest is the SHA-256 the engine records for a text.
func textDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// stripRoleHeader drops a role file's first-line header.
func stripRoleHeader(text string) string { return engine.StripRoleHeader(text) }

// splitSkillFile splits a SKILL.md into its frontmatter lines and the
// text without the header after the closing delimiter.
func splitSkillFile(text string) ([]string, string, error) { return engine.SplitSkillFile(text) }

// resolveInRepo resolves rel under root through symlinks and requires the
// result to stay inside the repository. Refusals start with label.
func resolveInRepo(root, label, rel string) (realRoot, full string, err error) {
	realRoot, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", fmt.Errorf("%s: resolve the repository root: %w", label, err)
	}
	full, err = filepath.EvalSymlinks(filepath.Join(realRoot, filepath.FromSlash(rel)))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", label, err)
	}
	if inside, err := filepath.Rel(realRoot, full); err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%s resolves outside the repository", label)
	}
	return realRoot, full, nil
}

// readSkills parses every skill under skillsDir (§5.10): each immediate
// subdirectory holding a SKILL.md is one skill, whose frontmatter name
// must equal the directory's. A missing directory holds no skills. Every
// refusal names the file. The digest is over the SKILL.md without its
// header; the tree digest over every regular file below the directory, by
// sorted path.
func readSkills(root, skillsDir string) ([]engine.Skill, error) {
	label := "skills_dir " + skillsDir
	_, dir, err := resolveInRepo(root, label, skillsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", label)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	var out []engine.Skill
	for _, ent := range entries {
		rel := skillsDir + "/" + ent.Name()
		_, sdir, err := resolveInRepo(root, rel, rel)
		if err != nil {
			if ent.IsDir() || ent.Type()&fs.ModeSymlink != 0 {
				return nil, err
			}
			continue
		}
		if st, err := os.Stat(sdir); err != nil || !st.IsDir() {
			continue
		}
		file := rel + "/SKILL.md"
		if _, err := os.Lstat(filepath.Join(sdir, "SKILL.md")); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		s, err := readSkill(root, ent.Name(), file, sdir)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// readSkill parses one skill's SKILL.md and digests its directory.
func readSkill(root, dirName, file, sdir string) (engine.Skill, error) {
	_, full, err := resolveInRepo(root, file, file)
	if err != nil {
		return engine.Skill{}, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return engine.Skill{}, fmt.Errorf("%s: %w", file, err)
	}
	if !st.Mode().IsRegular() {
		return engine.Skill{}, fmt.Errorf("%s is not a regular file", file)
	}
	if st.Size() > maxSkillFileBytes {
		return engine.Skill{}, fmt.Errorf("%s is %d bytes, over the %d byte limit; shorten it (nothing is truncated)", file, st.Size(), engine.MaxSkillBytes)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return engine.Skill{}, fmt.Errorf("%s: %w", file, err)
	}
	s, err := engine.ParseSkillFile(dirName, string(b))
	if err != nil {
		return engine.Skill{}, fmt.Errorf("%s: %w", file, err)
	}
	tree, err := skillTreeDigest(sdir)
	if err != nil {
		return engine.Skill{}, fmt.Errorf("%s: %w", file, err)
	}
	s.TreeDigest = tree
	return s, nil
}

// skillTreeDigest hashes the regular files below dir: sorted slash paths,
// each with its content, SKILL.md without its header. Symlinks are not
// followed.
func skillTreeDigest(dir string) (string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return engine.SkillTreeDigest(files)
}

// effectiveSkillsDir is the skills directory the client reads: the one
// project.yaml names, or the default .brigada/skills when the file names
// none and that directory exists (§5.10) — `init --take-default` writes
// a skill there without the key. "" when neither is in play, so no
// skills are read or sent.
func effectiveSkillsDir(root string, cfg engine.ProjectConfig) string {
	if cfg.SkillsDir != "" {
		return cfg.SkillsDir
	}
	if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(engine.DefaultSkillsDir))); err == nil && st.IsDir() {
		return engine.DefaultSkillsDir
	}
	return ""
}

// currentFileDigests are the digests of the files cfg names as they are on
// disk now, for status to compare with what was imported. A file that
// cannot be read is left out: its state is unknown. Skills stays nil
// unless the skills directory was read, so a skill missing from it is
// known to be missing (§14.4).
func currentFileDigests(root string, cfg engine.ProjectConfig) api.FileDigests {
	d := api.FileDigests{Roles: map[string]string{}}
	for role, rel := range cfg.RoleFiles {
		if text, err := readRoleFile(root, role, rel); err == nil {
			d.Roles[role] = textDigest(text)
		}
	}
	if dir := effectiveSkillsDir(root, cfg); dir != "" {
		if skills, err := readSkills(root, dir); err == nil {
			d.Skills = map[string]engine.SkillFileDigest{}
			for _, s := range skills {
				d.Skills[s.Name] = engine.SkillFileDigest{Digest: s.Digest, Tree: s.TreeDigest}
			}
		}
	}
	return d
}
