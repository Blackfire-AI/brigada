package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// localProjectFile reads the working directory's .brigada/project.yaml, if
// there is one that parses: the repo root and its config. The digests the
// client reports come from currentFileDigests, the same ones the import
// computes (§5.9, §5.10).
func localProjectFile() (string, engine.ProjectConfig, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return "", engine.ProjectConfig{}, false
	}
	root, err := gitRoot(dir)
	if err != nil {
		return "", engine.ProjectConfig{}, false
	}
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(engine.ProjectConfigPath)))
	if err != nil {
		return "", engine.ProjectConfig{}, false
	}
	cfg, err := engine.ParseProjectConfig(content)
	if err != nil {
		return "", engine.ProjectConfig{}, false
	}
	return root, cfg, true
}

// commitName is what a stored retro commit must look like before the
// client hands it to git: hex, never an option or a revision expression.
var commitName = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// gitHasCommit reports whether the working copy at root has commit among
// HEAD's ancestors (§14.4). A commit git cannot find, or any other
// failure, counts as absent.
func gitHasCommit(root, commit string) bool {
	if !commitName.MatchString(commit) {
		return false
	}
	return exec.Command("git", "-C", root, "merge-base", "--is-ancestor", commit, "HEAD").Run() == nil
}

// retroAncestors asks git, for every retro commit the project's stored
// role texts and skills name, whether the working copy at root has it
// (§14.4). Nil when the engine has no such project or cannot say, so
// every commit counts as absent and an import never undoes a retro.
func retroAncestors(ctx context.Context, client *api.Client, repo, root string) engine.RetroAncestors {
	got, err := client.ProjectSettings(ctx, repo)
	if err != nil || got.ProjectID == 0 {
		return nil
	}
	st, err := client.StatusWithFileDigests(ctx, got.ProjectID, api.FileDigests{})
	if err != nil {
		return nil
	}
	out := engine.RetroAncestors{}
	ask := func(project int64, source, commit string) {
		if project != got.ProjectID || source != engine.SourceRetro {
			return
		}
		if _, ok := out[commit]; !ok {
			out[commit] = gitHasCommit(root, commit)
		}
	}
	for _, r := range st.RoleInstructions {
		ask(r.ProjectID, r.Source, r.RetroCommit)
	}
	for _, s := range st.Skills {
		ask(s.ProjectID, s.Source, s.RetroCommit)
	}
	return out
}

// guidanceStatus is the project's status with the working copy's file
// digests (§5.9, §5.10) and §14.4's precedence applied: a file behind a
// landed retro shows `behind retro <commit>` in place of changed since
// import, git answering for the retro's commit in the working copy at
// root.
func guidanceStatus(ctx context.Context, client *api.Client, root string, project int64, d api.FileDigests) (api.Status, error) {
	st, err := client.StatusWithFileDigests(ctx, project, d)
	if err != nil {
		return st, err
	}
	engine.MarkBehindRetro(st.RoleInstructions, st.Skills, project, d.Roles, d.Skills, func(commit string) bool {
		return root != "" && gitHasCommit(root, commit)
	})
	return st, nil
}

