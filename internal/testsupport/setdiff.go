package testsupport

import "slices"

// SetDiff compares got against want as multisets: missing holds every name
// of want that got does not hold, and extra holds every name of got that
// want does not hold plus every extra occurrence of a wanted name. Both are
// sorted and empty when there is none; neither input is changed.
func SetDiff(got, want []string) (missing, extra []string) {
	counts := make(map[string]int, len(got))
	for _, name := range got {
		counts[name]++
	}
	missing = []string{}
	for _, name := range want {
		if counts[name] > 0 {
			counts[name]--
		} else {
			missing = append(missing, name)
		}
	}
	extra = []string{}
	for name, n := range counts {
		for range n {
			extra = append(extra, name)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)
	return missing, extra
}
