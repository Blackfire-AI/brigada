package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/defaults"
	"github.com/Blackfire-AI/brigada/internal/engine"
	buildversion "github.com/Blackfire-AI/brigada/internal/version"
	"github.com/Blackfire-AI/brigada/skills"
)

var instructionsCommands = map[string]command{
	"convert": {name: "convert", description: "Turn a full copy of a default role file into a rules file on base: default.", run: runInstructionsConvert},
	"diff":    {name: "diff", description: "Compare a role or skill file with the defaults it came from and the new ones.", run: runInstructionsDiff},
	"show":    {name: "show", description: "Print a role's effective text: its base with version and digest, then the project's rules.", run: runInstructionsShow},
}

// runInstructions is the instructions command's dispatch (§5.9).
func runInstructions(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return dispatch(ctx, args, stdout, stderr, "instructions", "usage: brigada instructions convert [--yes] <role> | diff <role|skill> | show [role]", "convert, diff or show", instructionsCommands)
}

// guidanceNames lists the names `instructions diff` and `init --take-default`
// take, for a usage error.
func guidanceNames() string {
	return "roles " + strings.Join(engine.RoleKeys, ", ") + "; skills " + strings.Join(defaults.Skills, ", ") + "; the operator skill " + operatorSkillName
}

// operatorSkillName is the operator's Agent Skill (§4): the skills CLI
// installs it and owns the copy, so `instructions diff` only reads it and
// `init --take-default` writes nothing for it.
const operatorSkillName = "brigada-operator"

// operatorSkillPaths are where the skills CLI installs the operator skill,
// project-local first, then the user's own (-g). Reading follows the
// CLI's symlink; nothing is ever written there.
func operatorSkillPaths(root string) []string {
	var paths []string
	for _, dir := range []string{".claude", ".agents"} {
		paths = append(paths, filepath.Join(root, dir, "skills", operatorSkillName, "SKILL.md"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, dir := range []string{".claude", ".agents"} {
			paths = append(paths, filepath.Join(home, dir, "skills", operatorSkillName, "SKILL.md"))
		}
	}
	return paths
}

// operatorSkillRef is the skills CLI's source for this binary's operator
// skill: pinned to its release tag, or the default branch for a build
// that is not a release.
func operatorSkillRef() string {
	v := brigadaVersion()
	if v == "" || strings.ContainsAny(v, "-+ ") || !strings.Contains(v, ".") {
		return "Blackfire-AI/brigada"
	}
	return "Blackfire-AI/brigada@v" + strings.TrimPrefix(v, "v")
}

// runOperatorSkillDiff is `brigada instructions diff brigada-operator`:
// the first installed copy found against the skill this binary ships, a
// two-way diff, since an installed skill carries no generation header.
// With no copy installed it shows the shipped skill whole and how to
// install it. It reads only.
func runOperatorSkillDiff(root string, stdout io.Writer) int {
	for _, path := range operatorSkillPaths(root) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		fmt.Fprintf(stdout, "%s (skill %s, installed by the skills CLI; brigada only reads it)\n", path, operatorSkillName)
		fmt.Fprintf(stdout, "two-way diff against the skill version %s ships; npx skills add %s --skill %s takes it\n\n", brigadaVersion(), operatorSkillRef(), operatorSkillName)
		printTextDiff(stdout, "your installed copy", "shipped skill (version "+brigadaVersion()+")", string(data), skills.Operator)
		return 0
	}
	fmt.Fprintf(stdout, "skill %s is not installed here or in your home; install it with npx skills add %s --skill %s\n\n", operatorSkillName, operatorSkillRef(), operatorSkillName)
	printTextDiff(stdout, "not installed", "shipped skill (version "+brigadaVersion()+")", "", skills.Operator)
	return 0
}

// printOperatorTakeDefault is `brigada init --take-default
// brigada-operator`: brigada never writes the installed skill, so it
// says how the skills CLI takes this version's text.
func printOperatorTakeDefault(stdout io.Writer) int {
	fmt.Fprintf(stdout, "%s: the skills CLI installs this skill and owns the copy, so brigada writes nothing.\n", operatorSkillName)
	source := "the skill version " + brigadaVersion() + " ships with"
	if !strings.Contains(operatorSkillRef(), "@") {
		source = "the skill on the default branch (this build is not a release)"
	}
	fmt.Fprintf(stdout, "Take %s:\n  npx skills add %s --skill %s\n", source, operatorSkillRef(), operatorSkillName)
	fmt.Fprintf(stdout, "or the newest with npx skills update; brigada instructions diff %s shows the change.\n", operatorSkillName)
	return 0
}

// resolveGuidance finds the generated file a role or skill name stands for
// in the repository at root: its path under project.yaml (the default path
// when the file does not name one) and its current default text.
func resolveGuidance(root, name string) (guidanceTarget, error) {
	var cfg engine.ProjectConfig
	if content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(engine.ProjectConfigPath))); err == nil {
		if cfg, err = engine.ParseProjectConfig(content); err != nil {
			return guidanceTarget{}, err
		}
	}
	for _, role := range engine.RoleKeys {
		if role != name {
			continue
		}
		text, err := defaults.LiveRoleText(role)
		if err != nil {
			return guidanceTarget{}, err
		}
		rel, ok := cfg.RoleFiles[role]
		switch {
		case ok:
		case role == engine.RoleWorker && cfg.InstructionsFile != "":
			rel = cfg.InstructionsFile
		default:
			rel = engine.DefaultRoleFile(role)
		}
		if cfg.InstructionsBase[role] == engine.InstructionsBaseDefault {
			return guidanceTarget{rel: rel, text: rulesFileText(role), what: "rules for " + role + " (on base: default)", name: role, rules: true}, nil
		}
		return guidanceTarget{rel: rel, text: text, what: "role " + role, name: role}, nil
	}
	for _, skill := range defaults.Skills {
		if skill != name {
			continue
		}
		text, err := defaults.LiveSkillText(skill)
		if err != nil {
			return guidanceTarget{}, err
		}
		dir := cfg.SkillsDir
		if dir == "" {
			dir = engine.DefaultSkillsDir
		}
		return guidanceTarget{rel: dir + "/" + skill + "/SKILL.md", text: text, skill: true, what: "skill " + skill, name: skill}, nil
	}
	return guidanceTarget{}, fmt.Errorf("unknown role or skill %q; want one of: %s", name, guidanceNames())
}

