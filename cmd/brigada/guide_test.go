package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The guide is one entry page and fifteen section pages: docs/GUIDE.md keeps
// the contents and every section's heading, and docs/guide/NN-name.md holds
// section N, its body moved there. These tests prove what the split has to
// keep: the entry page's headings and links, each page's navigation, one
// anchor per heading of a page, and the configuration and the command
// reference each whole on one page.

// guideSections are the guide's fifteen sections: the exact title of its
// `## N.` heading, and the page under docs/guide/ that holds it.
var guideSections = []struct{ title, page string }{
	{"Install and `brigada init`", "01-install.md"},
	{"Talking to the foreman: `brigada attach`", "02-attach.md"},
	{"Several repositories", "03-several-repositories.md"},
	{"While work runs", "04-while-work-runs.md"},
	{"Finishing: the land job", "05-landing.md"},
	{"Configuring a project", "06-configuring.md"},
	{"Plans, checks and reviews", "07-plans.md"},
	{"Agents, quota and health", "08-agents.md"},
	{"The record and stats", "09-record.md"},
	{"Backups and recovery", "10-backups.md"},
	{"The foreman's harness", "11-foreman-harness.md"},
	{"From another harness", "12-other-harness.md"},
	{"Configuration reference", "13-configuration.md"},
	{"Command reference", "14-commands.md"},
	{"Known limits", "15-known-limits.md"},
}

// guidePages are the guide's section pages, section N in file N, relative to
// this package.
var guidePages = []string{
	docPath("docs/guide/01-install.md"),
	docPath("docs/guide/02-attach.md"),
	docPath("docs/guide/03-several-repositories.md"),
	docPath("docs/guide/04-while-work-runs.md"),
	docPath("docs/guide/05-landing.md"),
	docPath("docs/guide/06-configuring.md"),
	docPath("docs/guide/07-plans.md"),
	docPath("docs/guide/08-agents.md"),
	docPath("docs/guide/09-record.md"),
	docPath("docs/guide/10-backups.md"),
	docPath("docs/guide/11-foreman-harness.md"),
	docPath("docs/guide/12-other-harness.md"),
	docPath("docs/guide/13-configuration.md"),
	docPath("docs/guide/14-commands.md"),
	docPath("docs/guide/15-known-limits.md"),
}

// guideCorpus is the whole guide as one text: docs/GUIDE.md and the fifteen
// pages read in numeric order and joined with a newline. A missing page
// fails the test.
func guideCorpus(t *testing.T) string {
	t.Helper()
	parts := make([]string, 0, len(guidePages)+1)
	for _, p := range append([]string{docPath("docs/GUIDE.md")}, guidePages...) {
		parts = append(parts, readGuideFile(t, p))
	}
	return strings.Join(parts, "\n")
}

// readGuideFile is a guide file's text; a missing file fails the test.
func readGuideFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// hasLine reports whether text holds the line exactly.
func hasLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// countLine is how many of the lines equal line.
func countLine(lines []string, line string) int {
	n := 0
	for _, l := range lines {
		if l == line {
			n++
		}
	}
	return n
}

// guideNav is the nav line of page i, from 0: back to the entry page, to the
// previous section's page when there is one, and to the next section's page,
// or to the guide's contents on the last page.
func guideNav(i int) string {
	nav := "[Back to the guide](../GUIDE.md)"
	if i > 0 {
		nav += " · [Previous: " + guideSections[i-1].title + "](" + guideSections[i-1].page + ")"
	}
	if i < len(guideSections)-1 {
		nav += " · [Next: " + guideSections[i+1].title + "](" + guideSections[i+1].page + ")"
	} else {
		nav += " · [Next: the guide's contents](../GUIDE.md)"
	}
	return nav
}

// TestGuideEntryKeepsSectionHeadings proves docs/GUIDE.md stays the guide's
// entry page: it holds each of the fifteen `## N.` headings once, under the
// title and under nothing else, so a link to one still lands, and it links
// every section's page; no deeper heading, table or fenced code block of
// the guide moved onto it.
func TestGuideEntryKeepsSectionHeadings(t *testing.T) {
	text := readGuideFile(t, docPath("docs/GUIDE.md"))
	lines := strings.Split(text, "\n")
	want := []string{"# brigada: user guide"}
	for i, s := range guideSections {
		heading := fmt.Sprintf("## %d. %s", i+1, s.title)
		want = append(want, heading)
		if !strings.Contains(text, "(guide/"+s.page+")") {
			t.Errorf("GUIDE.md does not link section %d's page %s", i+1, s.page)
		}
	}
	var got []string
	for _, l := range lines {
		if headingRE.MatchString(l) {
			got = append(got, l)
		}
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			t.Errorf("GUIDE.md holds a fenced code block: %q", l)
		}
		if strings.HasPrefix(l, "|") {
			t.Errorf("GUIDE.md holds a table row: %q", l)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("GUIDE.md's headings are %q, want the title and the fifteen section headings %q", got, want)
	}
}

