package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// These tests pin the guide's two settings tables, both on section 13's page
// (docs/guide/13-configuration.md), against the registries they document:
// the Project settings table against the keys settingsViewTx renders, and
// the config-file table's Key column against the loader's canonical family
// set. The registry is the source of truth; a drift is fixed in the table,
// never in the loader.

// guideDoc is section 13's page, absolute, resolved at start: other tests
// change directory.
var guideDoc, guideDocErr = filepath.Abs("../../docs/guide/13-configuration.md")

func readGuideDoc(t *testing.T) string {
	t.Helper()
	if guideDocErr != nil {
		t.Fatal(guideDocErr)
	}
	b, err := os.ReadFile(guideDoc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// guideSection returns the heading's line and the lines after it, up to
// the next heading of the same or higher level.
func guideSection(doc, heading string) ([]string, error) {
	level := 0
	for _, c := range heading {
		if c != '#' {
			break
		}
		level++
	}
	lines := strings.Split(doc, "\n")
	start := -1
	for i, l := range lines {
		if l == heading {
			if start >= 0 {
				return nil, fmt.Errorf("section %s: found twice", heading)
			}
			start = i
			continue
		}
		if start >= 0 && strings.HasPrefix(l, "#") {
			lvl := 0
			for _, c := range l {
				if c != '#' {
					break
				}
				lvl++
			}
			if lvl <= level {
				return lines[start:i], nil
			}
		}
	}
	if start < 0 {
		return nil, fmt.Errorf("section %s: not found in %s", heading, guideDoc)
	}
	return lines[start:], nil
}

// firstTable returns the section's first markdown table as its raw lines,
// header and separator included.
func firstTable(sec []string, heading string) ([]string, error) {
	var rows []string
	for _, l := range sec {
		if strings.HasPrefix(l, "|") {
			rows = append(rows, l)
		} else if len(rows) > 0 {
			break
		}
	}
	if len(rows) < 3 {
		return nil, fmt.Errorf("section %s: no table", heading)
	}
	return rows, nil
}

// tableKeyCells returns the first cell of each data row, skipping the
// header and the separator.
func tableKeyCells(rows []string, heading string) ([]string, error) {
	if !strings.Contains(rows[1], "---") {
		return nil, fmt.Errorf("section %s: second table line %q is not a separator", heading, rows[1])
	}
	var cells []string
	for _, r := range rows[2:] {
		parts := strings.SplitN(r, "|", 3)
		if len(parts) < 3 {
			return nil, fmt.Errorf("section %s: table row %q has no cells", heading, r)
		}
		cells = append(cells, strings.TrimSpace(parts[1]))
	}
	if len(cells) == 0 {
		return nil, fmt.Errorf("section %s: table has no rows", heading)
	}
	return cells, nil
}

// TestGuideProjectSettingsTable asserts the Project settings table has one
// row per key settingsViewTx renders and every row names a rendered key:
// engine.SettingKeys plus the two appended keys configKeyInstructionsBase
// and configKeySkillsDir, whose literals are instructions_base and
// skills_dir.
func TestGuideProjectSettingsTable(t *testing.T) {
	const heading = "### Project settings"
	sec, err := guideSection(readGuideDoc(t), heading)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := firstTable(sec, heading)
	if err != nil {
		t.Fatal(err)
	}
	cells, err := tableKeyCells(rows, heading)
	if err != nil {
		t.Fatal(err)
	}
	rendered := append(slices.Clone(engine.SettingKeys), "instructions_base", "skills_dir")
	var documented []string
	for _, cell := range cells {
		toks := backticked(cell)
		if len(toks) == 0 {
			t.Errorf("project settings table: row %q names no key", cell)
			continue
		}
		documented = append(documented, toks[0])
	}
	report(t, diffSets("project settings table", documented, rendered, nil))
	seen := map[string]bool{}
	for _, k := range documented {
		if seen[k] {
			t.Errorf("project settings table: key %q has more than one row", k)
		}
		seen[k] = true
	}
}

// TestGuideConfigFileTable reads only the Key column of the config-file
// table — the first backticked token of each row's first cell — projects
// each token onto the canonical family set, and compares both ways at
// family granularity with the same excluded map as TestCompatConfigKeys.
func TestGuideConfigFileTable(t *testing.T) {
	const heading = "## 13. Configuration reference"
	sec, err := guideSection(readGuideDoc(t), heading)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := firstTable(sec, heading)
	if err != nil {
		t.Fatal(err)
	}
	cells, err := tableKeyCells(rows, heading)
	if err != nil {
		t.Fatal(err)
	}
	fams := deriveKeyFamilies(t)
	covered := make([]bool, len(fams))
	for _, cell := range cells {
		toks := backticked(cell)
		if len(toks) == 0 {
			t.Errorf("config-file table: row %q names no key", cell)
			continue
		}
		tok := toks[0]
		i := projectKey(fams, tok)
		if i < 0 {
			t.Errorf("config-file table: key %q matches no loadConfigFile clause", tok)
			continue
		}
		if _, excluded := excludedConfigKeys[tok]; !excluded {
			covered[i] = true
		}
	}
	for i, f := range fams {
		if !covered[i] {
			t.Errorf("config-file table: accepted family %q has no row", f.name())
		}
	}
}
