package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	maxAreaStateBytes    = 2 * 1024
	maxAreaDecisionBytes = 4 * 1024
	maxAreaQueryTitles   = 50
	maxAreaOpenDecisions = 5
	maxAreaContextBytes  = 16 * 1024
	areaFixtureDir       = "testdata/area-context"
)

var (
	areaDecisionNameRe = regexp.MustCompile(`^(\d{4})-[a-z0-9-]+\.md$`)
	areaSupersedesRe   = regexp.MustCompile(`^supersedes:\s*(\d{4})$`)
)

type areaDecision struct {
	num        int
	title      string
	supersedes int
	body       string
}

func parseAreaDecision(name string, data []byte) (areaDecision, error) {
	m := areaDecisionNameRe.FindStringSubmatch(filepath.Base(name))
	if m == nil {
		return areaDecision{}, fmt.Errorf("decision filename %q is not NNNN-slug.md", name)
	}
	num, _ := strconv.Atoi(m[1])
	d := areaDecision{num: num, body: string(data)}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			d.title = strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			break
		}
		if sm := areaSupersedesRe.FindStringSubmatch(trimmed); sm != nil {
			sup, _ := strconv.Atoi(sm[1])
			d.supersedes = sup
		}
	}
	if d.title == "" {
		return areaDecision{}, fmt.Errorf("decision %q has no title heading", name)
	}
	return d, nil
}

func checkAreaDecisionSize(size int) error {
	if size > maxAreaDecisionBytes {
		return fmt.Errorf("decision is %d bytes, limit is %d", size, maxAreaDecisionBytes)
	}
	return nil
}

func checkAreaStateSize(size int) error {
	if size > maxAreaStateBytes {
		return fmt.Errorf("state.md is %d bytes, limit is %d", size, maxAreaStateBytes)
	}
	return nil
}

func queryAreaTitles(all []areaDecision) []areaDecision {
	superseded := make(map[int]bool, len(all))
	for _, d := range all {
		if d.supersedes != 0 {
			superseded[d.supersedes] = true
		}
	}
	var filtered []areaDecision
	for _, d := range all {
		if !superseded[d.num] {
			filtered = append(filtered, d)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].num > filtered[j].num })
	if len(filtered) > maxAreaQueryTitles {
		filtered = filtered[:maxAreaQueryTitles]
	}
	return filtered
}

func composeAreaContext(state []byte, selected []areaDecision) (string, error) {
	if err := checkAreaStateSize(len(state)); err != nil {
		return "", err
	}
	if len(selected) > maxAreaOpenDecisions {
		return "", fmt.Errorf("selection opens %d decisions, limit is %d", len(selected), maxAreaOpenDecisions)
	}
	var b strings.Builder
	b.WriteString("## Area context\n\n### state.md\n\n")
	b.Write(state)
	b.WriteString("\n")
	for _, d := range selected {
		if err := checkAreaDecisionSize(len(d.body)); err != nil {
			return "", fmt.Errorf("decision %04d: %w", d.num, err)
		}
		fmt.Fprintf(&b, "\n### %04d %s\n\n%s\n", d.num, d.title, strings.TrimSpace(d.body))
	}
	if b.Len() > maxAreaContextBytes {
		return "", fmt.Errorf("composed area context is %d bytes, limit is %d", b.Len(), maxAreaContextBytes)
	}
	return b.String(), nil
}

