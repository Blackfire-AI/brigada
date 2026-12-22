package opencode

// The stand-in: a scripted model the two refusal tests run on, in place of
// a free one that may never try the tool. It is an OpenAI-compatible chat
// completions server of the test's own on 127.0.0.1, named to the CLI as
// the provider "standin" in the config content a headless job is given, as
// a configured env.opencode.OPENCODE_CONFIG_CONTENT carries one. Each turn it answers
// with the next scripted tool call, and with "Done." once the scripted calls
// are spent — so a refused call is always attempted, whatever the scope.
// No provider package, key, login or network is needed.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// standinModel is the model the stand-in serves: the model of the
// standin provider in standinContent's content document.
const standinModel = "standin/scripted"

// standinCall is one scripted tool call: the tool name and its arguments,
// as the CLI's tool schema reads them.
type standinCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// liveCLIVersion returns the major version of binary, read from
// `binary --version`: 2.4.2 prints "opencode v2.4.2", a 1.x the bare
// "1.19.6". A helper expecting the bare form misses 2.x, so both are read.
func liveCLIVersion(t *testing.T, binary string) (major int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		t.Fatalf("%s --version: %v", binary, err)
	}
	m := regexp.MustCompile(`^(?:opencode )?v?(\d+)\.(\d+)\.(\d+)`).FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		t.Fatalf("%s --version printed %q, no version read", binary, out)
	}
	major, _ = strconv.Atoi(m[1])
	return major
}

// liveTools are the tool names a version's CLI takes the scripted calls by:
// 1.19.6 a write tool of {filePath, content} and bash {command}; 2.4.2 a
// write tool of {path, content} and shell {command}.
type liveTools struct {
	write, shell string
}

func liveToolNames(major int) liveTools {
	if major == 1 {
		return liveTools{write: "write", shell: "bash"}
	}
	return liveTools{write: "write", shell: "shell"}
}

// liveWriteCall scripts overwriting in.txt with new.
func liveWriteCall(tools liveTools) standinCall {
	arg := "path"
	if tools.shell == "bash" {
		arg = "filePath"
	}
	return standinCall{Name: tools.write, Args: map[string]any{arg: "in.txt", "content": "new\n"}}
}

// liveShellCall scripts overwriting in.txt with new through a command.
func liveShellCall(tools liveTools) standinCall {
	return standinCall{Name: tools.shell, Args: map[string]any{"command": "echo new > in.txt"}}
}

// standin is the scripted model: an OpenAI-compatible chat completions
// server answering each request with the next scripted tool call, counting
// one call per turn — a request without tools is a side request, for the
// session title, and gets the closing answer. n counts the requests; the
// CLI's title request can overlap the turn's own, so it is atomic.
type standin struct {
	calls []standinCall
	n     atomic.Int64
}

// newStandin starts the server on a free port of the loopback interface,
// for calls.
func newStandin(t *testing.T, calls ...standinCall) *httptest.Server {
	t.Helper()
	s := &standin{calls: calls}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

func (s *standin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Stream bool `json:"stream"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	n := int(s.n.Add(1))
	toolNames := make([]string, 0, len(req.Tools))
	for _, tl := range req.Tools {
		toolNames = append(toolNames, tl.Function.Name)
	}
	last := -1 // the tail after the last user message is this turn
	for i, m := range req.Messages {
		if m.Role == "user" {
			last = i
		}
	}
	done := 0
	for _, m := range req.Messages[last+1:] {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			done++
		}
	}
	var call *standinCall
	if len(toolNames) > 0 && n <= 10 && done < len(s.calls) {
		call = &s.calls[done]
	}
	base := map[string]any{"id": fmt.Sprintf("c%d", n), "object": "chat.completion", "created": 1, "model": req.Model}
	if base["model"] == "" {
		base["model"] = "scripted"
	}
	usage := map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
	var msg map[string]any
	fin := "stop"
	if call != nil {
		args, _ := json.Marshal(call.Args)
		msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"index": 0, "id": fmt.Sprintf("call_%d", n), "type": "function",
			"function": map[string]any{"name": call.Name, "arguments": string(args)},
		}}}
		fin = "tool_calls"
	} else {
		msg = map[string]any{"role": "assistant", "content": "Done."}
	}
	if !req.Stream {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": base["id"], "object": base["object"], "created": base["created"], "model": base["model"],
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": fin}}, "usage": usage,
		})
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	ev := func(delta map[string]any, finish any, extra map[string]any) {
		m := map[string]any{
			"id": base["id"], "object": "chat.completion.chunk", "created": base["created"], "model": base["model"],
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		for k, v := range extra {
			m[k] = v
		}
		data, _ := json.Marshal(m)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
	ev(msg, nil, nil)
	ev(map[string]any{}, fin, map[string]any{"usage": usage})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// standinContent is the provider "standin", the scripted model's, as a
// configured env.opencode.OPENCODE_CONFIG_CONTENT carries a provider to a
// headless job: the user's global config is out of the job's reach
// (Command), so the provider rides the content document, merged under
// brigada's rules.
func standinContent(srv *httptest.Server) string {
	return fmt.Sprintf(`{"provider":{"standin":{"npm":"@ai-sdk/openai-compatible","name":"standin",`+
		`"options":{"baseURL":%q,"apiKey":"none"},`+
		`"models":{"scripted":{"name":"scripted","tool_call":true,"limit":{"context":100000,"output":4000}}}}}}`, srv.URL+"/v1")
}

// standinCommand builds the command for job on the standin model as the
// runner would: Command's, then the stand-in provider merged into the
// config content as the runner applies a configured
// OPENCODE_CONFIG_CONTENT (MergeHarnessEnv), and PWD set to the worktree.
// The isolation Command set stays in force: the run reads no config file,
// so it reads none of the user's.
func standinCommand(t *testing.T, ad *Adapter, job adapter.Job, srv *httptest.Server, workdir, resume string) *exec.Cmd {
	t.Helper()
	job.Model = standinModel
	cmd, err := ad.Command(job, workdir, resume)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env, err = ad.MergeHarnessEnv(job, cmd.Env, []string{configContentVar + "=" + standinContent(srv)})
	if err != nil {
		t.Fatal(err)
	}
	// The runner sets PWD to the worktree on every command it starts.
	cmd.Env = replacePWD(cmd.Env, workdir)
	return cmd
}

// assertNew fails the test unless in.txt now holds "new\n": the scripted
// call went through, which the control of a refusal case proves — an
// unchanged file alone proves nothing, it is unchanged as well when the
// model never tried.
func assertNew(t *testing.T, dir string, run liveRun) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "in.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new\n" {
		t.Errorf("in.txt = %q, want new\nstderr: %q\nstdout: %s", data, run.stderr, run.stdout)
	}
}
