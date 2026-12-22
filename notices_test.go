package brigada

import (
	"os"
	"testing"
)

// The embed covers the root files themselves, so the texts the binary
// ships are the repository's current ones.
func TestEmbeddedTextsAreTheRootFiles(t *testing.T) {
	for _, c := range []struct{ name, text string }{
		{"LICENSE", License},
		{"NOTICE", Notice},
		{"THIRD_PARTY_NOTICES.md", ThirdPartyNotices},
	} {
		b, err := os.ReadFile(c.name)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != c.text {
			t.Errorf("%s: the embedded text is not the file on disk", c.name)
		}
	}
}
