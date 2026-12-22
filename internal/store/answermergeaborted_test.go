package store

import (
	"slices"
	"testing"
)

func TestAnswerMergeAbortedDefaultsFalse(t *testing.T) {
	f := newFixture(t)
	cols := queryStrings(t, f.db, "SELECT name FROM pragma_table_info('jobs')")
	if !slices.Contains(cols, "answer_merge_aborted") {
		t.Fatalf("jobs has no answer_merge_aborted column: %v", cols)
	}
	if got := queryInt(t, f.db, "SELECT answer_merge_aborted FROM jobs WHERE id = ?", f.job); got != 0 {
		t.Errorf("an ordinary job's answer_merge_aborted = %d, want 0", got)
	}
	exec(t, f.db, "UPDATE jobs SET answer_merge_aborted = 1 WHERE id = ?", f.job)
	if got := queryInt(t, f.db, "SELECT answer_merge_aborted FROM jobs WHERE id = ?", f.job); got != 1 {
		t.Errorf("the answer's merge-aborted flag did not persist: %d", got)
	}
}
