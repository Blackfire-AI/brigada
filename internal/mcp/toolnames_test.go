package mcp

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/bridge"
)

// nameDiffs lists every difference between two lists of tool names, the
// table's first and the leaf's second, in set and in order: each name one
// list has and the other lacks, then each place their orders part, then a
// difference in length. Equal lists give none.
func nameDiffs(table, leaf []string) []string {
	var diffs []string
	for _, name := range table {
		if !slices.Contains(leaf, name) {
			diffs = append(diffs, "the table names "+name+", which the leaf list does not")
		}
	}
	for _, name := range leaf {
		if !slices.Contains(table, name) {
			diffs = append(diffs, "the leaf list names "+name+", which the table does not")
		}
	}
	for i := 0; i < min(len(table), len(leaf)); i++ {
		if table[i] != leaf[i] {
			diffs = append(diffs, fmt.Sprintf("at place %d the table names %s and the leaf list %s", i, table[i], leaf[i]))
		}
	}
	if len(table) != len(leaf) {
		diffs = append(diffs, fmt.Sprintf("the table names %d tools and the leaf list %d", len(table), len(leaf)))
	}
	return diffs
}

// TestToolNamesTiedToBridge keeps the bridge's tool table and the leaf
// list the adapters read (internal/bridge) in step: a foreman's allow
// list is built from the leaf, while tools/list answers from the table,
// so a name in one and not the other is a tool the foreman cannot call
// or an allow rule that matches nothing. The check itself is proven on
// constructed slices, in each direction it can fail. No engine starts:
// the comparison reads two slices.
func TestToolNamesTiedToBridge(t *testing.T) {
	if diffs := nameDiffs(ToolNames(), bridge.ToolNames()); len(diffs) > 0 {
		t.Errorf("the table's tool names and the leaf's differ:\n%s", strings.Join(diffs, "\n"))
	}

	for _, tc := range []struct {
		name        string
		table, leaf []string
		want        []string
	}{
		{
			name:  "the same names in the same order",
			table: []string{"plan_create", "answer", "status"},
			leaf:  []string{"plan_create", "answer", "status"},
		},
		{
			name:  "a table name missing from the leaf list",
			table: []string{"plan_create", "answer", "status"},
			leaf:  []string{"plan_create", "status"},
			want: []string{
				"the table names answer, which the leaf list does not",
				"at place 1 the table names answer and the leaf list status",
				"the table names 3 tools and the leaf list 2",
			},
		},
		{
			name:  "a leaf name missing from the table",
			table: []string{"plan_create", "status"},
			leaf:  []string{"plan_create", "answer", "status"},
			want: []string{
				"the leaf list names answer, which the table does not",
				"at place 1 the table names status and the leaf list answer",
				"the table names 2 tools and the leaf list 3",
			},
		},
		{
			name:  "a same-length typo",
			table: []string{"plan_create", "answer", "status"},
			leaf:  []string{"plan_create", "answers", "status"},
			want: []string{
				"the table names answer, which the leaf list does not",
				"the leaf list names answers, which the table does not",
				"at place 1 the table names answer and the leaf list answers",
			},
		},
		{
			name:  "a different order",
			table: []string{"plan_create", "answer", "status"},
			leaf:  []string{"answer", "status", "plan_create"},
			want: []string{
				"at place 0 the table names plan_create and the leaf list answer",
				"at place 1 the table names answer and the leaf list status",
				"at place 2 the table names status and the leaf list plan_create",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nameDiffs(tc.table, tc.leaf); !slices.Equal(got, tc.want) {
				t.Errorf("nameDiffs(%v, %v) =\n%s\nwant\n%s", tc.table, tc.leaf,
					strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}
