package engine

import (
	"database/sql"
	"errors"
	"fmt"
)

// The verdicts of §14.4's precedence for one role file or skill an import
// or a status compares with a text a landed retro stored.
const (
	// RetroUnchanged: the file holds the stored retro text.
	RetroUnchanged = "unchanged"
	// RetroBehind: the file holds the text the retro replaced, in a
	// working copy whose HEAD lacks the retro's commit. An import changes
	// nothing and says `behind retro <commit>`.
	RetroBehind = "behind"
	// RetroEdit: any other file, applied as a changed file is.
	RetroEdit = "edit"
)

// RetroPrecedence is §14.4's rule for one file over a text a landed retro
// stored: stored is the stored text's digest, replaced the digest of the
// text the retro replaced (empty for a skill the retro added, which no file
// matches), file the digest of the working copy's file, and hasCommit
// whether the working copy's HEAD has the retro's commit among its
// ancestors — what the client asks git, a commit it cannot find counting
// as absent.
func RetroPrecedence(stored, replaced, file string, hasCommit bool) string {
	switch {
	case file == stored:
		return RetroUnchanged
	case replaced != "" && file == replaced && !hasCommit:
		return RetroBehind
	}
	return RetroEdit
}

// RetroAncestors is the client's answer, per retro commit the store
// names, to whether the working copy's HEAD has it among its ancestors
// (§14.4). A commit it does not name counts as absent, so a client that
// sends none never undoes a retro with a file that has not pulled it.
type RetroAncestors map[string]bool

// Has reports whether the client found commit among HEAD's ancestors.
func (a RetroAncestors) Has(commit string) bool { return a[commit] }

// RetroBehindItem is one role file or skill an import left alone because
// the working copy is behind the retro that stored its text (§14.4): Key
// names it as the import's other lines do (instructions.<role>,
// skill.<name>), Commit is the retro's landed commit.
type RetroBehindItem struct {
	Key    string `json:"key"`
	Commit string `json:"commit"`
}

// retroReplacedLine is how an import names the retro text a changed file
// replaces (§14.4): the source with its commit, cut as §13.1 shows it,
// and the text's size and digest.
func retroReplacedLine(commit, text string) string {
	if len(commit) > 12 {
		commit = commit[:12]
	}
	return fmt.Sprintf("retro %s %s", commit, instructionsSummary(text))
}

// storedRetroRolesTx reads the project's role rows a landed retro stored,
// keyed by role; none when the repo has no project yet. A row holds the
// project's rules alone, never a base (§5.9), so its digest compares with
// the role file's as the file holds them, whatever the role's base.
func storedRetroRolesTx(tx *sql.Tx, repoURL string) (map[string]RoleInstruction, error) {
	var project int64
	err := lookupProjectTx(tx, repoURL, "id", &project)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	out := map[string]RoleInstruction{}
	for _, role := range RoleKeys {
		ri, err := roleInstructionTx(tx, project, "", role)
		if err != nil {
			return nil, err
		}
		if ri.Source == SourceRetro {
			ri.Digest = instructionsDigest(ri.Text)
			out[role] = ri
		}
	}
	return out, nil
}
