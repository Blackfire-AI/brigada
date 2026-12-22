package defaults

import "testing"

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.0", "1.10.0", -1},
		{"1.10.0", "1.9.0", 1},
		{"1.2", "1.2.0", -1}, // equal as numbers: text order breaks the tie
		{"1.2.0", "1.2.0", 0},
		{"abc", "0.0.1", -1},
		{"abc", "abd", -1},
		{"1.2.x", "1.0.0", -1},
		{"1.99999999999999999999999.0", "1.0.0", -1}, // too large to parse
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
