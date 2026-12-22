package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestCompletionPromptSizeWire (§5.2): a prompt_too_big completion
// carries the size and the limit as numbers, and the engine reads them;
// the limit is left out when there is none, and every other completion
// keeps its old shape, as an older runner sends it.
func TestCompletionPromptSizeWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		comp Completion
		want string // in the body; "" for neither field
	}{
		{"one argument", Completion{Error: "too big", ErrorKind: engine.ErrorKindPromptTooBig, PromptSize: 131073, PromptLimit: 131072}, `"prompt_size":131073,"prompt_limit":131072`},
		{"the total", Completion{Error: "too big", ErrorKind: engine.ErrorKindPromptTooBig, PromptSize: 2500000}, `"prompt_size":2500000`},
		{"another failure", Completion{Error: "no such file", ErrorKind: engine.ErrorKindInfra}, ""},
	} {
		var body string
		client := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(req *http.Request) (*http.Response, error) {
			data, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			body = string(data)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"answer":"ok"}`))}, nil
		})}, "test-token")
		if _, err := client.Complete(context.Background(), 7, "lease", tc.comp); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s on the wire = %s, want %s", tc.name, body, tc.want)
		}
		if got, want := strings.Contains(body, `"prompt_limit"`), tc.comp.PromptLimit != 0; got != want {
			t.Errorf("%s: prompt_limit sent = %t, want %t: %s", tc.name, got, want, body)
		}
		if tc.want == "" && strings.Contains(body, `"prompt_size"`) {
			t.Errorf("%s carries a size: %s", tc.name, body)
		}
		var req completeRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		if c := req.completion(); c.ErrorKind != tc.comp.ErrorKind || c.PromptSize != tc.comp.PromptSize || c.PromptLimit != tc.comp.PromptLimit {
			t.Errorf("%s as the engine reads it = %+v", tc.name, c)
		}
	}
}
