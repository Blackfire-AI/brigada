// Package bridge holds the MCP bridge's vocabulary (§12.2): the name of
// the server the harness's config offers, the environment variable the
// bridge reads its engine token from, and the names of its tools in the
// offer's order.
//
// It imports the standard library alone. An adapter names the bridge's
// tools to build a foreman's tool scope (§4), and through this package it
// does so without linking the engine, the store and the API behind the
// bridge (internal/mcp) — which keeps the bridge and the engine free to
// import an adapter. The bridge's tool table carries each tool's
// description, schema and call; a test of internal/mcp keeps that table
// and the list here in step.
package bridge

import "slices"

// ServerName is the bridge's name as the harness's config offers it
// (§12.2) and initialize reports it: the one MCP server a foreman turn
// carries, `brigada`.
const ServerName = "brigada"

// EnvToken is the environment variable the bridge reads its engine
// token from (§12.2): never a flag — flags are public to anyone listing
// processes. The harness's MCP config names it in the server's env,
// which the harness passes to the bridge process alone. Codex takes no
// env values on its command line either: it gets the token in its own
// process environment and forwards it to the bridge by name (env_vars).
// An adapter's tests check a job's environment against it by name, so
// they too read it from here.
const EnvToken = "BRIGADA_TOKEN"

// toolNames is the bridge's whole offer by name, in the order tools/list
// answers it (§12.2) and the foreman's tool scope lists it (§4). It is
// read through ToolNames alone.
var toolNames = []string{
	"plan_create",
	"plan_amend",
	"plan_accept",
	"answer",
	"task_restart",
	"task_cancel",
	"task_retire",
	"land_retry",
	"task_commit_message",
	"task_wait",
	"check_log",
	"result_read",
	"ask_user",
	"retro_mark",
	"retro_decline",
	"status",
	"history",
	"issue_read",
	"events",
	"capacity",
	"stats",
}

// ToolNames returns the bridge's tool names, a fresh slice on every
// call, in the offer's order: what a harness's foreman tool scope names
// (§4) — in Claude Code's spelling, mcp__brigada__<name>. A caller may
// write into the slice it gets: the package's list and the next call's
// answer stay as they were.
func ToolNames() []string {
	return slices.Clone(toolNames)
}
