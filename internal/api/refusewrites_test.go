package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestRefuseWrites: a client that refuses writes sends its GETs and
// answers every other method with the given error before anything is
// sent, on the JSON, keyed and raw paths and through a ProjectReader
// copy; the client it was made from still sends them all.
func TestRefuseWrites(t *testing.T) {
	ctx := context.Background()
	var arrived []string
	plain := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		arrived = append(arrived, r.Method)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}, "token")
	refusal := errors.New("refused here")
	guarded := plain.RefuseWrites(refusal)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, c := range []struct {
			name    string
			client  *Client
			refuses bool
		}{
			{"guarded", guarded, true},
			{"guarded project reader", guarded.ProjectReader(7), true},
			{"plain", plain, false},
		} {
			for path, send := range map[string]func() error{
				"call":  func() error { return c.client.call(ctx, method, "/v1/x", nil, nil) },
				"keyed": func() error { return c.client.callKeyed(ctx, method, "/v1/x", "key", struct{}{}, nil) },
				"raw":   func() error { _, err := c.client.raw(ctx, method, "/v1/x"); return err },
			} {
				arrived = nil
				err := send()
				if c.refuses && method != http.MethodGet {
					if err != refusal || len(arrived) != 0 {
						t.Errorf("%s %s %s: err=%v, arrived %v; want the refusal and nothing sent", c.name, path, method, err, arrived)
					}
				} else if err != nil || !slices.Equal(arrived, []string{method}) {
					t.Errorf("%s %s %s: err=%v, arrived %v; want it sent once", c.name, path, method, err, arrived)
				}
			}
		}
	}
}
