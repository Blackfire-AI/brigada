package engine

import (
	"fmt"
	"regexp"

	"github.com/Blackfire-AI/brigada/internal/defaults"
)

// FileHeaderFieldsRe picks the version and digest out of a brigada header.
var FileHeaderFieldsRe = regexp.MustCompile(`version=(\S+)\s+digest=([0-9a-f]+)`)

// SplitRoleHeader separates a role file into its brigada header's version
// and digest and the text without the header. ok is false when the file
// carries no brigada header naming both.
func SplitRoleHeader(file string) (version, digest, text string, ok bool) {
	h := FileHeaderRe.FindString(file)
	if h == "" {
		return "", "", file, false
	}
	m := FileHeaderFieldsRe.FindStringSubmatch(h)
	text = file[len(h):]
	if m == nil {
		return "", "", text, false
	}
	return m[1], m[2], text, true
}

// ArchivedRoleDefault is the exact text a role file was generated from: the
// archive directory the header's version names, its text verified against
// the header's digest; else the archived text of that role whose digest is
// the header's, from any version (an untagged build's version names no
// directory). The error says why no base can be had.
func ArchivedRoleDefault(role, version, digest string) (text, found string, err error) {
	text, err = defaults.ArchiveRoleText(version, role)
	if err == nil && defaults.Digest(text) == digest {
		return text, version, nil
	}
	if text, found, ok := defaults.FindByDigest(role+".md", digest); ok {
		return text, found, nil
	}
	if err != nil {
		return "", "", fmt.Errorf("the header names version %s, which this brigada does not ship, and no shipped text has its digest", version)
	}
	return "", "", fmt.Errorf("the header's digest does not match version %s's shipped text, nor any other shipped text", version)
}

// RoleConvertible reports whether a role text carries a brigada header
// naming a default version (and digest) whose archived role text this
// binary ships: the detection `brigada instructions convert` and status
// share.
func RoleConvertible(role, text string) bool {
	version, digest, _, ok := SplitRoleHeader(text)
	if !ok {
		return false
	}
	_, _, err := ArchivedRoleDefault(role, version, digest)
	return err == nil
}
