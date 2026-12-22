package qwencode

import (
	"reflect"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestCommandForemanAndWorkerArgv pins the foreman turn's and a worker's
// argv: the foreman carries the bridge and keeps auto-approve.
func TestCommandForemanAndWorkerArgv(t *testing.T) {
	stubCLI(t)
	isolateQwenHome(t)
	base := []string{"-p", "-o", "stream-json", "--dangerously-skip-permissions", "--setting-sources", ""}
	cases := []struct {
		name string
		job  adapter.Job
		want []string
	}{
		{"foreman", adapter.Job{Prompt: "p", MCPConfig: "/tmp/mcp.json"}, append(base[:len(base):len(base)], "--mcp-config", "/tmp/mcp.json", "--strict-mcp-config")},
		{"worker", adapter.Job{Prompt: "p", ReadDirs: []string{"/srv/reading"}}, base},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := (&Adapter{}).Command(tc.job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cmd.Args[1:], tc.want) {
				t.Errorf("args = %q, want %q", cmd.Args[1:], tc.want)
			}
		})
	}
}
