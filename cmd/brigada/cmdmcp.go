package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/mcp"
)

// runMCP is the `brigada mcp` bridge (§12.2): a stdio MCP server the
// foreman's harness starts from the MCP config the runner wrote for the
// turn, offering brigada's tools over the engine API. It is a role of
// the one binary (§2), not a command a user types: stdin and stdout are
// the protocol's, so nothing else is printed on either — the bridge's
// own notes go to stderr.
func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("mcp",
		"brigada mcp [--coordinator | --client | --socket PATH]",
		"Serve the coordinator, client, or foreman bridge tools over stdio.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var socket string
	fs.StringVar(&socket, "socket", "", "the engine API's Unix socket path (required for the foreman bridge; --coordinator and --client use --state-dir and --config)")
	coordinator := fs.Bool("coordinator", false, "serve the coordinator tools (list_projects, ask_foreman, status, history, plan_approve, plan_reject) over every project, with the state directory's client token")
	client := fs.Bool("client", false, "serve the client tools (ask_foreman, status, history) with the state directory's client token, for any harness acting for the user")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if *client && *coordinator {
		return usagef(stderr, "mcp selectors --client and --coordinator are mutually exclusive")
	}
	if *coordinator {
		if len(fs.Args()) > 0 {
			return usagef(stderr, "mcp --coordinator takes no arguments, got %q", fs.Args())
		}
		return runBridgeMCP(ctx, common, mcp.CoordinatorTools, stderr)
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "mcp takes no arguments, got %q", extra)
	}
	if *client {
		return runBridgeMCP(ctx, common, mcp.ClientTools, stderr)
	}
	if socket == "" {
		return usagef(stderr, "mcp needs --socket PATH: the engine API's Unix socket")
	}
	// The token comes from the environment the harness's MCP config
	// names (§12.2) — never from a flag, which anyone listing processes
	// could read.
	token := os.Getenv(mcp.EnvToken)
	if token == "" {
		return fail(stderr, fmt.Errorf("mcp: %s is not set: the harness's MCP config carries the foreman token in it", mcp.EnvToken))
	}
	return serveSocketBridge(ctx, socket, token, os.Stdin, os.Stdout, stderr)
}

// serveSocketBridge learns the token's identity from the engine, then
// serves the offer that identity gets on in and out.
func serveSocketBridge(ctx context.Context, socket, token string, in io.Reader, out, stderr io.Writer) int {
	client := api.NewClient(socket, token)
	srv := &mcp.Server{
		Client: client,
		Log:    slog.New(slog.NewTextHandler(stderr, nil)),
	}
	// The bridge learns who it serves before it serves (§12.2): only a
	// foreman or client token gets an offer; any other answer fails the
	// start, never an unfiltered offer. A foreman keeps the nil offer,
	// which is the foreman's tools.
	who, err := client.Whoami(ctx)
	if err != nil {
		return fail(stderr, fmt.Errorf("mcp: cannot learn the token's identity from the engine (GET /v1/whoami): %w", err))
	}
	switch who.Kind {
	case "foreman":
	case "client":
		srv.Tools = mcp.ClientTools
	default:
		return fail(stderr, fmt.Errorf("mcp: the engine says the token's kind is %q: want foreman or client", who.Kind))
	}
	if err := srv.Serve(ctx, in, out); err != nil && ctx.Err() == nil {
		return fail(stderr, fmt.Errorf("mcp: %w", err))
	}
	return 0
}

// runBridgeMCP is `brigada mcp --client` and `--coordinator` (§12.2):
// the same stdio bridge for any other harness acting for the user — it
// offers the selector's tools (ClientTools, CoordinatorTools) and bears
// the client token from the state directory's token file, never a
// foreman token. The engine starts on demand like for any client
// command; its notes go to stderr, since stdout is the protocol's. On the
// state directory a job's environment marks it starts no engine, and its
// writes are refused as tool errors (§5.8): the token is the user's, not
// the job's.
func runBridgeMCP(ctx context.Context, common *commonFlags, offer []mcp.Tool, stderr io.Writer) int {
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	c, code := connect(ctx, rt, "client", false, stderr)
	if code != 0 {
		return code
	}
	srv := &mcp.Server{
		Client: c,
		Log:    slog.New(slog.NewTextHandler(stderr, nil)),
		Tools:  offer,
	}
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		return fail(stderr, fmt.Errorf("mcp: %w", err))
	}
	return 0
}