// archivedDefault is the exact text a file was generated from: the archive
// directory the header's version names, its text verified against the
// header's digest; else the archived text of that role or skill whose
// digest is the header's, from any version (an untagged build's version
// names no directory). The error says why no base can be had.
func archivedDefault(t guidanceTarget, name, version, digest string) (text, found string, err error) {
	if !t.skill {
		return engine.ArchivedRoleDefault(name, version, digest)
	}
	file := "skills/" + name + "/SKILL.md"
	text, err = defaults.ArchiveText(version, file)
	if err == nil && defaults.Digest(text) == digest {
		return text, version, nil
	}
	if text, found, ok := defaults.FindByDigest(file, digest); ok {
		return text, found, nil
	}
	if err != nil {
		return "", "", fmt.Errorf("the header names version %s, which this brigada does not ship, and no shipped text has its digest", version)
	}
	return "", "", fmt.Errorf("the header's digest does not match version %s's shipped text, nor any other shipped text", version)
}

// runInstructionsDiff is `brigada instructions diff <role|skill>` (§5.9):
// one three-way diff of the project's file, the default it was generated
// from (found in the archive by the version in its header, else by the
// header's digest) and the new default, so your edits and brigada's change
// read together. A header whose default cannot be found, or no header at
// all, falls back to a two-way diff of the file against the new default and
// says why.
func runInstructionsDiff(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("instructions diff",
		"brigada instructions diff <role|skill>",
		"Compare a role or skill file with the default it was generated from and with the new default. Roles: "+strings.Join(engine.RoleKeys, ", ")+". Skills: "+strings.Join(defaults.Skills, ", ")+". "+operatorSkillName+": the installed operator skill against the one this brigada ships.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) != 1 {
		return usagef(stderr, "usage: brigada instructions diff <role|skill>; %s", guidanceNames())
	}
	name := fs.Args()[0]
	cwd, err := os.Getwd()
	if err != nil {
		return fail(stderr, err)
	}
	root, err := gitRoot(cwd)
	if err != nil {
		return fail(stderr, err)
	}
	if name == operatorSkillName {
		return runOperatorSkillDiff(root, stdout)
	}
	t, err := resolveGuidance(root, name)
	if err != nil {
		if strings.HasPrefix(err.Error(), "unknown role or skill") {
			return usagef(stderr, "%v", err)
		}
		return fail(stderr, err)
	}
	if err := wiringSafePath(root, t.rel); err != nil {
		return fail(stderr, err)
	}
	if t.rules {
		fmt.Fprintf(stdout, "%s (%s)\nrole %s is on base: default: the file holds only your rules, and a new default reaches the role through the base, so there is nothing to diff; brigada instructions show %s prints the effective text\n", t.rel, t.what, name, name)
		return 0
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(t.rel)))
	if err != nil {
		return fail(stderr, fmt.Errorf("read %s: %w; brigada init writes it", t.rel, err))
	}
	version, digest, yours, generated := splitGenerated(string(data), t.skill)
	fmt.Fprintf(stdout, "%s (%s)\n", t.rel, t.what)
	var reason string
	var base, baseVersion string
	if !generated {
		reason = "the file has no brigada header, so what it was generated from is unknown"
	} else if base, baseVersion, err = archivedDefault(t, name, version, digest); err != nil {
		reason = err.Error()
	}
	if reason != "" {
		fmt.Fprintf(stdout, "two-way diff, because %s\n", reason)
		fmt.Fprintf(stdout, "current default is from version %s\n\n", brigadaVersion())
		printTextDiff(stdout, "your file", "new default", yours, t.text)
		return 0
	}
	fmt.Fprintf(stdout, "generated by version %s; this is version %s\n\n", version, brigadaVersion())
	printThreeWayDiff(stdout, "your file", "generated default (version "+baseVersion+")", "new default (version "+brigadaVersion()+")", yours, base, t.text)
	return 0
}

