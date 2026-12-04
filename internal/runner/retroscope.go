package runner

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A retro edits only its listed files (§14.3): the role files and the
// pattern <skills_dir>/*/SKILL.md the engine names in the grant. Before
// the project's check, a retro work or fix job's branch is held to them —
// the scope check — and at the landing each retro member's squashed
// commit is held to them again — the path check. .brigada/project.yaml is
// never listed, whatever the list says, so neither check lets a retro
// change what decides whether work is good. Both read the paths with
// --no-renames, so a rename names its source path as well as its
// destination.

// outsideListed returns the paths of changed that are not listed files,
// in their order: a path is listed when it is one of listed or matches
// one as a pattern (a pattern's * never crosses a /), and never when it
// is the project file.
func outsideListed(changed, listed []string) []string {
	var out []string
	for _, p := range changed {
		if p == engine.ProjectConfigPath || !isListed(p, listed) {
			out = append(out, p)
		}
	}
	return out
}

// isListed reports whether p is one of listed, by name or by pattern.
func isListed(p string, listed []string) bool {
	for _, l := range listed {
		if p == l {
			return true
		}
		if ok, err := path.Match(l, p); err == nil && ok {
			return true
		}
	}
	return false
}

// scopeRule is the rule a refusal names (§14.3).
const scopeRule = "a retro changes only its listed files: the role files and <skills_dir>/*/SKILL.md, never .brigada/project.yaml"

// scopeRefusal words a refusal of the paths outside the listed files,
// naming each path and the rule.
func scopeRefusal(outside []string) string {
	return fmt.Sprintf("the retro changes %d path(s) outside its listed files: %s (%s)",
		len(outside), strings.Join(outside, ", "), scopeRule)
}

// splitNames splits git's -z name output.
func splitNames(out string) []string {
	var names []string
	for _, n := range strings.Split(out, "\x00") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// scopePassed is the line a passing scope check puts ahead of the
// project's check output, so the check result the reviewer gets includes
// the scope check's (§14.2).
const scopePassed = "retro scope check: passed, every path the branch changes is a listed file\n"

// retroScopeCheck is the scope check of a retro work or fix job (§14.3):
// every path the branch changes against its base, a rename as both its
// sides, must be a listed file. A failure is a failed check whose output
// names the paths and the rule. err is git failing to list the paths.
func (r *jobRun) retroScopeCheck(ctx context.Context, ws *workspace) (CheckResult, error) {
	if r.grant.BaseRef == "" {
		return CheckResult{}, fmt.Errorf("no base ref to diff the retro's paths from")
	}
	out, err := ws.git(ctx, "-C", ws.dir, "diff", "--name-only", "--no-renames", "-z", r.grant.BaseRef+"...HEAD")
	if err != nil {
		return CheckResult{}, trimCmdError(out, err)
	}
	outside := outsideListed(splitNames(string(out)), r.grant.RetroFiles)
	if len(outside) == 0 {
		return CheckResult{Output: scopePassed, Log: scopePassed}, nil
	}
	text := "retro scope check: " + scopeRefusal(outside) + "\n"
	return CheckResult{ExitCode: 1, Output: text, Log: text}, nil
}

// withScope puts a passing scope check's line ahead of the project's
// check result, the line kept whole and the check's tail cut to make room
// within the result's bound.
func withScope(scope, check CheckResult) CheckResult {
	check.Output = scope.Output + tailOf(check.Output, checkTailBytes-len(scope.Output))
	check.Log = scope.Log + check.Log
	return check
}

// landPathCheck is the landing's path check of a retro member (§14.3):
// the paths the squashed commit changes against the commit it was
// squashed onto, a rename as both its sides. The refusal is "" when every
// path is a listed file.
func (r *jobRun) landPathCheck(ctx context.Context, dir, onto, commit string, listed []string) (string, error) {
	out, err := r.landText(ctx, dir, "diff", "--name-only", "--no-renames", "-z", onto, commit)
	if err != nil {
		return "", fmt.Errorf("list the paths of %s: %v", commit, err)
	}
	outside := outsideListed(splitNames(out), listed)
	if len(outside) == 0 {
		return "", nil
	}
	return "the landing's path check refused it: " + scopeRefusal(outside) + "; nothing of it landed", nil
}
