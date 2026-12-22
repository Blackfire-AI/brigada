package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// projectCreator is the client of a command whose calls can create the
// project of one repository: they carry the default branch a new project
// records. The command calls created once a call has gone through.
type projectCreator struct {
	*api.Client
	known   bool   // the engine knows the project: no call creates it
	guessed string // the words for a branch that could not be found out
	out     io.Writer
}

// newProjectCreator finds the default branch a project created for repo
// records. It asks the remote only when the engine does not know the
// project: a call on an existing project needs no network, and the engine
// ignores the branch there. dir is the repository's clone, empty when the
// command has to look whether it runs in one; asked is the remote's answer
// when the command already has it, else nil. out gets the words for a
// guess: stderr, or init's own output, where its other warnings stand.
func newProjectCreator(ctx context.Context, client *api.Client, repo, dir string, asked *engine.RemoteBranch, out io.Writer) (*projectCreator, error) {
	c := &projectCreator{Client: client, out: out}
	if _, err := engine.Canonicalize(repo); err != nil {
		// The call itself refuses the URL, in the engine's words.
		return c, nil
	}
	_, known, err := recordedBranch(ctx, client, repo)
	if err != nil {
		return nil, err
	}
	if known {
		c.known = true
		return c, nil
	}
	if asked == nil {
		if dir == "" {
			dir = lookupDir(ctx, repo)
		}
		answer := engine.LookupRemoteBranch(ctx, dir, repo)
		asked = &answer
	}
	if asked.Branch == "" {
		c.guessed = engine.GuessedBranchWords(repo, *asked)
		return c, nil
	}
	c.Client = client.WithDefaultBranch(asked.Branch)
	return c, nil
}

// created says, once, that the new project's default branch is a guess;
// nothing when it is not.
func (c *projectCreator) created() {
	if c.guessed == "" {
		return
	}
	if _, ok := c.out.(initOutput); ok {
		printInitWrapped(c.out, "WARNING: ", "  ", c.guessed)
	} else {
		fmt.Fprintf(c.out, "warning: %s\n", c.guessed)
	}
	c.guessed = ""
}

// recordedBranch reports whether the engine knows repo's project, and the
// default branch it records. The branch is empty for an archived project,
// which the projects list leaves out: registering it again keeps its
// record, so it is not a new one.
func recordedBranch(ctx context.Context, client *api.Client, repo string) (branch string, known bool, err error) {
	projects, err := client.Projects(ctx)
	if err != nil {
		return "", false, err
	}
	for _, p := range projects {
		if sameCanonicalRepo(p.RepoURL, repo) {
			return p.DefaultBranch, true, nil
		}
	}
	if _, err := client.ProjectSettings(ctx, repo); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return "", true, nil
}

// lookupDir is where git asks repo's remote: the working directory when it
// is inside a clone of repo, so that clone's own git configuration applies,
// else the root directory, so the configuration of some other repository
// does not.
func lookupDir(ctx context.Context, repo string) string {
	elsewhere := string(filepath.Separator)
	cwd, err := os.Getwd()
	if err != nil {
		return elsewhere
	}
	remotes, err := listGitRemotes(ctx, cwd)
	if err != nil {
		return elsewhere
	}
	for _, r := range remotes {
		// git shows a URL after its insteadOf rewriting; repo may be the
		// URL as the configuration spells it.
		urls := r.urls
		if out, err := exec.CommandContext(ctx, "git", "-C", cwd, "config", "--get-all", "remote."+r.name+".url").Output(); err == nil {
			urls = append(slices.Clone(urls), strings.Split(strings.TrimSpace(string(out)), "\n")...)
		}
		for _, raw := range urls {
			if s, err := initOriginURL(ctx, raw); err == nil && sameCanonicalRepo(s.canon, repo) {
				return cwd
			}
		}
	}
	return elsewhere
}

// branchPlan is what init's plan knows of a project's default branch, and
// what init in the repository corrects from.
type branchPlan struct {
	line     string               // the plan's line, without a word on a correction
	asked    *engine.RemoteBranch // the remote's answer; nil when none was asked
	known    bool                 // the engine knows the project
	recorded string               // the branch a known project records; empty when that is not known
	up       bool                 // a running engine answered
	corrects bool                 // the plan shows a correction of recorded to asked.Branch
	note     string               // what planCorrection appended to the line
}

// plannedBranch is what init's plan says of a project's default branch.
// client is a running engine's, nil when none runs: init starts none to
// look. asked is the remote's answer, nil when the project's record decides
// and no remote was asked; apply hands it to newProjectCreator, so the
// branch the user confirmed is the one recorded. The line gives no reason
// for a guess: the words that are printed when it is recorded do. It says
// nothing of a correction, which only init in the repository makes
// (planCorrection).
func plannedBranch(ctx context.Context, client *api.Client, repo, dir string) branchPlan {
	var p branchPlan
	if client != nil {
		branch, known, err := recordedBranch(ctx, client, repo)
		p.known, p.recorded, p.up = known, branch, err == nil
		if known {
			p.line = recordedLine(branch)
			return p
		}
	}
	asked := engine.LookupRemoteBranch(ctx, dir, repo)
	p.asked = &asked
	who := "the new project records it"
	if !p.up {
		who = "no engine is running; a new project records it"
	}
	switch {
	case asked.Err != nil:
		p.line = "main (a guess, the remote could not be asked; " + who + ")"
	case asked.Branch == "":
		p.line = "main (a guess, the remote's HEAD names no branch; " + who + ")"
	default:
		p.line = asked.Branch + " (the remote's HEAD names it; " + who + ")"
	}
	return p
}

