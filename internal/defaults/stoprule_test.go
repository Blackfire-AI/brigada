package defaults

import (
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/bridge"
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

// TestIssueRules pins the foreman rules on issue numbers (defaults 1.10.0,
// design §4.1 and §14.1) and that the archived 1.9.0 text carries none.
func TestIssueRules(t *testing.T) {
	phrases := []string{
		"Issue numbers go in a task's `closes` and `refs` fields, never in spec text, unless the project's instructions say otherwise",
		"once a call was refused because `require_issue` is on, or when the project's instructions say every change needs an issue",
		"every implement task names its change's issue, in `refs` or `closes`, or as the exact commit line the refusal shows (task field `commit_lines`)",
		"is not planned until it has an issue: report it to the requester, or ask user with `ask_user`",
		"Do what the refusal says, never retry the same plan unchanged, never invent a number",
		"a `spec` and maybe `refs`",
		"under the issue rule it names an issue, in `refs` or as the exact `Refs` commit line, never `closes`",
	}
	flatOf := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ArchiveRoleText("1.9.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range phrases {
		if !strings.Contains(flatOf(live), p) {
			t.Errorf("foreman text lacks %q", p)
		}
		if strings.Contains(flatOf(old), p) {
			t.Errorf("1.9.0 foreman text carries %q", p)
		}
	}
	if strings.Contains(flatOf(live), "takes only a `spec`") || strings.Contains(flatOf(live), "and only a spec") {
		t.Error("foreman text still says a retro takes only a spec")
	}
	if n := strings.Count(flatOf(live), "`require_issue`"); n != 1 {
		t.Errorf("the trigger is stated %d times, want once", n)
	}
}

// TestContinueRules pins the foreman rules on a continued task (defaults
// 1.11.0, design §6.1) and that the archived 1.10.0 text carries none.
func TestContinueRules(t *testing.T) {
	phrases := []string{
		"(only claude resumes; else fresh)",
		"Continued task's spec stands alone, never cites session (`as you found`, `its answer is in your session`)",
		"put earlier findings in it or name file holding them, above all after `answer` task (no branch)",
	}
	flatOf := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ArchiveRoleText("1.10.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range phrases {
		if !strings.Contains(flatOf(live), p) {
			t.Errorf("foreman text lacks %q", p)
		}
		if strings.Contains(flatOf(old), p) {
			t.Errorf("1.10.0 foreman text carries %q", p)
		}
	}
}

// TestForemanToolList pins the defaults 1.14.0 foreman text, which names every
// tool the bridge offers; the archived 1.13.0 text lacks five of them.
func TestForemanToolList(t *testing.T) {
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ArchiveRoleText("1.13.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	list := func(text string) string {
		_, rest, ok := strings.Cut(text, "## You act through brigada's tools")
		if !ok {
			t.Fatal("foreman text has no tools section")
		}
		section, _, _ := strings.Cut(rest, "\n## ")
		return section
	}
	for _, name := range bridge.ToolNames() {
		if !strings.Contains(list(live), "`"+name+"`") {
			t.Errorf("foreman.md does not name the tool %q", name)
		}
	}
	for _, name := range []string{"task_commit_message", "task_wait", "result_read", "retro_mark", "retro_decline"} {
		if strings.Contains(list(old), "`"+name+"`") {
			t.Errorf("the 1.13.0 tool list names %q; older versions never change", name)
		}
	}
}

// TestGivenNoteRules pins the defaults 1.13.0 foreman rule on given notes:
// an automatic restart repeats the notes already given, an empty note
// withdraws them but keeps a worker's question and its answer, and the
// foreman's own task_restart starts clean. The half-rule it expands stays;
// the archived 1.12.0 text carries none of the new rule.
func TestGivenNoteRules(t *testing.T) {
	phrases := []string{
		"replaces pending note, empty clears it",
		"Automatic restart carries notes already given, so need not repeat them",
		"empty note withdraws those too, but answers to worker's question stay",
		"Own `task_restart` starts clean: repeat notes that still count in it",
	}
	flatOf := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	live, err := LiveRoleText("foreman")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ArchiveRoleText("1.12.0", "foreman")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range phrases {
		if !strings.Contains(flatOf(live), p) {
			t.Errorf("foreman text lacks %q", p)
		}
	}
	for _, p := range phrases[1:] {
		if strings.Contains(flatOf(old), p) {
			t.Errorf("1.12.0 foreman text carries %q", p)
		}
	}
}
