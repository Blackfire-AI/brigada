// Package defaults contains the default instruction texts shipped with brigada.
package defaults

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

// Version names the newest directory of the archive, the version of the
// current defaults. It is not the brigada binary's version
// (internal/version), which generated headers carry: a header's version
// selects an archive directory when it names one, and its digest verifies
// the text found there; when no directory matches, [FindByDigest] finds
// the text by digest alone.
const Version = "1.15.0"

// Texts holds the role texts and skill files at their package-relative paths.
//
//go:embed *.md skills/*/SKILL.md
var Texts embed.FS

// Archive holds every shipped version's default texts under
// versions/<ver>/..., at the same package-relative paths as Texts, so a
// three-way diff can rebuild the exact text a file was generated from:
// live text, the version it was generated from, the new version's text.
// A release that changes a live text adds the new version's directory
// and bumps Version; older directories never change.
//
//go:embed all:versions
var Archive embed.FS

// Roles are the roles the package carries a text for, in setting order;
// each role's text lives at <role>.md.
var Roles = []string{"foreman", "plan_review", "reviewer", "worker"}

// Skills are the task-shape skills the package carries, each at
// skills/<name>/SKILL.md.
var Skills = []string{"bugfix", "cli-flag", "config-setting", "dependency", "docs-change", "early-verification", "refactor", "schema-migration", "surface-parity", "verify"}

// Digest returns the lowercase SHA-256 digest of an instruction text.
func Digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// LiveRoleText returns the live embedded text of a role, like "worker".
func LiveRoleText(role string) (string, error) {
	if !has(Roles, role) {
		return "", fmt.Errorf("unknown role %q; valid roles: %s", role, strings.Join(Roles, ", "))
	}
	b, err := Texts.ReadFile(role + ".md")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// LiveSkillText returns the live embedded SKILL.md text of a skill.
func LiveSkillText(skill string) (string, error) {
	if !has(Skills, skill) {
		return "", fmt.Errorf("unknown skill %q; valid skills: %s", skill, strings.Join(Skills, ", "))
	}
	b, err := Texts.ReadFile("skills/" + skill + "/SKILL.md")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Versions lists the shipped versions the archive holds, oldest first.
func Versions() ([]string, error) {
	entries, err := fs.ReadDir(Archive, "versions")
	if err != nil {
		return nil, err
	}
	if overlay != nil {
		if more, err := fs.ReadDir(overlay, "versions"); err == nil {
			entries = append(entries, more...)
		}
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && !has(out, e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Slice(out, func(i, j int) bool { return compareVersions(out[i], out[j]) < 0 })
	return out, nil
}

// compareVersions orders two version names: -1, 0 or 1. The dot-separated
// parts compare as numbers and a missing part counts as 0, so 1.2.0 comes
// before 1.10.0. Names equal as numbers (1.2 and 1.2.0) fall back to text
// order, so the order is total. A name that is not a plain dotted number
// (a test overlay can add one), or has a part too large to parse, never
// panics: it sorts before every numbered version, such names among
// themselves in text order, so one is never taken for the newest.
func compareVersions(a, b string) int {
	pa, oka := versionParts(a)
	pb, okb := versionParts(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y uint64
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(a, b)
}

// versionParts parses a plain dotted number such as 1.10.0.
func versionParts(v string) ([]uint64, bool) {
	var parts []uint64
	for _, p := range strings.Split(v, ".") {
		if p == "" {
			return nil, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil, false
			}
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, false
		}
		parts = append(parts, n)
	}
	return parts, true
}

// overlay holds archive files a test adds on top of Archive; nil in
// production.
var overlay fs.FS

// SetArchiveOverlay makes the files of f, laid out like Archive
// (versions/<ver>/...), readable beside the embedded archive until the
// returned function runs. It exists so a test can ship a fixture older
// version; nothing in the product calls it.
func SetArchiveOverlay(f fs.FS) (restore func()) {
	prev := overlay
	overlay = f
	return func() { overlay = prev }
}

// readArchive reads an archive path, the overlay first.
func readArchive(path string) ([]byte, error) {
	if overlay != nil {
		if data, err := fs.ReadFile(overlay, path); err == nil {
			return data, nil
		}
	}
	return Archive.ReadFile(path)
}

// ArchiveText returns a shipped version's archived text by name: the
// package-relative path of the file, like "worker.md" or
// "skills/cli-flag/SKILL.md". An unknown version or a name outside the
// archive is refused; nothing is guessed or substituted.
func ArchiveText(version, name string) (string, error) {
	versions, err := Versions()
	if err != nil {
		return "", err
	}
	if !has(versions, version) {
		return "", fmt.Errorf("unknown defaults version %q; the archive holds: %s", version, strings.Join(versions, ", "))
	}
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("invalid archive path %q", name)
	}
	b, err := readArchive("versions/" + version + "/" + name)
	if err != nil {
		return "", fmt.Errorf("version %s holds no %q", version, name)
	}
	return string(b), nil
}

// FindByDigest returns the archived text of a role or skill file (name as
// for [ArchiveText]) whose digest is digest, from any shipped version,
// newest first, and the version it was found in.
func FindByDigest(name, digest string) (text, version string, ok bool) {
	versions, err := Versions()
	if err != nil {
		return "", "", false
	}
	for i := len(versions) - 1; i >= 0; i-- {
		if t, err := ArchiveText(versions[i], name); err == nil && Digest(t) == digest {
			return t, versions[i], true
		}
	}
	return "", "", false
}

// ArchiveRoleText returns a shipped version's archived text of a role.
func ArchiveRoleText(version, role string) (string, error) {
	if !has(Roles, role) {
		return "", fmt.Errorf("unknown role %q; valid roles: %s", role, strings.Join(Roles, ", "))
	}
	return ArchiveText(version, role+".md")
}

// ArchiveSkillText returns a shipped version's archived SKILL.md of a
// skill, so an older generated skill can be reconstructed for diffs.
func ArchiveSkillText(version, skill string) (string, error) {
	if !has(Skills, skill) {
		return "", fmt.Errorf("unknown skill %q; valid skills: %s", skill, strings.Join(Skills, ", "))
	}
	return ArchiveText(version, "skills/"+skill+"/SKILL.md")
}
