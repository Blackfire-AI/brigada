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

// TestCheckReuseWire (§7.1 "An identical tree is not checked again"): a
// completion carries the record of what its passing check ran, and a land
// grant the record of the job that pushed the approved head; a grant
// without one keeps the old shape, no approved_check key at all.
func TestCheckReuseWire(t *testing.T) {
	client := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		var got completeRequest
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got.CheckRecord != "sha256:abc" {
			t.Errorf("completion check_record = %q, want the record: %s", got.CheckRecord, data)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"answer":"ok"}`))}, nil
	})}, "test-token")
	if ans, err := client.Complete(context.Background(), 7, "lease", Completion{Result: "done",
		CheckResult: `{"exit_code":0}`, CheckRecord: "sha256:abc"}); err != nil || ans != "ok" {
		t.Fatal(ans, err)
	}

	b, err := json.Marshal(jobGrantOf(&engine.LeaseGrant{JobID: 1, Kind: engine.KindLand}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "approved_check") {
		t.Errorf("a grant without a record carries approved_check: %s", b)
	}
	b, err = json.Marshal(jobGrantOf(&engine.LeaseGrant{JobID: 2, Kind: engine.KindLand,
		ApprovedCheck: &engine.CheckedBy{JobID: 41, Record: "sha256:abc"}}))
	if err != nil {
		t.Fatal(err)
	}
	var g JobGrant
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if g.ApprovedCheck == nil || g.ApprovedCheck.JobID != 41 || g.ApprovedCheck.Record != "sha256:abc" {
		t.Errorf("grant approved_check = %+v, want job 41's record", g.ApprovedCheck)
	}
}

func TestGrantCarriesTheCheckTimeout(t *testing.T) {
	b, err := json.Marshal(jobGrantOf(&engine.LeaseGrant{JobID: 1, Kind: engine.KindLand, CheckTimeoutMinutes: 25}))
	if err != nil {
		t.Fatal(err)
	}
	var g JobGrant
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if g.CheckTimeoutMinutes != 25 {
		t.Errorf("grant check_timeout_minutes = %d, want 25: %s", g.CheckTimeoutMinutes, b)
	}
	b, _ = json.Marshal(jobGrantOf(&engine.LeaseGrant{JobID: 2, Kind: engine.KindLand}))
	if strings.Contains(string(b), "check_timeout_minutes") {
		t.Errorf("a zero timeout is on the wire: %s", b)
	}
}