// skillDelta compares the skills on disk with the imported ones: the names
// added to the skills directory and removed from it since the import —
// the named skills_dir, or the default when the file names none and it
// exists. A changed skill is the engine's comparison of digests, not
// this one. ok is false when the directory cannot be read, so nothing is
// called removed by mistake. A skill a retro added that the working copy
// lacks without the retro's commit is behind the retro, not removed
// (§14.4).
func skillDelta(st api.Status, project int64, cfg engine.ProjectConfig, root string) (added, removed []string, err error) {
	dir := effectiveSkillsDir(root, cfg)
	if dir == "" {
		return nil, nil, nil
	}
	disk, err := readSkills(root, dir)
	if err != nil {
		return nil, nil, err
	}
	onDisk := map[string]bool{}
	for _, s := range disk {
		onDisk[s.Name] = true
	}
	imported := map[string]bool{}
	for _, s := range st.Skills {
		if s.ProjectID != project {
			continue
		}
		imported[s.Name] = true
		// A skill a retro added that a working copy without the retro's
		// commit lacks is behind the retro, not removed (§14.4).
		if !onDisk[s.Name] && !s.BehindRetro {
			removed = append(removed, s.Name)
		}
	}
	for name := range onDisk {
		if !imported[name] {
			added = append(added, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed, nil
}

// guidanceChangeLines words every role file and skill that differs from the
// last import (§5.9, §5.10): changed, added or removed, or behind a landed
// retro whose commit the working copy lacks (§14.4). Nothing stored
// changes until the next explicit import.
func guidanceChangeLines(st api.Status, project int64, cfg engine.ProjectConfig, root string) []string {
	var lines []string
	for _, r := range st.RoleInstructions {
		switch {
		case r.ProjectID != project:
		case r.BehindRetro:
			lines = append(lines, fmt.Sprintf("instructions.%s %s: %s; the working copy lacks its commit and an import keeps the retro's text", r.Role, cfg.RoleFiles[r.Role], api.BehindRetro(r.RetroCommit)))
		case r.ChangedSinceImport != nil && *r.ChangedSinceImport:
			lines = append(lines, fmt.Sprintf("instructions.%s %s: changed since the last import; brigada project import applies it", r.Role, cfg.RoleFiles[r.Role]))
		}
	}
	for _, s := range st.Skills {
		switch {
		case s.ProjectID != project:
		case s.BehindRetro:
			lines = append(lines, fmt.Sprintf("skill %s: %s; the working copy lacks its commit and an import keeps the retro's text", s.Name, api.BehindRetro(s.RetroCommit)))
		case s.ChangedSinceImport != nil && *s.ChangedSinceImport:
			lines = append(lines, fmt.Sprintf("skill %s: changed since the last import; brigada project import applies it", s.Name))
		}
	}
	added, removed, err := skillDelta(st, project, cfg, root)
	if err != nil {
		return append(lines, fmt.Sprintf("skills_dir %s: %v", effectiveSkillsDir(root, cfg), err))
	}
	for _, n := range added {
		lines = append(lines, fmt.Sprintf("skill %s: added since the last import; brigada project import applies it", n))
	}
	for _, n := range removed {
		lines = append(lines, fmt.Sprintf("skill %s: removed since the last import; brigada project import applies it", n))
	}
	return lines
}

// printGuidance is `project show`'s per-role block and skills list
// (§5.9): each role's state, file, size, digest, the version its default
// was generated from, whether it was edited, and whether its file changed
// since import; then each imported skill and what changed on disk. The
// comparisons need the working directory's project.yaml and say nothing
// without it.
func printGuidance(ctx context.Context, client *api.Client, stdout io.Writer, project int64) {
	if project == 0 {
		return
	}
	root, cfg, hasCfg := localProjectFile()
	var d api.FileDigests
	if hasCfg {
		d = currentFileDigests(root, cfg)
	}
	st, err := guidanceStatus(ctx, client, root, project, d)
	if err != nil {
		return
	}
	for _, r := range st.RoleInstructions {
		if r.ProjectID != project {
			continue
		}
		file := "none"
		if p, ok := cfg.RoleFiles[r.Role]; ok {
			file = p
		}
		line := fmt.Sprintf("instructions.%s: %s, file %s", r.Role, r.State, file)
		if r.State == "file" {
			line += fmt.Sprintf(", %d bytes, sha256 %s", r.Bytes, r.Digest)
		}
		line += api.RetroSource(r.Source, r.RetroCommit)
		if r.GeneratedFrom != "" {
			line += ", generated from " + r.GeneratedFrom
		}
		if r.Edited != nil {
			line += fmt.Sprintf(", edited %t", *r.Edited)
		}
		if r.Convert {
			line += ", convert: brigada instructions convert " + r.Role
		}
		switch {
		case r.BehindRetro:
			line += ", " + api.BehindRetro(r.RetroCommit)
		case r.ChangedSinceImport != nil:
			line += fmt.Sprintf(", changed since import %t", *r.ChangedSinceImport)
		}
		fmt.Fprintln(stdout, line)
	}
	skills := 0
	for _, s := range st.Skills {
		if s.ProjectID != project {
			continue
		}
		skills++
		line := fmt.Sprintf("skill %s: %s, sha256 %s", s.Name, s.Description, s.Digest)
		line += api.RetroSource(s.Source, s.RetroCommit)
		switch {
		case s.BehindRetro:
			line += ", " + api.BehindRetro(s.RetroCommit)
		case s.ChangedSinceImport != nil:
			line += fmt.Sprintf(", changed since import %t", *s.ChangedSinceImport)
		}
		fmt.Fprintln(stdout, line)
	}
	if skills == 0 {
		fmt.Fprintln(stdout, "skills: none imported")
	}
	if hasCfg {
		added, removed, err := skillDelta(st, project, cfg, root)
		if err == nil {
			for _, n := range added {
				fmt.Fprintf(stdout, "skill %s: added since the last import\n", n)
			}
			for _, n := range removed {
				fmt.Fprintf(stdout, "skill %s: removed since the last import\n", n)
			}
		}
	}
}
