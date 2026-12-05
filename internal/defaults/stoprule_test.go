package defaults

import (
	"strings"
	"testing"
)

// TestMissingSectionRules pins the issue #129 rules in the default role
// texts: the worker stops and asks when a cited section is missing, and
// the foreman treats that question as blocking. Phrases are matched
// across line wraps.
func TestMissingSectionRules(t *testing.T) {
	cases := map[string][]string{
		"worker": {
			"cannot find that section",
			"end with `needs_help`",
			"Name the missing section and the base ref and commit you read",
			"Do not guess what the section says and never write it yourself",
		},
		"foreman": {
			"names a missing cited section is blocking",
			"Fix the base or the spec, or ask the user, before the task continues",
			`never answer "continue without it"`,
		},
	}
	for role, phrases := range cases {
		text, err := LiveRoleText(role)
		if err != nil {
			t.Fatal(err)
		}
		flat := strings.Join(strings.Fields(text), " ")
		for _, p := range phrases {
			if !strings.Contains(flat, p) {
				t.Errorf("%s.md does not carry %q", role, p)
			}
		}
	}
}

// TestRetroOfferRule pins the foreman paragraph on answering a retro offer
// (added in defaults 1.5.0, design §14.1) and that older versions do not carry it.
func TestRetroOfferRule(t *testing.T) {
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(live), " ")
	for _, want := range []string{
		"## Retro offers",
		"`plan_create` holding one task with `retro` set, or do nothing",
		"lapses at the next plan's close",
		"names no check, deps, skills, extra repositories or tool grants",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("foreman text lacks %q", want)
		}
	}
	old, err := ArchiveRoleText("1.4.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(old, "retro") {
		t.Error("the 1.4.0 foreman text mentions a retro; older versions never change")
	}
}
