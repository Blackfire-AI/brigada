package engine

import (
	"encoding/json"
	"fmt"
)

// maxIssueLines is the most issue numbers a task's closes and refs hold
// together (§6.1).
const maxIssueLines = 10

// validateIssueLines checks a task's closes and refs as its creator
// names them (§6.1): each number a positive integer, none in both lists,
// at most maxIssueLines in the two together. The refusal names the field.
func validateIssueLines(closes, refs []int64) error {
	for _, f := range []struct {
		name string
		nums []int64
	}{{"closes", closes}, {"refs", refs}} {
		for _, n := range f.nums {
			if n < 1 {
				return fmt.Errorf("%s: %d is not a positive integer: an issue number is 1 or more", f.name, n)
			}
		}
	}
	for _, n := range closes {
		for _, m := range refs {
			if n == m {
				return fmt.Errorf("refs: issue %d is also in closes: a number is in one list only", n)
			}
		}
	}
	if len(closes)+len(refs) > maxIssueLines {
		return fmt.Errorf("closes and refs: %d numbers, at most %d in the two lists together", len(closes)+len(refs), maxIssueLines)
	}
	return nil
}

// parseIssueLines reads a tasks.closes or tasks.refs column; the '[]'
// default, or a value that is not a JSON array, reads as none.
func parseIssueLines(raw string) []int64 {
	var nums []int64
	if json.Unmarshal([]byte(raw), &nums) != nil || len(nums) == 0 {
		return nil
	}
	return nums
}

// issueLinesJSON is the tasks.closes or tasks.refs column for a
// validated list: a JSON array, '[]' for none.
func issueLinesJSON(nums []int64) string {
	if len(nums) == 0 {
		return "[]"
	}
	b, err := json.Marshal(nums)
	if err != nil {
		return "[]"
	}
	return string(b)
}
