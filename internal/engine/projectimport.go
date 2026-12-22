package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// ImportProject is one whole import (§13.1): the project.yaml's settings
// — skills_dir included — the worker file's text as the instructions
// setting, every other role file the nested instructions map names (a
// key the file dropped moves its role to not configured), and the skills
// under skills_dir, all in one store transaction. A refusal or an error
// at any step rolls the whole import back and every previous value stays
// in effect (§5.9: an import is one step, never a half-applied one); the
// API reports the error as it does a config refusal alone. A local
// override that keeps its text is not a refusal: the conflict is
// reported in the result and the rest of the import commits.
//
// instructions is the worker file's text, read by the client from
// instructions_file or the nested map's worker entry — whichever the file
// names, and roles[worker] stands in when only the map names it. roles
// holds each other role's file text. skills, when not nil, replaces the
// project's set; an empty set drops them all.
func (e *Engine) ImportProject(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, skills *[]Skill, accept bool) (ImportResult, error) {
	return e.ImportProjectRetro(ctx, repoURL, content, instructions, roles, skills, accept, nil)
}

// ImportProjectRetro is ImportProject with the client's answer on the
// retro commits the store names (§14.4): per role file and skill whose
// stored text a landed retro wrote, a file holding that text is
// unchanged and keeps it; a file holding the text the retro replaced, in
// a working copy that lacks the retro's commit (ancestors), is behind
// the retro, changes nothing and is listed in the result's Behind; any
// other file is an edit and applies, the result naming the retro text it
// replaces. A nil ancestors counts every commit absent.
func (e *Engine) ImportProjectRetro(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, skills *[]Skill, accept bool, ancestors RetroAncestors) (ImportResult, error) {
	return e.ImportProjectHeaders(ctx, repoURL, content, instructions, roles, nil, skills, accept, ancestors)
}

