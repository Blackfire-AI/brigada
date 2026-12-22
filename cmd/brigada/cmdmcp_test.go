package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/mcp"
)

func TestMCPSelectorsMutuallyExclusive(t *testing.T) {
	var out, errout bytes.Buffer
	if code := runMCP(context.Background(), []string{"--coordinator", "--client"}, &out, &errout); code != 2 || !strings.Contains(errout.String(), "mutually exclusive") {
		t.Fatalf("code=%d stderr=%s", code, errout.String())
	}
}

// TestMCPForemanSelectorIsRetired: `brigada mcp
// --foreman` is a usage error, not a bridge for the user's own session.
func TestMCPForemanSelectorIsRetired(t *testing.T) {
	var out, errout bytes.Buffer
	if code := runMCP(context.Background(), []string{"--foreman"}, &out, &errout); code != 2 || !strings.Contains(errout.String(), "-foreman") {
		t.Fatalf("code=%d stderr=%s", code, errout.String())
	}
}

// serveForemanBridge starts the foreman bridge over the given streams,
// as `brigada mcp --socket` does over the process's own.
func serveForemanBridge(ctx context.Context, socket, token string, in io.Reader, out, stderr io.Writer) int {
	return serveSocketBridge(ctx, socket, token, in, out, stderr)
}

// whoamiSocket serves GET /v1/whoami on a Unix socket with the given
// status and body, and returns its path.
func whoamiSocket(t *testing.T, status int, body string) string {
	t.Helper()
	return handlerSocket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	})
}

// handlerSocket serves handler on a Unix socket and returns its path.
func handlerSocket(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return path
}

// bridgeToolNames starts the bridge against a whoami answer, asks
// tools/list and returns the tool names, or the exit code and stderr.
func bridgeToolNames(t *testing.T, status int, body string) ([]string, int, string) {
	t.Helper()
	sock := whoamiSocket(t, status, body)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	var out, errout bytes.Buffer
	code := serveForemanBridge(context.Background(), sock, "tok", in, &out, &errout)
	if code != 0 {
		return nil, code, errout.String()
	}
	var resp struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("tools/list answer %q: %v", out.String(), err)
	}
	var names []string
	for _, tl := range resp.Result.Tools {
		names = append(names, tl.Name)
	}
	return names, 0, ""
}

// TestMCPBridgeWhoamiStart: the bridge learns its identity at start: a
// foreman gets the foreman's tools, a client the client's, and any other
// answer — a role token's kind included — fails the start with no offer.
func TestMCPBridgeWhoamiStart(t *testing.T) {
	full := mcp.ToolNames()
	if got, code, _ := bridgeToolNames(t, 200, `{"kind":"foreman","name":"f","project_id":1}`); code != 0 || strings.Join(got, ",") != strings.Join(full, ",") {
		t.Errorf("foreman: code=%d tools=%v, want the whole offer", code, got)
	}
	var client []string
	for _, tl := range mcp.ClientTools {
		client = append(client, tl.Name)
	}
	if got, code, _ := bridgeToolNames(t, 200, `{"kind":"client","name":"c"}`); code != 0 || strings.Join(got, ",") != strings.Join(client, ",") {
		t.Errorf("client: code=%d tools=%v, want %v", code, got, client)
	}
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"401":          {401, `{"error":"no"}`},
		"403":          {403, `{"error":"no"}`},
		"role kind":    {200, `{"kind":"role","name":"r","project_id":1,"role":{"id":1,"name":"r","project_id":1,"abilities":["issues.read"]}}`},
		"unknown kind": {200, `{"kind":"wizard"}`},
		"not json":     {200, `nope`},
	} {
		names, code, stderr := bridgeToolNames(t, c.status, c.body)
		if code == 0 || names != nil || stderr == "" {
			t.Errorf("%s: code=%d tools=%v stderr=%q, want a failed start", name, code, names, stderr)
		}
	}
	// A dead socket fails too.
	var out, errout bytes.Buffer
	if code := serveForemanBridge(context.Background(), filepath.Join(t.TempDir(), "none"), "tok", strings.NewReader(""), &out, &errout); code == 0 || out.Len() != 0 {
		t.Errorf("transport error: code=%d out=%q, want a failed start", code, out.String())
	}
}

// TestMCPBridgeClientTokenCannotCallForemanTools: a bare bridge handed a
// client token refuses a foreman-only tool, and nothing reaches the
// engine.
func TestMCPBridgeClientTokenCannotCallForemanTools(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	sock := handlerSocket(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/whoami" {
			io.WriteString(w, `{"kind":"client","name":"c"}`)
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		io.WriteString(w, `{}`)
	})
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"answer","arguments":{"task":1,"text":"yes"}}}` + "\n")
	var out, errout bytes.Buffer
	if code := serveSocketBridge(context.Background(), sock, "tok", in, &out, &errout); code != 0 {
		t.Fatalf("bridge: exit %d, %s", code, errout.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), "unknown tool: answer") || len(paths) != 0 {
		t.Errorf("answer %s and requests %v; want the tool unknown and nothing sent", out.String(), paths)
	}
}