// TestGuideSectionPagesNavigate proves each section page stands on its own
// and links back into the guide: it opens with an H1 of its section's title,
// holds its `## N.` heading exactly once, and carries the nav line below
// that heading and again as its last line: back to the entry page on all
// fifteen, to the previous section's page on pages 2 to 15, and to the next
// page on 1 to 14 or to the guide's contents on 15.
func TestGuideSectionPagesNavigate(t *testing.T) {
	for i, s := range guideSections {
		path := guidePages[i]
		if filepath.Base(path) != s.page {
			t.Errorf("guidePages[%d] is %s, want %s", i, path, s.page)
		}
		lines := strings.Split(readGuideFile(t, path), "\n")
		if last := len(lines) - 1; lines[last] != "" {
			t.Errorf("%s: does not end with a newline", s.page)
		} else {
			lines = lines[:last]
		}
		nav := guideNav(i)
		heading := fmt.Sprintf("## %d. %s", i+1, s.title)
		want := []string{"# " + s.title, "", heading, "", nav}
		if len(lines) < len(want) || !slices.Equal(lines[:len(want)], want) {
			t.Errorf("%s opens with %q, want %q", s.page, lines, want)
			continue
		}
		if got := countLine(lines, heading); got != 1 {
			t.Errorf("%s holds %q on %d lines, want exactly once", s.page, heading, got)
		}
		if got := countLine(lines, nav); got != 2 || lines[len(lines)-1] != nav {
			t.Errorf("%s holds its nav line on %d lines and ends with %q, want it twice, the second time last", s.page, got, lines[len(lines)-1])
		}
	}
}

// TestGuideNoPageRepeatsASlug proves no heading of a page shares its anchor
// with another heading of the same page, the page's H1 and its `## N.`
// heading included: a link to a heading of a section page never meets
// GitHub's -1 suffix of a repeated heading.
func TestGuideNoPageRepeatsASlug(t *testing.T) {
	for _, path := range guidePages {
		seen := map[string]int{}
		for _, l := range proseLines(readGuideFile(t, path)) {
			m := headingRE.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			s := slug(m[1])
			if seen[s] > 0 {
				t.Errorf("%s: %q repeats the anchor %q of an earlier heading", filepath.Base(path), m[1], s)
			}
			seen[s]++
		}
		if len(seen) < 2 {
			t.Errorf("%s: has %d distinct headings, want its H1 and its section heading at least", filepath.Base(path), len(seen))
		}
	}
}

// TestGuideReferencesStayWhole proves the two references each stay whole on
// one page: `## 13. Configuration reference` is the H2 of 13-configuration.md
// and of no other page, which holds the Project settings table, and
// `## 14. Command reference` is the H2 of 14-commands.md and of no other
// page, which holds the seven command groups.
func TestGuideReferencesStayWhole(t *testing.T) {
	const (
		config   = "## 13. Configuration reference"
		commands = "## 14. Command reference"
	)
	for _, path := range guidePages {
		name := filepath.Base(path)
		text := readGuideFile(t, path)
		if hasLine(text, config) != (name == "13-configuration.md") {
			t.Errorf("%s holds %q = %v, want %v", name, config, name != "13-configuration.md", name == "13-configuration.md")
		}
		if hasLine(text, commands) != (name == "14-commands.md") {
			t.Errorf("%s holds %q = %v, want %v", name, commands, name != "14-commands.md", name == "14-commands.md")
		}
	}
	configPage := readGuideFile(t, docPath("docs/guide/13-configuration.md"))
	if !hasLine(configPage, "### Project settings") {
		t.Errorf("13-configuration.md has no %q heading", "### Project settings")
	}
	commandPage := readGuideFile(t, docPath("docs/guide/14-commands.md"))
	for _, want := range []string{"### Starting", "### Talking", "### Watching", "### Finishing", "### Deciding", "### Projects", "### Care"} {
		if !hasLine(commandPage, want) {
			t.Errorf("14-commands.md has no %q heading", want)
		}
	}
}
