package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
	"github.com/Blackfire-AI/brigada/internal/mcp"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// runForemanTurn runs one headless foreman turn (§4.2 item 2, §4): the
// foreman is a caller of the shared session turn (runSessionTurn), which
// holds the machinery. The foreman job is excluded from the runner's
// checks (§4).
func (r *jobRun) runForemanTurn(ctx context.Context) {
	r.runSessionTurn(ctx, r.foremanCaller())
}

// foremanCaller is the foreman as a session turn's caller: its scratch
// directory and reading checkout (§4), the scan for landed tasks once
// the checkout is fresh (§7.1), its checkout note, and the turn's
// lease-scoped foreman token (§12.2).
func (r *jobRun) foremanCaller() turnCaller {
	return turnCaller{
		label: "foreman",
		scratchDir: func() (string, error) {
			return ForemanScratchDir(r.cfg.StateDir, r.grant.ProjectID)
		},
		prepareCheckout: func(ctx context.Context, scratch string) (foreman.Checkout, error) {
			return PrepareForemanCheckout(ctx, scratch, r.grant.RepoURL, r.grant.BaseRef, r.grant.DefaultBranch, r.cfg.GitEnv)
		},
		// The checkout just fetched the land target (or the default branch it
		// fell back to): scan it for
		// tasks landed outside the land job (§7.1) before the foreman reads
		// status, so it can tell "already merged" from "waiting to merge". A
		// failed report is a warning, never a turn failure.
		afterCheckout: func(ctx context.Context, checkout foreman.Checkout) {
			if err := ReportLanded(ctx, r.client, r.grant.RepoURL, checkout.Branch, checkout); err != nil {
				r.cfg.Log.WarnContext(ctx, "report landed tasks", "job_id", r.grant.JobID, "err", err)
			}
		},
		checkoutNote: foreman.WithCheckout,
		token:        r.grant.ForemanToken,
	}
}

// ForemanScratchDir is the foreman's scratch directory for a project
// (§4): a directory under the runner's state, created on demand and kept
// between turns. It holds the reading checkout (PrepareForemanCheckout)
// and is not where the harness runs: the foreman never edits code, so
// there is no worktree to make, and the harness runs in the checkout.
//
// The checkout, not this directory, is the one working directory — a
// rule that lives with PrepareForemanCheckout because two processes
// must agree on it (§4.2 item 1): the runner's headless turns and the
// client's attached chat are the same session, and a harness keys its
// sessions by working directory — an attach that ran anywhere else could
// not resume what the turns left, so the attach prepares the checkout
// through the same function and runs there.
func ForemanScratchDir(stateDir string, project int64) (string, error) {
	// An init from before the rename saved its foreman as a file here.
	if err := runnerstate.MigrateForeman(stateDir); err != nil {
		return "", fmt.Errorf("move the saved foreman choice: %w", err)
	}
	dir := filepath.Join(stateDir, "foreman", strconv.FormatInt(project, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	return dir, nil
}

// mcpConfigsDir is the root of the foreman turns' MCP configs under the
// runner's state (§12.2): one private directory per turn, swept whole
// at the runner's startup (sweepMCPConfigs).
func mcpConfigsDir(stateDir string) string {
	return filepath.Join(stateDir, "mcp")
}

// WriteMCPConfig writes the harness's MCP config for one foreman
// session (§12.2) — a runner's headless turn or a client's attached
// chat, which share the machinery (§4.2): one server, `brigada` — the
// caller's own binary (os.Executable) run as the mcp bridge over the
// engine's socket — with the session's foreman token (a turn's is
// lease-scoped, a hold's is hold-scoped, §12.1) in the bridge's
// environment alone. The file is mode 0600 in a private 0700 directory
// under the runner's state, a fresh unguessable one per session — never
// a path another session could share, never the foreman's scratch
// directory (that is the working directory the harness reads at will),
// and never a command line, which anyone listing processes could read.
// The token reaches this file and the bridge it names; the caller
// deletes both with RemoveMCPConfig when the session ends. The directory
// is the session's alone, and an adapter may write its own CLI's files
// for the bridge beside config.json (opencode's value files): the
// removal takes the directory whole.
//
// Every failure after the directory is made removes what it made — a
// partial file included — so the caller's error path has no debris to
// clean: it returns "" and nothing else.
func WriteMCPConfig(stateDir, socket, token string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find the caller's own binary: %w", err)
	}
	root := mcpConfigsDir(stateDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", root, err)
	}
	dir, err := os.MkdirTemp(root, "turn-")
	if err != nil {
		return "", fmt.Errorf("create a turn directory under %s: %w", root, err)
	}
	// From here the directory is this session's alone, and any failure
	// takes it back whole — file, partial or whole, and all.
	cleanup := func() {
		os.Remove(filepath.Join(dir, "config.json"))
		os.Remove(dir)
	}
	data, err := mcp.HarnessConfig(self, socket, token)
	if err != nil {
		cleanup()
		return "", fmt.Errorf("render the MCP config: %w", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		cleanup()
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	// The directory is fresh, so the file is new — the chmod only pins
	// the mode against a future that writes into a directory it did not
	// make (§12.2: the token's file is 0600, whatever it replaced).
	if err := os.Chmod(path, 0o600); err != nil {
		cleanup()
		return "", fmt.Errorf("chmod %s: %w", path, err)
	}
	return path, nil
}

// RemoveMCPConfig removes one MCP config WriteMCPConfig wrote — the
// config.json first, then the private directory whole, for an adapter may
// have written its own CLI's shape of the bridge beside it (§5.2), and
// that file carries the same token — whatever ended the session. The
// token inside is dead with its lease or hold; the file must not outlive
// it. A path already gone is not an error, so the removal is idempotent;
// any other failure is the caller's to report.
func RemoveMCPConfig(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sweepMCPConfigs removes the whole MCP config tree at the runner's
// startup (§12.2): each turn's config is deleted when its turn ends,
// but a runner killed mid-turn never ran its cleanup, and the files it
// left — each holding a token, revoked with its lease but a secret on
// disk all the same — must not wait there. The tree is rebuilt by the
// next turn that needs one.
func sweepMCPConfigs(ctx context.Context, stateDir string, log *slog.Logger) {
	root := mcpConfigsDir(stateDir)
	if err := os.RemoveAll(root); err != nil {
		log.WarnContext(ctx, "sweep the foreman turns' MCP configs", "dir", root, "err", err)
	}
}

// isForemanTurn reports whether the grant is a foreman turn (§11): the
// one job kind that belongs to a project instead of a task.
func isForemanTurn(grant *api.JobGrant) bool {
	return engine.Kind(grant.Kind) == engine.KindForeman
}