// ImportProjectHeaders is ImportProjectRetro with the brigada header each
// role file carried (headers, by role, the worker's included), stripped
// from its text by the client: the import records each on its role's row,
// and a role in roles or the worker's instructions with no entry records
// none. A nil headers is an older client's import.
func (e *Engine) ImportProjectHeaders(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, headers map[string]RoleHeader, skills *[]Skill, accept bool, ancestors RetroAncestors) (ImportResult, error) {
	if repoURL == "" {
		return ImportResult{}, fmt.Errorf("%w: repo URL is required (product §5 rule 4: repos are addressed by URL)", ErrInvalidSetting)
	}
	branch, err := createBranch(ctx, ErrInvalidSetting)
	if err != nil {
		return ImportResult{}, err
	}
	for _, role := range RoleKeys {
		if text, ok := roles[role]; ok {
			if err := ValidateRoleText(role, text); err != nil {
				return ImportResult{}, err
			}
		}
	}
	for role := range roles {
		if err := ValidateRoleText(role, ""); err != nil {
			return ImportResult{}, err
		}
	}
	var skillTexts []Skill
	var skillNames []string
	if skills != nil {
		var err error
		skillTexts, skillNames, err = validateSkills(*skills)
		if err != nil {
			return ImportResult{}, err
		}
	}
	// The worker's file is the instructions setting (§5.9): its text
	// rides the project.yaml import itself, so the setting and the
	// worker row stay one text.
	if text, ok := roles[RoleWorker]; ok && instructions == nil {
		instructions = &text
	}
	imp, err := parseProjectImport(repoURL, content, instructions)
	if err != nil {
		return ImportResult{}, err
	}
	var res ImportResult
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		retroRoles, err := storedRetroRolesTx(tx, repoURL)
		if err != nil {
			return err
		}
		// The worker's text rides the settings (§5.9); a worker row a
		// retro wrote stays when its file is unchanged or behind.
		imp := imp
		var workerVerdict string
		worker, workerRetro := retroRoles[RoleWorker]
		if workerRetro && instructions != nil {
			workerVerdict = RetroPrecedence(worker.Digest, worker.ReplacedDigest, instructionsDigest(*instructions), ancestors.Has(worker.RetroCommit))
			imp.keepWorkerRow = workerVerdict != RetroEdit
		}
		res, err = e.importProjectConfigTx(tx, repoURL, branch, imp, accept)
		if err != nil {
			return fmt.Errorf("import the project configuration of %s: %w", RedactRepoURL(repoURL), err)
		}
		if res.NeedsConfirm {
			// Nothing is written before the user accepts the replacement;
			// the caller repeats the import with accept set.
			return nil
		}
		switch workerVerdict {
		case RetroBehind:
			res.Behind = append(res.Behind, RetroBehindItem{Key: configKeyInstructions + "." + RoleWorker, Commit: worker.RetroCommit})
		case RetroEdit:
			key := imp.workerKey
			if key == configKeyInstructionsFile {
				key = SettingInstructions
			}
			named := false
			for i := range res.Applied {
				if res.Applied[i].Key == key {
					res.Applied[i].Old = retroReplacedLine(worker.RetroCommit, worker.Text)
					named = true
				}
			}
			if !named {
				res.Applied = append(res.Applied, ConfigChange{Key: key, Old: retroReplacedLine(worker.RetroCommit, worker.Text), New: instructionsSummary(*instructions)})
			}
		}
		configured := map[string]bool{}
		for role := range roles {
			configured[role] = true
		}
		removals, err := e.unimportRoleFilesTx(tx, repoURL, configured)
		if err != nil {
			if errors.Is(err, ErrInvalidSetting) {
				return err
			}
			return fmt.Errorf("unimport the role instructions of %s: %w", RedactRepoURL(repoURL), err)
		}
		for _, rm := range removals {
			// A role whose key the file dropped moves to not
			// configured; a local override under it keeps its text
			// and shows as the conflict (§5.9).
			if rm.Kept != nil {
				res.Conflicts = append(res.Conflicts, rm.Change())
			} else {
				res.Applied = append(res.Applied, rm.Change())
			}
		}
		for _, role := range RoleKeys {
			text, ok := roles[role]
			if !ok || role == RoleWorker {
				continue
			}
			retro, isRetro := retroRoles[role]
			verdict := ""
			if isRetro {
				verdict = RetroPrecedence(retro.Digest, retro.ReplacedDigest, instructionsDigest(text), ancestors.Has(retro.RetroCommit))
			}
			switch verdict {
			case RetroUnchanged:
				continue
			case RetroBehind:
				res.Behind = append(res.Behind, RetroBehindItem{Key: configKeyInstructions + "." + role, Commit: retro.RetroCommit})
				continue
			}
			kept, err := e.importRoleFileTx(tx, repoURL, imp.canon, branch, role, text)
			switch {
			case errors.Is(err, ErrRoleTextKept):
				// The local text stays; the conflict shows both texts (§5.9).
				old := "local override"
				if kept != nil {
					old = kept.Text
				}
				res.Conflicts = append(res.Conflicts, ConfigChange{Key: "instructions." + role, Old: strconv.Quote(old), New: strconv.Quote(text)})
			case errors.Is(err, ErrInvalidSetting):
				return err
			case err != nil:
				return fmt.Errorf("import the %s instructions of the project of %s: %w", role, RedactRepoURL(repoURL), err)
			case verdict == RetroEdit:
				res.Applied = append(res.Applied, ConfigChange{Key: configKeyInstructions + "." + role, Old: retroReplacedLine(retro.RetroCommit, retro.Text), New: instructionsSummary(text)})
			}
		}
		sent := map[string]bool{}
		for role := range roles {
			sent[role] = true
		}
		if instructions != nil {
			sent[RoleWorker] = true
		}
		if err := recordRoleHeadersTx(tx, repoURL, sent, headers); err != nil {
			return err
		}
		// Where each role's text came from (§14.3): the files a retro
		// may edit are named from it.
		files := map[string]string{}
		for role, p := range imp.cfg.RoleFiles {
			files[role] = p
		}
		if imp.cfg.InstructionsFile != "" {
			files[RoleWorker] = imp.cfg.InstructionsFile
		}
		if err := recordRoleFilesTx(tx, repoURL, files); err != nil {
			return err
		}
		if skills != nil {
			applied, behind, err := e.importSkillsTx(tx, repoURL, branch, skillTexts, skillNames, ancestors)
			if err != nil {
				if errors.Is(err, ErrInvalidSetting) {
					return err
				}
				return fmt.Errorf("import the skills of the project of %s: %w", RedactRepoURL(repoURL), err)
			}
			res.Applied = append(res.Applied, applied...)
			res.Behind = append(res.Behind, behind...)
		}
		return nil
	})
	if err != nil {
		return ImportResult{}, err
	}
	return res, nil
}
