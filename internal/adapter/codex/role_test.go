package codex

// The foreman turn's scope (§4): a job carrying an MCP config takes the
// foreman's read-only confinement and approval settings.

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// writeRoleConfig writes a runner-shaped MCP config and returns its path.
func writeRoleConfig(t *testing.T) string {
	t.Helper()
	config := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{"brigada":{"command":"/bin/brigada","args":["mcp"],"env":{"BRIGADA_TOKEN":"secret"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return config
}

// TestCommandForemanArgvPinned pins the foreman turn's argv byte for
// byte: the shared session-turn path serves the foreman turn alone.
func TestCommandForemanArgvPinned(t *testing.T) {
	stubCLI(t)
	config := writeRoleConfig(t)
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", MCPConfig: config, Model: "gpt-5", Permission: "danger-full-access"}, t.TempDir(), "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"codex", "exec", "--json",
		"-s", "read-only",
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `approval_policy={granular={sandbox_approval=false,rules=false,mcp_elicitations=true,request_permissions=false,skill_approval=false}}`,
		"-c", `mcp_servers.brigada.command="/bin/brigada"`,
		"-c", `mcp_servers.brigada.args=["mcp"]`,
		"-c", `mcp_servers.brigada.env_vars=["BRIGADA_TOKEN"]`,
		"--skip-git-repo-check",
		"-m", "gpt-5", "resume", "thread-1", "-"}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("foreman args =\n%q\nwant\n%q", cmd.Args, want)
	}
	// The foreman kind is the same foreman.
	got, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", MCPConfig: config, Model: "gpt-5", Permission: "danger-full-access", Kind: adapter.JobForeman}, t.TempDir(), "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Args, want) {
		t.Errorf("foreman-kind args =\n%q\nwant the foreman's", got.Args)
	}
}
