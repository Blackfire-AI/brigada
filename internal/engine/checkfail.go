package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// The failing tests of a failed check (§5.5): the runner reads them from
// the whole output, of which the result otherwise carries only the tail.
// The output is untrusted data and may name any number of tests with names
// of any length, so everything taken from it is bounded.
const (
	// checkFailureNames is how many names are carried.
	checkFailureNames = 20
	// checkFailureNameBytes is the most bytes one carried name keeps.
	checkFailureNameBytes = 100
	// checkFailureExcerpts is how many failures carry an excerpt, and
	// checkFailureExcerptLines and checkFailureExcerptBytes bound one.
	checkFailureExcerpts     = 3
	checkFailureExcerptLines = 10
	checkFailureExcerptBytes = 500
	// checkFailureAddedBytes is the most the failing tests add to a fix
	// round's feedback ahead of the output tail, however many tests fail.
	checkFailureAddedBytes = 4 << 10
	// checkFailureLineBytes bounds the one line that names them in an
	// event: under noteBound, so some output still follows it.
	checkFailureLineBytes = 250
)

// CheckFailures is what a failed check's whole output says failed: the
// check result's and the land record's optional field. Names is sorted
// and capped; Total and Digest are of the full set, so two sets that
// differ only in names left out are still told apart.
type CheckFailures struct {
	Names    []string       `json:"names,omitempty"`
	Total    int            `json:"total,omitempty"`
	Digest   string         `json:"digest,omitempty"`
	Excerpts []CheckExcerpt `json:"excerpts,omitempty"`
}

// CheckExcerpt is the lines that follow one failing test's line.
type CheckExcerpt struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// ExtractCheckFailures reads the failing tests from a failed check's whole
// output; nil when it names none. It is for a failed check alone: a
// passing one may print the same lines.
func ExtractCheckFailures(output string) *CheckFailures {
	// Each invalid byte becomes U+FFFD, as the result's JSON makes it,
	// so the bounds hold after the round trip.
	output = string([]rune(output))
	names := failingTestNames(output)
	if len(names) == 0 {
		return nil
	}
	f := &CheckFailures{Total: len(names), Digest: namesDigest(names), Excerpts: failureExcerpts(output)}
	for _, n := range names[:min(len(names), checkFailureNames)] {
		f.Names = append(f.Names, cutRune(n, checkFailureNameBytes))
	}
	return f
}

// namesDigest identifies a full set of names, given sorted and deduplicated.
func namesDigest(names []string) string {
	sum := sha256.Sum256([]byte(strings.Join(names, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// failingName returns the test name a line reports as failed, or "".
func failingName(line string) string {
	for _, re := range loopFailNames {
		if m := re.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

// failureExcerpts takes, in the output's order, the lines following the
// first failures that have any: up to the next failure or the end of the
// package.
func failureExcerpts(output string) []CheckExcerpt {
	var out []CheckExcerpt
	seen := map[string]bool{}
	name, text, lines := "", "", 0
	flush := func() {
		if name != "" && strings.TrimSpace(text) != "" && !seen[name] {
			seen[name] = true
			out = append(out, CheckExcerpt{
				Name: cutRune(name, checkFailureNameBytes),
				Text: cutRune(strings.TrimRight(text, "\n"), checkFailureExcerptBytes),
			})
		}
		name, text, lines = "", "", 0
	}
	for rest := output; rest != "" && len(out) < checkFailureExcerpts; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		switch n := failingName(line); {
		case n != "":
			flush()
			name = n
		case line == "FAIL" || strings.HasPrefix(line, "FAIL\t") || strings.HasPrefix(line, "ok "):
			flush()
		case name != "" && lines < checkFailureExcerptLines && len(text) < checkFailureExcerptBytes:
			text += cutRune(line, checkFailureExcerptBytes) + "\n"
			lines++
		}
	}
	if len(out) < checkFailureExcerpts {
		flush()
	}
	return out
}

// line names the failing tests in at most limit bytes, saying how many
// are left out; "" when there are none. The first name is always there,
// cut if it must be.
func (f *CheckFailures) line(limit int) string {
	if f == nil || len(f.Names) == 0 {
		return ""
	}
	const head, room = "failing tests: ", len(" (+9999999999 more)")
	s, shown := head, 0
	for _, n := range f.Names {
		n = oneLine(n, checkFailureNameBytes)
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		if len(s)+len(sep)+len(n)+room > limit {
			if shown > 0 {
				break
			}
			n = cutRune(n, max(limit-len(head)-room, 0))
		}
		s += sep + n
		shown++
	}
	if left := max(f.Total, len(f.Names)) - shown; left > 0 {
		s += " (+" + strconv.Itoa(left) + " more)"
	}
	return s
}

// feedback is the part a fix round's feedback gets ahead of the output
// tail when the whole output names failing tests the tail does not: the
// names, then the lines after the first ones, in at most
// checkFailureAddedBytes. "" when the tail names them all. The bounds are
// applied here too, whatever the runner sent.
func (f *CheckFailures) feedback(tail string) string {
	if f == nil || len(f.Names) == 0 {
		return ""
	}
	if names := failingTestNames(tail); len(names) > 0 && namesDigest(names) == f.Digest {
		return ""
	}
	const (
		footer = "\nThe end of the output:\n"
		// room is kept for the footer and the line that counts the
		// names left out.
		room = 100
	)
	s, shown := "Failing tests named in the whole output:\n", 0
	for _, n := range f.Names[:min(len(f.Names), checkFailureNames)] {
		line := "- " + cutRune(n, checkFailureNameBytes) + "\n"
		if len(s)+len(line)+room > checkFailureAddedBytes {
			break
		}
		s += line
		shown++
	}
	if left := max(f.Total, len(f.Names)) - shown; left > 0 {
		s += "(" + strconv.Itoa(left) + " more failing tests not listed)\n"
	}
	for _, x := range f.Excerpts[:min(len(f.Excerpts), checkFailureExcerpts)] {
		block := "\nThe lines after " + cutRune(x.Name, checkFailureNameBytes) + ":\n" +
			cutRune(x.Text, checkFailureExcerptBytes) + "\n"
		if len(s)+len(block)+len(footer) <= checkFailureAddedBytes {
			s += block
		}
	}
	return s + footer
}

// outcomeFingerprint names one failed check's failure for loop detection
// (§5.6): the set of failing tests of the whole output when the runner
// sent it, else of the tail — the same digest, so results with and without
// it compare — else checkFingerprint's hash of the tail.
func outcomeFingerprint(co checkOutcome) string {
	if co.Failures != nil && co.Failures.Digest != "" {
		return "names:" + co.Failures.Digest
	}
	if names := failingTestNames(co.Output); len(names) > 0 {
		return "names:" + namesDigest(names)
	}
	return checkFingerprint(co.Output)
}
