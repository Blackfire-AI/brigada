package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Skill and role files (§5.9, §5.10) may carry a version header written by
// brigada: an HTML comment, `<!-- brigada: version=… digest=… -->`. A role
// file holds it as its first line; a SKILL.md keeps its frontmatter first
// and holds it right after the closing `---`. The header is no part of the
// text: every digest, and the text the engine stores, is over the whole
// file except the header, so an edit to any other byte shows. The client
// reads a working copy's files with these at an import, and the runner a
// landed retro's commit with the same (§14.4), so both send one text.

// FileHeaderRe matches a header at the start of its input, with its line
// end.
var FileHeaderRe = regexp.MustCompile(`^<!--[ \t]*brigada:[^\n]*?-->[ \t]*(\r?\n)?`)

// StripRoleHeader drops a role file's first-line header.
func StripRoleHeader(text string) string {
	return FileHeaderRe.ReplaceAllString(text, "")
}

// SplitSkillFile splits a SKILL.md into its frontmatter lines and the
// text without the header after the closing delimiter. The frontmatter
// stays part of the text.
func SplitSkillFile(text string) (front []string, stripped string, err error) {
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		if rest, ok = strings.CutPrefix(text, "---\r\n"); !ok {
			return nil, "", errors.New("must start with a `---` frontmatter line")
		}
	}
	off := len(text) - len(rest)
	for len(rest) > 0 {
		line, tail, _ := strings.Cut(rest, "\n")
		consumed := len(rest) - len(tail)
		if strings.TrimRight(line, "\r") == "---" {
			end := off + consumed
			return front, text[:end] + FileHeaderRe.ReplaceAllString(text[end:], ""), nil
		}
		front = append(front, strings.TrimRight(line, "\r"))
		off += consumed
		rest = tail
	}
	return nil, "", errors.New("frontmatter is not closed by a `---` line")
}

// ParseSkillFrontmatter reads name, description and the optional for; any
// other key is refused.
func ParseSkillFrontmatter(lines []string) (name, desc, forRole string, err error) {
	seen := map[string]bool{}
	for _, l := range lines {
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		if l[0] == ' ' || l[0] == '\t' {
			return "", "", "", fmt.Errorf("frontmatter line %q: nested values are not supported", l)
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			return "", "", "", fmt.Errorf("frontmatter line %q: want `key: value`", l)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if seen[k] {
			return "", "", "", fmt.Errorf("frontmatter key %q appears twice", k)
		}
		seen[k] = true
		switch k {
		case "name":
			name = v
		case "description":
			desc = v
		case "for":
			forRole = v
		default:
			return "", "", "", fmt.Errorf("frontmatter key %q is not allowed; want name, description and optionally for", k)
		}
	}
	if name == "" {
		return "", "", "", errors.New("frontmatter has no name")
	}
	if desc == "" {
		return "", "", "", errors.New("frontmatter has no description")
	}
	switch forRole {
	case "", SkillForWorker, SkillForReviewer, SkillForBoth:
	default:
		return "", "", "", fmt.Errorf("frontmatter for %q must be worker, reviewer or both", forRole)
	}
	return name, desc, forRole, nil
}

// ParseSkillFile reads one SKILL.md, the file of the skill directory
// dirName, as an import does (§5.10): its frontmatter, whose name must
// equal the directory's, and its text without the header, within the
// skill bound. The tree digest is the caller's to fill.
func ParseSkillFile(dirName, file string) (Skill, error) {
	front, text, err := SplitSkillFile(file)
	if err != nil {
		return Skill{}, err
	}
	name, desc, forRole, err := ParseSkillFrontmatter(front)
	if err != nil {
		return Skill{}, err
	}
	if name != dirName {
		return Skill{}, fmt.Errorf("frontmatter name %q must equal the directory name %q", name, dirName)
	}
	if len(text) > MaxSkillBytes {
		return Skill{}, fmt.Errorf("skill %s is %d bytes, over the %d byte limit; shorten it (nothing is truncated)", name, len(text), MaxSkillBytes)
	}
	return Skill{Name: name, Description: desc, For: forRole, Text: text, Digest: instructionsDigest(text)}, nil
}

// SkillTreeDigest hashes a skill directory's regular files, keyed by their
// slash path below it: sorted paths, each with its content, SKILL.md
// without its header.
func SkillTreeDigest(files map[string]string) (string, error) {
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	h := sha256.New()
	for _, rel := range rels {
		text := files[rel]
		if rel == "SKILL.md" {
			var err error
			if _, text, err = SplitSkillFile(text); err != nil {
				return "", err
			}
		}
		fmt.Fprintf(h, "%s\x00%d\x00%s\x00", rel, len(text), text)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
