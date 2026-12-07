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
		"`plan_create` holding one task with `retro` set",
		"`retro_decline` with a reason",
		"`retro_lapsed`",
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

// TestSharedHostRules pins the defaults 1.7.0 rules: the foreman gives a
// reason with every cancel and splits heavy tasks; the worker leaves the full
// whole-suite and race runs to the runner; the changelog rule yields to a project that plans
// changelog entries as their own tasks, for the worker and the reviewer alike.
func TestSharedHostRules(t *testing.T) {
	cases := map[string][]string{
		"foreman": {
			"Give reason with every cancel",
			"Split heavy task too, until each piece fits size guide",
		},
		"worker": {
			"not whole test suite or race suite: runner runs task's check on your files",
			"Add changelog entry unless project or task says changelog entries are own tasks",
		},
		"reviewer": {
			"not a miss where project plans changelog entries as own tasks",
		},
	}
	for role, phrases := range cases {
		text, err := LiveRoleText(role)
		if err != nil {
			t.Fatal(err)
		}
		flat := strings.Join(strings.Fields(text), " ")
		old, err := ArchiveRoleText("1.6.0", role)
		if err != nil {
			t.Fatal(err)
		}
		oldFlat := strings.Join(strings.Fields(old), " ")
		for _, p := range phrases {
			if !strings.Contains(flat, p) {
				t.Errorf("%s.md does not carry %q", role, p)
			}
			if strings.Contains(oldFlat, p) {
				t.Errorf("archived 1.6.0 %s.md carries %q", role, p)
			}
		}
	}
}

// TestRetroMarkRules pins the defaults 1.9.0 foreman rules (design §14.1,
// §14.5): when to mark a task for a retro, and what to do with a retro's
// outside findings. The 1.8.0 text carries neither.
func TestRetroMarkRules(t *testing.T) {
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ArchiveRoleText("1.8.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	archived, err := ArchiveRoleText(Version, "foreman")
	if err != nil {
		t.Fatal(err)
	}
	if archived != live {
		t.Errorf("archived %s foreman.md differs from the live text", Version)
	}
	flat := strings.Join(strings.Fields(live), " ")
	oldFlat := strings.Join(strings.Fields(old), " ")
	for _, p := range []string{
		"Mark a task with `retro_mark` and a reason for a discovery or pattern that shows the texts",
		"Never mark for a one-off fact",
		"stays the within-plan path",
		"outside findings",
		"Report them to the user",
		"Plan work only for what the project's repository can fix",
	} {
		if !strings.Contains(flat, p) {
			t.Errorf("foreman.md does not carry %q", p)
		}
		if strings.Contains(oldFlat, p) {
			t.Errorf("archived 1.8.0 foreman.md carries %q", p)
		}
	}
}