func brigadaVersion() string { return buildversion.String() }

// printThreeWayDiff prints one diff3-style diff of yours against base and
// theirs: each region that differs shows your lines, the base's and the
// new default's, so your edits and the default's change read together.
func printThreeWayDiff(w io.Writer, yoursName, baseName, theirsName, yours, base, theirs string) {
	fmt.Fprintf(w, "three-way diff: %s, %s, %s\n", yoursName, baseName, theirsName)
	lines := diff3(splitDiffLines([]byte(base)), splitDiffLines([]byte(yours)), splitDiffLines([]byte(theirs)), yoursName, baseName, theirsName, 2)
	if len(lines) == 0 {
		fmt.Fprintln(w, "(no differences)")
		return
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// lcsMatch maps each line of a to the line of b it pairs with in a
// longest common subsequence, -1 for a line with no pair.
func lcsMatch(a, b []string) []int {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	match := make([]int, n)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			match[i] = j
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			match[i] = -1
			i++
		default:
			j++
		}
	}
	for ; i < n; i++ {
		match[i] = -1
	}
	return match
}

// diff3 is a three-way line diff in diff3 style. Lines all three texts
// share print as context; every other region prints as
//
//	<<<<<<< yours
//	||||||| base
//	=======
//	>>>>>>> theirs
//
// with the three versions of the region. Empty when the texts agree.
func diff3(base, yours, theirs []string, yoursName, baseName, theirsName string, ctx int) []string {
	my, mt := lcsMatch(base, yours), lcsMatch(base, theirs)
	var all []string
	var changed []bool
	push := func(s string, c bool) { all = append(all, s); changed = append(changed, c) }
	i, y, t := 0, 0, 0
	for i <= len(base) {
		k := i
		for k < len(base) && (my[k] < 0 || mt[k] < 0) {
			k++
		}
		ye, te := len(yours), len(theirs)
		if k < len(base) {
			ye, te = my[k], mt[k]
		}
		by, bb, bt := yours[y:ye], base[i:k], theirs[t:te]
		if slicesEqual(by, bb) && slicesEqual(bb, bt) {
			for _, l := range bb {
				push("  "+l, false)
			}
		} else {
			push("<<<<<<< "+yoursName, true)
			for _, l := range by {
				push(l, true)
			}
			push("||||||| "+baseName, true)
			for _, l := range bb {
				push(l, true)
			}
			push("=======", true)
			for _, l := range bt {
				push(l, true)
			}
			push(">>>>>>> "+theirsName, true)
		}
		if k == len(base) {
			break
		}
		push("  "+base[k], false)
		i, y, t = k+1, ye+1, te+1
	}
	return withContext(all, changed, ctx)
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// printTextDiff prints a line diff of a against b under a heading naming
// both, or says they are the same.
func printTextDiff(w io.Writer, from, to, a, b string) {
	fmt.Fprintf(w, "--- %s\n+++ %s\n", from, to)
	lines := lineDiff(splitDiffLines([]byte(a)), splitDiffLines([]byte(b)), 2)
	if len(lines) == 0 {
		fmt.Fprintln(w, "(no differences)")
		return
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// lineDiff is a longest-common-subsequence diff of two line lists: removed
// lines "-", added "+", with ctx lines of context around each change and
// "..." where unchanged lines are left out. Empty when nothing differs.
func lineDiff(a, b []string, ctx int) []string {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var all []string
	changed := []bool{}
	push := func(s string, c bool) { all = append(all, s); changed = append(changed, c) }
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			push("  "+a[i], false)
			i++
			j++
		case j < m && (i == n || lcs[i][j+1] >= lcs[i+1][j]):
			push("+ "+b[j], true)
			j++
		default:
			push("- "+a[i], true)
			i++
		}
	}
	return withContext(all, changed, ctx)
}

// withContext keeps the changed lines with ctx lines around them and "..."
// where unchanged lines are left out. Empty when nothing changed.
func withContext(all []string, changed []bool, ctx int) []string {
	keep := make([]bool, len(all))
	differs := false
	for k, c := range changed {
		if !c {
			continue
		}
		differs = true
		for d := -ctx; d <= ctx; d++ {
			if k+d >= 0 && k+d < len(all) {
				keep[k+d] = true
			}
		}
	}
	if !differs {
		return nil
	}
	var out []string
	gap := false
	for k, l := range all {
		if !keep[k] {
			gap = true
			continue
		}
		if gap && len(out) > 0 {
			out = append(out, "  ...")
		}
		gap = false
		out = append(out, l)
	}
	return out
}

// restoreRoleKey puts a role's key back into the repository's
// project.yaml when the instructions map does not carry it (§5.9), so a
// file `--take-default` restores is configured again. The worker on the
// instructions_file alias, a key already present and a repository with
// no readable project.yaml keep what they have.
func restoreRoleKey(root, role string) (bool, error) {
	path := filepath.Join(root, filepath.FromSlash(engine.ProjectConfigPath))
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	cfg, err := engine.ParseProjectConfig(content)
	if err != nil {
		// A file init did not write is not take-default's to fix.
		return false, nil
	}
	if _, ok := cfg.RoleFiles[role]; ok {
		return false, nil
	}
	if role == engine.RoleWorker && cfg.InstructionsFile != "" {
		return false, nil // the alias is the worker's key (§5.9)
	}
	if err := initSafeFile(path); err != nil {
		return false, err
	}
	next, err := engine.ProjectConfigRoleKey(content, role)
	if err != nil {
		return false, err
	}
	if err := writeInitFile(path, content, next, true); err != nil {
		return false, err
	}
	return true, nil
}

// runTakeDefault is `brigada init --take-default <role|skill>` (§5.9): the
// file is reset to the new default under a fresh header, whatever was in
// it. A role whose key project.yaml's instructions map does not carry
// gets the key back at its default path, so the restored file is
// configured again; the worker on the instructions_file alias keeps that
// alias. It touches the one file and the map's one line, and no engine:
// `brigada project import` applies it.
func runTakeDefault(stdout, stderr io.Writer, name string) int {
	if name == operatorSkillName {
		return printOperatorTakeDefault(stdout)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(stderr, err)
	}
	root, err := gitRoot(cwd)
	if err != nil {
		return fail(stderr, err)
	}
	t, err := resolveGuidance(root, name)
	if err != nil {
		if strings.HasPrefix(err.Error(), "unknown role or skill") {
			return usagef(stderr, "--take-default: %v", err)
		}
		return fail(stderr, err)
	}
	if err := wiringSafePath(root, t.rel); err != nil {
		return fail(stderr, err)
	}
	// A role left not configured gets its key back beside the file, so
	// the restore reaches the import (§5.9).
	if !t.skill {
		added, err := restoreRoleKey(root, t.name)
		if err != nil {
			return fail(stderr, err)
		}
		if added {
			fmt.Fprintf(stdout, "%s: instructions.%s key added at the default path\n", engine.ProjectConfigPath, t.name)
		}
	}
	path := filepath.Join(root, filepath.FromSlash(t.rel))
	if err := initSafeFile(path); err != nil {
		return fail(stderr, err)
	}
	old, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return fail(stderr, err)
	}
	next := generatedRoleFile(t.text)
	if t.rules {
		fmt.Fprintf(stdout, "%s: role %s is on base: default, so the file is reset to an empty rules file\n", t.rel, t.name)
	}
	if t.skill {
		next = generatedSkillFile(t.text)
	}
	if exists {
		if string(old) == next {
			fmt.Fprintf(stdout, "%s: already the default of version %s; unchanged\n", t.rel, brigadaVersion())
			return 0
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fail(stderr, err)
	}
	if err := writeInitFile(path, old, []byte(next), exists); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "%s: reset to the default of version %s under a fresh header\nbrigada project import applies it\n", t.rel, brigadaVersion())
	return 0
}

