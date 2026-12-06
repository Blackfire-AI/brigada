package engine

import (
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
)

func TestSplitRoleHeader(t *testing.T) {
	const hdr = "<!-- brigada: version=1.2.3 digest=abc123 -->\n"
	for _, c := range []struct {
		name, file, version, digest, text string
		ok                                bool
	}{
		{"headered", hdr + "body\n", "1.2.3", "abc123", "body\n", true},
		{"no header", "body\n", "", "", "body\n", false},
		{"header not first", "body\n" + hdr, "", "", "body\n" + hdr, false},
		{"malformed field", "<!-- brigada: version=1.2.3 -->\nbody\n", "", "", "body\n", false},
		{"header only", hdr, "1.2.3", "abc123", "", true},
	} {
		version, digest, text, ok := SplitRoleHeader(c.file)
		if version != c.version || digest != c.digest || text != c.text || ok != c.ok {
			t.Errorf("%s: got (%q, %q, %q, %t), want (%q, %q, %q, %t)", c.name, version, digest, text, ok, c.version, c.digest, c.text, c.ok)
		}
	}
}

func TestRoleConvertible(t *testing.T) {
	shipped, err := defaults.ArchiveRoleText(defaults.Version, RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	header := func(version, digest string) string {
		return "<!-- brigada: version=" + version + " digest=" + digest + " -->\n"
	}
	good := header(defaults.Version, defaults.Digest(shipped))
	for _, c := range []struct {
		name, text string
		want       bool
	}{
		{"known version", good + shipped + "my rule\n", true},
		{"no header", shipped, false},
		{"unknown version and digest", header("0.0.0-nowhere", strings.Repeat("0", 64)) + shipped, false},
		{"known version, digest mismatch", header(defaults.Version, strings.Repeat("0", 64)) + shipped, false},
	} {
		if got := RoleConvertible(RoleWorker, c.text); got != c.want {
			t.Errorf("%s: RoleConvertible = %t, want %t", c.name, got, c.want)
		}
	}
	// A header naming an unknown version but a digest some shipped text
	// has is convertible, as convert's own lookup finds the base by digest.
	if !RoleConvertible(RoleWorker, header("0.0.0-nowhere", defaults.Digest(shipped))+shipped) {
		t.Error("unknown version with a shipped digest: want convertible by the digest lookup")
	}
}
