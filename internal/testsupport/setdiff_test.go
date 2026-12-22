package testsupport

import (
	"slices"
	"testing"
)

func TestSetDiff(t *testing.T) {
	for _, tc := range []struct {
		name           string
		got, want      []string
		missing, extra []string
	}{
		{
			name:    "one name missing",
			got:     []string{"a", "c"},
			want:    []string{"a", "b", "c"},
			missing: []string{"b"},
			extra:   []string{},
		},
		{
			name:    "one unknown name extra",
			got:     []string{"a", "b", "c", "z"},
			want:    []string{"a", "b", "c"},
			missing: []string{},
			extra:   []string{"z"},
		},
		{
			name:    "same-length swap",
			got:     []string{"a", "x"},
			want:    []string{"a", "b"},
			missing: []string{"b"},
			extra:   []string{"x"},
		},
		{
			name:    "wanted name twice in got",
			got:     []string{"a", "b", "a"},
			want:    []string{"a", "b"},
			missing: []string{},
			extra:   []string{"a"},
		},
		{
			name:    "same names in another order",
			got:     []string{"c", "a", "b"},
			want:    []string{"a", "b", "c"},
			missing: []string{},
			extra:   []string{},
		},
		{
			name:    "empty inputs",
			got:     nil,
			want:    nil,
			missing: []string{},
			extra:   []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Clone(tc.got)
			want := slices.Clone(tc.want)
			missing, extra := SetDiff(got, want)
			if !slices.Equal(missing, tc.missing) || !slices.Equal(extra, tc.extra) {
				t.Errorf("SetDiff(%v, %v) = (%v, %v); want (%v, %v)", tc.got, tc.want, missing, extra, tc.missing, tc.extra)
			}
			if !slices.Equal(got, tc.got) || !slices.Equal(want, tc.want) {
				t.Errorf("SetDiff changed its inputs: got %v, want %v", got, want)
			}
		})
	}
}