// runInstructionsShow is `brigada instructions show [role]` (§5.9): the
// effective text of one role, or of all four, as the engine holds it for
// this repository's project: the base with its defaults version and digest
// when the role is on base: default, then the project's rules. It asks the
// engine, so it shows what a task created now would run on, not the files
// on disk.
func runInstructionsShow(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("instructions show",
		"brigada instructions show [role]",
		"Print a role's effective text: its base, with the defaults version and digest, then the project's rules. Roles: "+strings.Join(engine.RoleKeys, ", ")+"; no role prints all four.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) > 1 {
		return usagef(stderr, "usage: brigada instructions show [role]; roles %s", strings.Join(engine.RoleKeys, ", "))
	}
	roles := engine.RoleKeys
	if len(fs.Args()) == 1 {
		name := fs.Args()[0]
		if !slices.Contains(engine.RoleKeys, name) {
			return usagef(stderr, "unknown role %q; want one of: %s", name, strings.Join(engine.RoleKeys, ", "))
		}
		roles = []string{name}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(stderr, err)
	}
	repo, err := gitOriginURL(cwd)
	if err != nil {
		return fail(stderr, err)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "client", false, stderr)
	if code != 0 {
		return code
	}
	got, err := client.ProjectSettings(ctx, repo)
	var se *api.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return fail(stderr, fmt.Errorf("no project for repo %s; run brigada project import first", repo))
	}
	if err != nil {
		return fail(stderr, err)
	}
	st, err := client.ProjectReader(got.ProjectID).StatusWithInstructions(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	for i, role := range roles {
		for _, r := range st.RoleInstructions {
			if r.ProjectID != got.ProjectID || r.Role != role {
				continue
			}
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			printRoleShow(stdout, r)
		}
	}
	return 0
}

// printRoleShow prints one role's effective text in its two layers.
func printRoleShow(stdout io.Writer, r engine.StatusRoleInstructions) {
	fmt.Fprintf(stdout, "== %s: %s%s ==\n", r.Role, strings.TrimSuffix(api.BaseSummary(r), ", "), rulesState(r))
	if r.Base == engine.InstructionsBaseDefault {
		fmt.Fprintf(stdout, "-- base (default %s, sha256 %s, %d bytes) --\n%s\n", r.BaseVersion, r.BaseDigest, r.BaseBytes, strings.TrimSuffix(r.BaseText, "\n"))
	}
	if r.State == engine.RoleStateFile {
		fmt.Fprintf(stdout, "-- rules (%d bytes, sha256 %s) --\n%s\n", r.Bytes, r.Digest, strings.TrimSuffix(r.RulesText, "\n"))
	}
}

// rulesState words the state of a role's rules after its base.
func rulesState(r engine.StatusRoleInstructions) string {
	if r.State == engine.RoleStateFile {
		return ""
	}
	return "; rules " + r.State
}
