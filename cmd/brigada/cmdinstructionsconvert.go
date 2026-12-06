package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/mattn/go-isatty"
)

// runInstructionsConvert is `brigada instructions convert <role>` (§5.9
// 'Converting a full copy'): a role on base: none whose file came from a
// default becomes a rules file on base: default. It works on the files of
// the repository, as `instructions diff` does, and writes nothing until the
// user confirms.
func runInstructionsConvert(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("instructions convert",
		"brigada instructions convert [--yes] <role>",
		"Turn a role's full copy of a shipped default into a rules file on base: default: the lines you added become the rules, the default lines you changed or removed are listed, and instructions_base is set to default. Roles: "+strings.Join(engine.RoleKeys, ", ")+". Nothing is written until you confirm.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	yes := fs.Bool("yes", false, "write without asking, for a run with no terminal")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if len(fs.Args()) != 1 {
		return usagef(stderr, "usage: brigada instructions convert [--yes] <role>; roles %s", strings.Join(engine.RoleKeys, ", "))
	}
	role := fs.Args()[0]
	if !slices.Contains(engine.RoleKeys, role) {
		return usagef(stderr, "unknown role %q; want one of: %s", role, strings.Join(engine.RoleKeys, ", "))
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(stderr, err)
	}
	root, err := gitRoot(cwd)
	if err != nil {
		return fail(stderr, err)
	}
	terminal := false
	if f, ok := projectStdin.(*os.File); ok {
		terminal = isatty.IsTerminal(f.Fd())
	}
	return convertRole(root, role, *yes, bufio.NewReader(projectStdin), terminal, stdout, stderr)
}

// convertRole plans the conversion, prints it, and writes it only on an
// explicit yes: --yes, or a "y" typed at a terminal. A no, an EOF and a
// non-terminal without --yes write nothing.
func convertRole(root, role string, yes bool, in *bufio.Reader, terminal bool, stdout, stderr io.Writer) int {
	t, err := resolveGuidance(root, role)
	if err != nil {
		return fail(stderr, err)
	}
	if t.rules {
		return fail(stderr, fmt.Errorf("role %s is already on base: default; its file %s holds only your rules", role, t.rel))
	}
	if err := wiringSafePath(root, t.rel); err != nil {
		return fail(stderr, err)
	}
	path := filepath.Join(root, filepath.FromSlash(t.rel))
	if err := initSafeFile(path); err != nil {
		return fail(stderr, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(stderr, fmt.Errorf("read %s: %w; nothing to convert", t.rel, err))
	}
	// The decision is engine.RoleConvertible's, the one status's hint uses;
	// the lookups below only say why it refused and fetch the base text.
	version, digest, yours, generated := splitGenerated(string(data), false)
	var base, baseVersion string
	if !engine.RoleConvertible(role, string(data)) {
		if !generated {
			return fail(stderr, fmt.Errorf("%s has no brigada header, so the default it came from is unknown; nothing is converted (brigada instructions diff %s compares it with the current default)", t.rel, role))
		}
		_, _, err := archivedDefault(t, role, version, digest)
		return fail(stderr, fmt.Errorf("%s: no base found: %v; nothing is converted", t.rel, err))
	}
	base, baseVersion, err = archivedDefault(t, role, version, digest)
	if err != nil {
		return fail(stderr, fmt.Errorf("%s: no base found: %v; nothing is converted", t.rel, err))
	}
	cfgPath := filepath.Join(root, filepath.FromSlash(engine.ProjectConfigPath))
	cfgContent, err := os.ReadFile(cfgPath)
	if err != nil {
		return fail(stderr, fmt.Errorf("read %s: %w; brigada init writes it", engine.ProjectConfigPath, err))
	}
	nextCfg, err := engine.ProjectConfigSetRoleBase(cfgContent, role, engine.InstructionsBaseDefault)
	if err != nil {
		return fail(stderr, err)
	}

	baseLines, yourLines := splitDiffLines([]byte(base)), splitDiffLines([]byte(yours))
	match := lcsMatch(baseLines, yourLines)
	kept := make([]bool, len(yourLines))
	for _, j := range match {
		if j >= 0 {
			kept[j] = true
		}
	}
	// A line the project added that the binary's current default already
	// carries needs no rule: the base brings it.
	current := map[string]bool{}
	for _, l := range splitDiffLines([]byte(t.text)) {
		if strings.TrimSpace(l) != "" {
			current[l] = true
		}
	}
	var added []string
	inCurrent := 0
	for j, l := range yourLines {
		switch {
		case kept[j]:
		case current[l]:
			inCurrent++
		default:
			added = append(added, l)
		}
	}
	rules := strings.Trim(strings.Join(added, "\n"), "\n")

	fmt.Fprintf(stdout, "%s (role %s, generated from the default of version %s; this is version %s)\n", t.rel, role, baseVersion, brigadaVersion())
	changed := 0
	for i, l := range baseLines {
		if match[i] >= 0 {
			continue
		}
		if changed == 0 {
			fmt.Fprintln(stdout, "default lines you changed or removed; a rules file only adds, so restate each one that still matters as a rule, or drop it:")
		}
		changed++
		fmt.Fprintf(stdout, "  default line %d: %s\n", i+1, l)
	}
	if changed == 0 {
		fmt.Fprintln(stdout, "no default line changed or removed")
	}
	if rules == "" {
		fmt.Fprintln(stdout, "no line added: the file becomes an empty rules file")
	} else {
		fmt.Fprintf(stdout, "%d line(s) you added become the rules:\n", len(added))
		for _, l := range strings.Split(rules, "\n") {
			fmt.Fprintf(stdout, "  + %s\n", l)
		}
	}
	if inCurrent > 0 {
		fmt.Fprintf(stdout, "%d line(s) you added are already in the current default and need no rule\n", inCurrent)
	}
	if baseVersion != brigadaVersion() {
		fmt.Fprintf(stdout, "on base: default the role gets the default of version %s, which differs from version %s's it was copied from\n", brigadaVersion(), baseVersion)
	}
	fmt.Fprintf(stdout, "would write:\n  %s: instructions_base.%s = default\n  %s: the rules above\n", engine.ProjectConfigPath, role, t.rel)

	switch {
	case yes:
	case !terminal:
		fmt.Fprintln(stdout, "not a terminal and no --yes: nothing written")
		return 1
	default:
		fmt.Fprint(stdout, "Write these? [y/N] ")
		answer, _ := in.ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(stdout, "nothing written")
			return 1
		}
	}

	// The role key first, then the file; a failed file write puts
	// project.yaml back, so the role never ends on the base with its old
	// full copy, nor on rules alone without a base.
	if err := initSafeFile(cfgPath); err != nil {
		return fail(stderr, err)
	}
	if err := writeInitFile(cfgPath, cfgContent, nextCfg, true); err != nil {
		return fail(stderr, err)
	}
	next := generatedRoleFile(rulesFileText(role))
	if rules != "" {
		// Your text now, not a generated file: no header, so remove keeps it.
		next = rulesFileText(role) + rules + "\n"
	}
	if err := writeInitFile(path, data, []byte(next), true); err != nil {
		if rerr := writeInitFile(cfgPath, nextCfg, cfgContent, true); rerr != nil {
			return fail(stderr, fmt.Errorf("%w; and restoring %s failed: %v", err, engine.ProjectConfigPath, rerr))
		}
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "%s is a rules file on base: default; brigada project import applies it\n", t.rel)
	return 0
}