// TestAreaContextSyntheticCorpus verifies the convention contract of
// docs/design/20-areas.md "Context: selective pull and query" (and area
// acceptance criterion 6) over synthetic file fixtures and test-local
// composition helpers. It verifies no engine behavior: these rules are
// model-driven foreman/reviewer discipline that the engine does not enforce.
func TestAreaContextSyntheticCorpus(t *testing.T) {
	state, err := os.ReadFile(filepath.Join(areaFixtureDir, "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAreaStateSize(len(state)); err != nil {
		t.Fatalf("fixture state.md: %v", err)
	}

	files, err := filepath.Glob(filepath.Join(areaFixtureDir, "decisions", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) <= maxAreaQueryTitles {
		t.Fatalf("fixture corpus has %d decisions, want more than %d", len(files), maxAreaQueryTitles)
	}
	byNum := make(map[int]areaDecision, len(files))
	all := make([]areaDecision, 0, len(files))
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkAreaDecisionSize(len(data)); err != nil {
			t.Fatalf("fixture %s: %v", path, err)
		}
		d, err := parseAreaDecision(path, data)
		if err != nil {
			t.Fatalf("fixture %s: %v", path, err)
		}
		all = append(all, d)
		byNum[d.num] = d
	}

	t.Run("query bounds count order and supersession chain", func(t *testing.T) {
		got := queryAreaTitles(all)
		if len(got) > maxAreaQueryTitles || len(got) == 0 {
			t.Fatalf("query returned %d titles, want 1..%d", len(got), maxAreaQueryTitles)
		}
		seen := map[int]bool{}
		for i, d := range got {
			if d.title == "" {
				t.Fatalf("result %d has empty title", i)
			}
			if i > 0 && d.num >= got[i-1].num {
				t.Fatalf("results not ordered newest first by decision number: %d then %d", got[i-1].num, d.num)
			}
			if seen[d.num] {
				t.Fatalf("duplicate decision number %d", d.num)
			}
			seen[d.num] = true
		}
		if seen[7] {
			t.Error("superseded decision 0007 is present in query titles")
		}
		if seen[58] {
			t.Error("superseded decision 0058 is present in query titles")
		}
		if !seen[60] {
			t.Error("superseding chain tip 0060 is absent from query titles")
		}
		for _, d := range got {
			if d.title == byNum[7].title || d.title == byNum[58].title {
				t.Errorf("superseded title %q still offered", d.title)
			}
		}
		foundTipTitle := false
		for _, d := range got {
			if d.title == byNum[60].title {
				foundTipTitle = true
			}
		}
		if !foundTipTitle {
			t.Errorf("superseding title %q not found in query titles", byNum[60].title)
		}
	})

	t.Run("unfiltered corpus bounds to exactly 50 newest first", func(t *testing.T) {
		unfiltered := make([]areaDecision, len(all))
		copy(unfiltered, all)
		for i := range unfiltered {
			unfiltered[i].supersedes = 0
		}
		got := queryAreaTitles(unfiltered)
		if len(got) != maxAreaQueryTitles {
			t.Fatalf("unfiltered query returned %d titles, want exactly %d", len(got), maxAreaQueryTitles)
		}
		for i, d := range got {
			wantNum := 60 - i
			if d.num != wantNum || d.title != byNum[wantNum].title {
				t.Fatalf("title %d is %04d %q, want %04d %q", i, d.num, d.title, wantNum, byNum[wantNum].title)
			}
		}
	})

	t.Run("byte checks detect oversize files", func(t *testing.T) {
		if err := checkAreaDecisionSize(maxAreaDecisionBytes); err != nil {
			t.Errorf("4 KB decision rejected: %v", err)
		}
		if err := checkAreaDecisionSize(maxAreaDecisionBytes + 1); err == nil {
			t.Error("over-4KB decision passed byte check")
		}
		if err := checkAreaStateSize(maxAreaStateBytes); err != nil {
			t.Errorf("2 KB state.md rejected: %v", err)
		}
		if err := checkAreaStateSize(maxAreaStateBytes + 1); err == nil {
			t.Error("over-2KB state.md passed byte check")
		}
	})

	t.Run("compose up to five decisions within 16 KB", func(t *testing.T) {
		titles := queryAreaTitles(all)
		selected := append([]areaDecision(nil), titles[:maxAreaOpenDecisions]...)
		block, err := composeAreaContext(state, selected)
		if err != nil {
			t.Fatalf("compose of %d decisions failed: %v", len(selected), err)
		}
		if len(block) > maxAreaContextBytes {
			t.Fatalf("composed block is %d bytes, over %d", len(block), maxAreaContextBytes)
		}
		if !strings.Contains(block, "Area context") {
			t.Error("composed block lacks Area context label")
		}
		if !strings.Contains(block, string(state)) {
			t.Error("composed block omits state.md content")
		}
		for _, d := range selected {
			if !strings.Contains(block, d.title) {
				t.Errorf("composed block omits selected title %q", d.title)
			}
		}
	})

	t.Run("composition helper refuses over-limit selections", func(t *testing.T) {
		titles := queryAreaTitles(all)
		tooMany := append([]areaDecision(nil), titles[:maxAreaOpenDecisions+1]...)
		if _, err := composeAreaContext(state, tooMany); err == nil {
			t.Errorf("selection of %d decisions was not refused", len(tooMany))
		}

		oversizeBlock := make([]areaDecision, maxAreaOpenDecisions)
		for i := range oversizeBlock {
			num := titles[i].num
			oversizeBlock[i] = areaDecision{
				num:   num,
				title: titles[i].title,
				body:  strings.Repeat("x", 3800),
			}
		}
		for i, d := range oversizeBlock {
			if err := checkAreaDecisionSize(len(d.body)); err != nil {
				t.Fatalf("negative fixture %d itself exceeds per-file limit: %v", i, err)
			}
		}
		if _, err := composeAreaContext(state, oversizeBlock); err == nil {
			t.Error("selection composing more than 16 KB was not refused")
		}

		bigState := []byte(strings.Repeat("s", maxAreaStateBytes+1))
		if _, err := composeAreaContext(bigState, titles[:1]); err == nil {
			t.Error("over-2KB state.md in composition was not refused")
		}
	})
}
