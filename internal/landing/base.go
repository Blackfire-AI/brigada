package landing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/projecturl"
)

// DiffBaseSpec is one task branch and the refs its landing may diff from.
// Names and refs are separate so a caller can fetch into private refs while
// the choice still reads the task's number and landing trailers by branch
// name. BaseTask is zero when BaseName is no task's result branch.
// LandedTipOnPlainBase preserves the land job's treatment of a non-task base;
// the hand-driven command leaves it false except when the base is its target.
type DiffBaseSpec struct {
	Onto                 string
	Target               string
	BranchName           string
	BranchRef            string
	BaseName             string
	BaseRef              string
	BaseTask             int64
	BasePruned           bool
	LandedTipOnPlainBase bool
}

// ChooseDiffBase chooses the start of a task's own diff (§7.1). The returned
// ref is the three-dot diff's start; tree is true when the patch must instead
// be the tree diff from Onto to BranchRef.
func ChooseDiffBase(ctx context.Context, dir string, s DiffBaseSpec) (base string, tree bool, err error) {
	// The task's own diff, base...branch (§7.1). The recorded base can
	// be a dependency's branch, and once that dependency landed as a
	// squash — its branch never joining the target's history — or the
	// task's own branch was rebuilt on the target, the base is no longer
	// an ancestor of the branch: diffed against it, the three-dot diff
	// would start at the stale merge-base and carry every change the
	// target made since, conflicting in files the task never touched. A
	// base the branch no longer sits on gives way to the base the squash
	// lands on, whose merge-base with the branch is the task's own point
	// of departure; a branch still stacked on its dependency's keeps it
	// while the base below (the target, or the waiting stack) lacks the
	// dependency's work. A dependency that has landed — its Brigada-Task
	// trailer on the history the squash lands on — makes the branch's
	// own base stale all the same: the branch may descend from the
	// dependency's old lineage while its tree was rebuilt on that
	// history's content, and the three-dot diff from the stale lineage
	// conflicts in the very files the task touched. The patch is then
	// the tree diff against the base the squash lands on — but only
	// while the branch's tree still contains that base's whole content,
	// for a branch that lacks the base's later changes (another task's
	// landing between the dependency's and this one's) would otherwise
	// carry their reverse; such a branch keeps its three-dot diff, which
	// holds its own change alone. Nor is it taken when a path the
	// dependency's tip changed since that merge-base differs between the
	// branch and the base (branchEncodes): a later landing may have
	// taken the dependency's change out again, and the tree diff would
	// bring it back. A dependency whose landing is in the
	// branch's own history as well as on the history the squash lands on
	// — the conflict round merged the target into the branch after it
	// landed — leaves both choices aside: the three-dot diff from the
	// squash base starts at the target commit the merge took in, so the
	// target's later landings, and what they removed, stay as they are. A
	// landing is recognised by its Brigada-Task trailer for the base's
	// task, its Brigada-Branch trailer naming the base branch with a head
	// the branch descends from, and its commit reachable from the branch
	// and from the squash base; a branch holding the dependency's work
	// through a waiting ref whose commits were made again keeps the choice
	// below.
	base = s.Onto
	inHistory := false
	if s.BaseTask != 0 && s.BaseName != s.Target && s.BaseName != s.BranchName {
		landed, err := LandedInHistory(ctx, dir, s.BaseTask, s.BaseName, s.BranchRef, s.Onto)
		if err != nil {
			return "", false, fmt.Errorf("read the landing of %s in the history of %s: %v", s.BaseName, s.BranchName, err)
		}
		inHistory = landed != ""
	}
	if s.BaseName == s.Target || s.BaseName == s.BranchName {
		base = s.BaseRef
	} else if s.BaseTask == 0 && !s.LandedTipOnPlainBase {
		// A hand landing onto another branch keeps a plain recorded base:
		// the squash base's merge-base could otherwise carry that base's
		// own commits rather than the task's.
		return s.BaseRef, false, nil
	} else if inHistory {
		// The dependency's landing is in the branch's own history and on
		// onto's: the branch merged the target after it, so its merge-base
		// with onto is the target commit the merge took in, and the
		// three-dot diff from onto holds the task's own change alone.
		// Neither the base branch nor its recorded tip is the diff's start
		// then, and the tree diff is not taken.
	} else if s.BasePruned {
		// The pruned base's task landed — its work is on the history the
		// squash lands on — and the landing's Brigada-Branch trailer names
		// the tip the branch had when it landed (§7.1, §13.2). While the
		// task's branch still stacks on that tip, the pruned base's rule
		// holds with the tip in the branch's place: the tree diff when
		// branchEncodes allows it, else the three-dot diff from the tip,
		// which resolves as an ancestor of the branch. A branch rebuilt off
		// the tip diffs against the squash base, as any base the branch no
		// longer descends from does.
		tip, err := LandedBranchHead(ctx, dir, s.BaseTask)
		if err != nil {
			return "", false, fmt.Errorf("read the landed tip of %s: %v", s.BaseName, err)
		}
		if tip != "" && hasCommit(ctx, dir, tip) {
			if stacked, err := isAncestor(ctx, dir, tip, s.BranchRef); err != nil {
				return "", false, fmt.Errorf("compare %s with %s: %v", s.BaseName, s.BranchName, err)
			} else if stacked {
				base = tip
				tree = branchEncodes(ctx, dir, s.Onto, s.BranchRef, base)
			}
		}
	} else if stacked, err := isAncestor(ctx, dir, s.BaseRef, s.BranchRef); err != nil {
		return "", false, fmt.Errorf("compare %s with %s: %v", s.BaseName, s.BranchName, err)
	} else if stacked {
		base = s.BaseRef
		if s.BaseTask != 0 {
			landed, err := Landed(ctx, dir, s.BaseTask)
			if err != nil {
				return "", false, fmt.Errorf("read the landed mark of task %d: %v", s.BaseTask, err)
			}
			tree = landed && branchEncodes(ctx, dir, s.Onto, s.BranchRef, base)
		}
	}
	// A branch that continues a landed task's branch — its history holds
	// the recorded tip that task's landing's Brigada-Branch trailer
	// names, the landing on the history the squash lands on and not on
	// the branch's own — diffs from that tip whatever its base_ref
	// (§7.1): from the land target, the three-dot diff would start below
	// the tip and carry the landed task's changes again, conflicting with
	// its squash in the very lines both touched. The newest such tip
	// replaces the base chosen above when it sits past the point that
	// base's diff starts from, and the pruned base's rule holds with it:
	// the tree diff when branchEncodes allows it, else the three-dot
	// diff from the tip. A branch that descends from no such tip lands as
	// above.
	if !tree {
		tip, err := LandedTip(ctx, dir, s.Onto, s.BranchRef)
		if err != nil {
			return "", false, fmt.Errorf("read the landed tips on %s: %v", s.Onto, err)
		}
		if tip != "" && tip != base {
			past := true
			if mb, err := text(ctx, dir, "merge-base", base, s.BranchRef); err == nil {
				mb = strings.TrimSpace(mb)
				if mb == tip {
					past = false
				} else if past, err = isAncestor(ctx, dir, mb, tip); err != nil {
					return "", false, fmt.Errorf("compare %s with the landed tip %s: %v", base, tip, err)
				}
			}
			if past {
				base = tip
				tree = branchEncodes(ctx, dir, s.Onto, s.BranchRef, base)
			}
		}
	}
	return base, tree, nil
}

