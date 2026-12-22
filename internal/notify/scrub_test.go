package notify

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestScrubCauseAndLoopback: the webhook's scrubber keeps the cause and
// drops the URL the net stack quotes; IsLoopbackHost names this machine.
func TestScrubCauseAndLoopback(t *testing.T) {
	const url = "http://127.0.0.1:1/hook-tok-77"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = http.DefaultClient.Do(req)
	if err == nil {
		t.Skip("something listens on port 1")
	}
	if got := scrubCause(err).Error(); strings.Contains(got, "hook-tok-77") || strings.Contains(got, "127.0.0.1") {
		t.Errorf("scrubCause = %q, quotes the address", got)
	}
	for host, want := range map[string]bool{"localhost": true, "127.0.0.5": true, "::1": true, "example.com": false, "": false} {
		if IsLoopbackHost(host) != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, !want, want)
		}
	}
}
