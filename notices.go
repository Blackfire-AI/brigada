// Package brigada embeds the licence files every distribution of the
// binary ships, so `brigada licenses` prints the texts this binary
// carries with no repository beside it.
package brigada

import "embed"

//go:embed LICENSE NOTICE THIRD_PARTY_NOTICES.md
var files embed.FS

// License is LICENSE as this binary ships it.
var License = mustText("LICENSE")

// Notice is NOTICE as this binary ships it.
var Notice = mustText("NOTICE")

// ThirdPartyNotices is THIRD_PARTY_NOTICES.md as this binary ships it.
var ThirdPartyNotices = mustText("THIRD_PARTY_NOTICES.md")

func mustText(name string) string {
	b, err := files.ReadFile(name)
	if err != nil {
		// The embed directive names every file this reads.
		panic(err)
	}
	return string(b)
}