// branchEncodes reports whether branch's tree already holds every change
// base made since their merge-base. Its temporary index keeps this read of
// the trivial merge away from the caller's index and working tree. The
// merge uses --aggressive so a both-delete or a delete against an
// unchanged side still resolves and its tree can be compared.
func branchEncodes(ctx context.Context, dir, base, branch, tip string) bool {
	mb, err := text(ctx, dir, "merge-base", base, branch)
	if err != nil {
		return false
	}
	depPaths, err := changedPaths(ctx, dir, strings.TrimSpace(mb), tip)
	if err != nil {
		return false
	}
	ownPaths, err := changedPaths(ctx, dir, base, branch)
	if err != nil {
		return false
	}
	for path := range ownPaths {
		if depPaths[path] {
			return false
		}
	}
	index, err := os.CreateTemp("", "brigada-land-index-")
	if err != nil {
		return false
	}
	name := index.Name()
	if err := index.Close(); err != nil {
		os.Remove(name)
		return false
	}
	// Git expects to create a missing index, not read an empty file.
	if err := os.Remove(name); err != nil {
		return false
	}
	defer os.Remove(name)
	if _, err := indexText(ctx, dir, name, "read-tree", "-m", "--aggressive",
		strings.TrimSpace(mb), base, branch); err != nil {
		return false
	}
	merged, err := indexText(ctx, dir, name, "write-tree")
	if err != nil {
		return false
	}
	tree, err := indexText(ctx, dir, name, "rev-parse", branch+"^{tree}")
	if err != nil {
		return false
	}
	return strings.TrimSpace(merged) == strings.TrimSpace(tree)
}

// changedPaths is the set of paths that differ between two commits' trees,
// compared exactly: no rename detection, and NUL-separated names, which git
// does not quote.
func changedPaths(ctx context.Context, dir, from, to string) (map[string]bool, error) {
	out, err := text(ctx, dir, "diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			paths[path] = true
		}
	}
	return paths, nil
}

func isAncestor(ctx context.Context, dir, commit, ref string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", commit, ref)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	detail := projecturl.RedactText(strings.TrimSpace(string(out)))
	if len(detail) > 400 {
		detail = detail[:400] + "…"
	}
	if detail == "" {
		return false, err
	}
	return false, fmt.Errorf("%w: %s", err, detail)
}

func hasCommit(ctx context.Context, dir, ref string) bool {
	return succeeds(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// indexText runs one read-only git operation with a temporary index.
func indexText(ctx context.Context, dir, index string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_INDEX_FILE="+index)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