// recordedLine is the line of a project the engine knows; branch is empty
// when the engine does not say which one it records.
func recordedLine(branch string) string {
	if branch == "" {
		return "the one the project already records"
	}
	return branch + " (recorded for this project)"
}

// planCorrection adds to the line what init in the repository will do about
// a recorded branch the remote does not have (§13.1 step 5). It asks the
// remote about a known project too, and changes nothing.
func (p *branchPlan) planCorrection(ctx context.Context, repo, dir string) {
	if p.up && !p.known {
		return // a new project
	}
	if p.asked == nil {
		asked := engine.LookupRemoteBranch(ctx, dir, repo)
		p.asked = &asked
	}
	promise := "a recorded branch the remote does not have will be corrected to " + p.asked.Branch
	switch {
	case p.recorded != "":
		p.corrects, p.note = checkRecorded(ctx, repo, dir, p.recorded, *p.asked)
	case p.known && p.asked.Branch != "":
		p.note = "the remote's HEAD names " + p.asked.Branch + "; " + promise
	case p.known:
		_, p.note = checkRecorded(ctx, repo, dir, "", *p.asked)
	case p.asked.Branch != "":
		p.note = promise
	}
	if p.note != "" {
		p.line += "; " + p.note
	}
}

// checkRecorded holds a project's recorded default branch against its
// remote. It is corrected only when the remote answers, does not have it,
// and its HEAD names another branch, the one in asked; note says what
// happens and why, and is empty when the two agree. recorded may be empty
// when asked holds no branch.
func checkRecorded(ctx context.Context, repo, dir, recorded string, asked engine.RemoteBranch) (corrects bool, note string) {
	if asked.Err == nil && asked.Branch == "" {
		return false, "nothing is corrected: the remote's HEAD names no branch (a repository with no commits, or a detached HEAD)"
	}
	if asked.Err == nil && asked.Branch == recorded {
		return false, ""
	}
	has, err := false, asked.Err
	if err == nil {
		has, err = engine.LookupRemoteHasBranch(ctx, dir, repo, recorded)
	}
	switch {
	case err != nil:
		return false, "nothing is corrected: the remote could not be asked: " + err.Error()
	case has:
		return false, fmt.Sprintf("nothing is corrected: the remote's HEAD names %s, but the remote has %s too; to land on another branch, set land_target", asked.Branch, recorded)
	}
	return true, fmt.Sprintf("it will be corrected from %s to %s: the remote does not have %s, and its HEAD names %s", recorded, asked.Branch, recorded, asked.Branch)
}

// correct makes the correction the plan showed, or, where the plan could not
// know the recorded branch, the one the record read now asks for. The
// import has run: a removed project is back, and known says whether it
// found the project or created it. The new branch is the plan's; HEAD is
// not asked again. What the plan has said already is not said twice.
func (p *branchPlan) correct(ctx context.Context, client *api.Client, repo, dir string, out io.Writer) error {
	if !p.known || p.recorded != "" && !p.corrects {
		return nil
	}
	recorded, _, err := recordedBranch(ctx, client, repo)
	if err != nil {
		return fmt.Errorf("reading its recorded default branch failed: %w", err)
	}
	switch {
	case recorded == "":
		printInitWrapped(out, "Default branch: ", "  ", recordedLine("")+"; nothing is corrected: the engine does not say which one it is")
		return nil
	case p.recorded != "" && recorded != p.recorded:
		printStaleCorrection(out, recorded)
		return nil
	}
	corrects, note := checkRecorded(ctx, repo, dir, recorded, *p.asked)
	if !corrects {
		if note != "" {
			printInitWrapped(out, "Default branch: ", "  ", recordedLine(recorded)+"; "+note)
		}
		return nil
	}
	return correctRecorded(ctx, client, repo, recorded, p.asked.Branch, out)
}

// correctRecorded asks the engine for the correction and says what came of
// it. An old branch that is no longer the recorded one is no error.
func correctRecorded(ctx context.Context, client *api.Client, repo, from, to string, out io.Writer) error {
	res, err := client.CorrectDefaultBranch(ctx, repo, from, to)
	if err != nil {
		return fmt.Errorf("correcting its default branch from %s to %s failed: %w", from, to, err)
	}
	if !res.Corrected {
		printStaleCorrection(out, res.DefaultBranch)
		return nil
	}
	printInitWrapped(out, "Default branch: ", "  ", fmt.Sprintf("corrected from %s to %s", from, to))
	settings, err := client.ProjectSettings(ctx, repo)
	if err != nil {
		return fmt.Errorf("reading its land_target after the correction failed: %w", err)
	}
	for _, s := range settings.Settings {
		// The setting is the user's: init never rewrites it.
		if s.Key != engine.SettingLandTarget || s.Default || s.Value != from {
			continue
		}
		how := "run `brigada project set land_target=`"
		if s.Source == engine.SourceImported {
			how = "remove it from " + engine.ProjectConfigPath + " and run `brigada project import`"
		}
		printInitWrapped(out, "WARNING: ", "  ", fmt.Sprintf("land_target still names %s, which the remote does not have: the next landing would create %s again from %s; to clear the setting, %s", from, from, to, how))
	}
	return nil
}

func printStaleCorrection(out io.Writer, recorded string) {
	printInitWrapped(out, "Default branch: ", "  ", recorded+" (recorded for this project meanwhile); nothing is corrected")
}
