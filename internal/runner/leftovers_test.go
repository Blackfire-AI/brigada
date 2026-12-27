package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
)

func TestSuspectPath(t *testing.T) {
	for p, want := range map[string]bool{
		".env":                          true,
		"cfg/.env.production":           true,
		"app.env":                       true,
		".env.example":                  false,
		"certs/server.pem":              true,
		"tls/Server.KEY":                true,
		"id_rsa":                        true,
		"home/.ssh/id_ed25519":          true,
		"credentials.json":              true,
		"aws/credentials":               true,
		".netrc":                        true,
		".aws/config":                   true,
		".local/share/x":                true,
		".gitignore":                    false,
		".github/workflows/ci.yml":      false,
		".forgejo/workflows/deploy.yml": false,
		".gitea/workflows/ci.yaml":      false,
		".forgejo/.env":                 true,
		".forgejo/workflows/id_rsa":     true,
		".golangci.yml":                 false,
		"src/main.go":                   false,
		"docs/credentials-howto.txt":    true,
		"internal/env/env.go":           false,

		".brigada/areas/status/area.yaml":                                       false,
		".brigada/areas/status/state.md":                                        false,
		".brigada/areas/status/decisions/0001-version-reporting-is-additive.md": false,
		".brigada/areas/":                        false,
		".brigada/areas/status/":                 false,
		".brigada/areas/status/.env":             true,
		".brigada/areas/status/server.key":       true,
		".brigada/areas/status/credentials.json": true,
		".brigada/skills/x/SKILL.md":             false,
		".brigada/instructions/foreman.md":       false,
		".brigada/skills/x/.env":                 true,
		".brigada/skills/x/server.key":           true,
		".brigada/skills/x/credentials.json":     true,
		".brigada/instructions/.env":             true,
		".brigada/instructions/server.key":       true,
		".brigada/instructions/credentials.json": true,
		".brigada/skills/x/.hidden/y":            true,
		".brigada/instructions/.hidden":          true,
		".brigada/skills":                        true,
		".brigada/instructions":                  true,
		".brigada/skills-old/x":                  true,
		"sub/.brigada/skills/x":                  true,
		"sub/.brigada/instructions/x":            true,
		".brigada/other/x":                       true,
		".brigada/project.yaml":                  true,
		".brigada/areas":                         true,
		"sub/.brigada/areas/x":                   true,
		".brigada/areas/status/.hidden/x":        true,
	} {
		if got := suspectPath(p); got != want {
			t.Errorf("suspectPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSuspectLeftoversReadsOnlyNewFiles(t *testing.T) {
	// ?? untracked, A staged new, M modified (tracked: never listed), R a
	// rename carrying its source as a second field.
	porcelain := "?? .env\x00?? src/new.go\x00 M .env.prod\x00A  keys/server.pem\x00R  renamed.txt\x00.env.old\x00?? .npmrc\x00R  .envrc\x00tracked.txt\x00" +
		"?? .brigada/areas/status/area.yaml\x00A  .brigada/areas/status/state.md\x00?? .brigada/areas/status/decisions/\x00?? .brigada/areas/status/.env\x00"
	got := suspectLeftovers(porcelain)
	want := []string{".env", "keys/server.pem", ".npmrc", ".envrc", ".brigada/areas/status/.env"}
	if !slices.Equal(got, want) {
		t.Errorf("suspectLeftovers = %q, want %q", got, want)
	}
}

// TestEnsurePushedRefusesCredentialLookingLeftovers: the runner stages
// what the worker left, so a stray env file or key must stop the push and
// be named, while a tracked file's edit and an ordinary new file go.
func TestEnsurePushedRefusesCredentialLookingLeftovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, &api.JobGrant{
		JobID: 23, TaskID: 8, Attempt: 1, RepoURL: remote, BaseRef: "main",
	})
	if err != nil {
		t.Fatalf("prepare the workspace: %v", err)
	}
	defer ws.remove(ctx)

	write := func(name string) {
		t.Helper()
		p := filepath.Join(ws.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("work.txt")
	write(".env")
	write("deploy/server.pem")
	err = ws.ensurePushed(ctx)
	if err == nil {
		t.Fatal("ensurePushed shipped credential-looking files")
	}
	for _, name := range []string{".env", "deploy/server.pem"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
	if strings.Contains(err.Error(), "work.txt") {
		t.Errorf("error %q names an ordinary file", err)
	}
	if _, ok := ws.remoteBranchSHA(ctx); ok {
		t.Error("the branch reached the remote despite the refusal")
	}

	// With the files gone the same tree ships.
	for _, name := range []string{".env", "deploy/server.pem"} {
		if err := os.Remove(filepath.Join(ws.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := ws.ensurePushed(ctx); err != nil {
		t.Fatalf("ensurePushed after the files were removed: %v", err)
	}
}

// TestEnsurePushedPublishesBrigadaLeftoversAndRefusesCredentials: the
// files under .brigada/areas/, .brigada/skills/ and .brigada/instructions/
// ship like any open file, while a credential-looking name in the same
// directories still stops the push.
func TestEnsurePushedPublishesBrigadaLeftoversAndRefusesCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, &api.JobGrant{
		JobID: 24, TaskID: 9, Attempt: 1, RepoURL: remote, BaseRef: "main",
	})
	if err != nil {
		t.Fatalf("prepare the workspace: %v", err)
	}
	defer ws.remove(ctx)

	write := func(name string) {
		t.Helper()
		p := filepath.Join(ws.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	openFiles := []string{
		".brigada/areas/status/area.yaml",
		".brigada/areas/status/state.md",
		".brigada/areas/status/decisions/0001-version-reporting-is-additive.md",
		".brigada/skills/x/SKILL.md",
		".brigada/instructions/foreman.md",
	}
	for _, name := range openFiles {
		write(name)
	}
	git(t, ws.dir, "add", ".brigada/areas/status/state.md")
	if err := ws.ensurePushed(ctx); err != nil {
		t.Fatalf("ensurePushed refused files under .brigada: %v", err)
	}
	clone := t.TempDir()
	git(t, "", "clone", "-q", "--branch", ws.branch, remote, clone)
	for _, name := range openFiles {
		if _, err := os.Stat(filepath.Join(clone, name)); err != nil {
			t.Errorf("the pushed branch lacks %s: %v", name, err)
		}
	}
	shipped, ok := ws.remoteBranchSHA(ctx)
	if !ok {
		t.Fatal("the pushed branch is missing on the remote")
	}

	for _, name := range []string{
		".brigada/areas/status/.env",
		".brigada/skills/x/credentials.json",
		".brigada/instructions/server.key",
	} {
		write(name)
		err = ws.ensurePushed(ctx)
		if err == nil {
			t.Fatalf("ensurePushed shipped the credential-looking file %s", name)
		}
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
		if sha, _ := ws.remoteBranchSHA(ctx); sha != shipped {
			t.Errorf("the remote branch moved to %s despite the refusal, want %s", sha, shipped)
		}
		if err := os.Remove(filepath.Join(ws.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}
