package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// maxCommitLines and maxCommitLineBytes bound a task's commit_lines
// (§6.1).
const (
	maxCommitLines     = 5
	maxCommitLineBytes = 200
)

// validateCommitLines checks the lines a task requires in its commit
// message (§6.1): at most maxCommitLines, each one non-empty line of at
// most maxCommitLineBytes. The refusal names the field.
func validateCommitLines(lines []string) error {
	if len(lines) > maxCommitLines {
		return fmt.Errorf("commit_lines: %d lines, at most %d", len(lines), maxCommitLines)
	}
	for i, l := range lines {
		switch {
		case strings.TrimSpace(l) == "":
			return fmt.Errorf("commit_lines: line %d is empty", i+1)
		case strings.ContainsAny(l, "\r\n"):
			return fmt.Errorf("commit_lines: line %d holds a newline: each entry is one line", i+1)
		case len(l) > maxCommitLineBytes:
			return fmt.Errorf("commit_lines: line %d is %d bytes, at most %d", i+1, len(l), maxCommitLineBytes)
		}
	}
	return nil
}

// parseCommitLines reads a tasks.commit_lines column; the '[]' default,
// or a value that is not a JSON array, reads as none.
func parseCommitLines(raw string) []string {
	var lines []string
	if json.Unmarshal([]byte(raw), &lines) != nil || len(lines) == 0 {
		return nil
	}
	return lines
}

// commitLinesJSON is the tasks.commit_lines column for a validated list:
// a JSON array, '[]' for none.
func commitLinesJSON(lines []string) string {
	if len(lines) == 0 {
		return "[]"
	}
	b, err := json.Marshal(lines)
	if err != nil {
		return "[]"
	}
	return string(b)
}
