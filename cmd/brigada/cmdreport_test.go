package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
)

type stubReportReader struct {
	status      api.Status
	sinceStatus api.Status
	page        history.Page
	sinceAll    bool
	sinceID     int64
	jobID       int64
}

func (s *stubReportReader) Status(context.Context) (api.Status, error) {
	return s.status, nil
}

func (s *stubReportReader) StatusSince(_ context.Context, all bool, since int64) (api.Status, error) {
	s.sinceAll, s.sinceID = all, since
	return s.sinceStatus, nil
}

func (s *stubReportReader) History(_ context.Context, q api.HistoryQuery) (history.Page, error) {
	s.jobID = q.JobID
	return s.page, nil
}

// TestReadReportReturnsWholeReport pins readReport's whole-report
// contract: neither the newest report nor --job returns the status
// preview or its history pointer when the whole report is available.
func TestReadReportReturnsWholeReport(t *testing.T) {
	const stamp = "2026-10-20T15:00:00.000000000Z"
	lines := make([]string, 200)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	whole := strings.Join(lines, "\n")
	preview := "line 1\nline 2\nline 3\nline 4\nline 5… (full: brigada history --job 41)"

	t.Run("newest", func(t *testing.T) {
		r := &stubReportReader{
			status: api.Status{Report: &engine.StatusReport{EventID: 7, JobID: 41, Text: preview}},
			sinceStatus: api.Status{Reports: []engine.StatusReport{{
				EventID: 7, JobID: 41, ProjectID: 1, CreatedAt: stamp, Text: whole,
			}}},
		}
		got, err := readReport(context.Background(), r, 0)
		if err != nil {
			t.Fatalf("readReport: %v", err)
		}
		if got.Text != whole || got.JobID != 41 || got.EventID != 7 {
			t.Errorf("report = job %d event %d (%d bytes), want the whole report of job 41 event 7",
				got.JobID, got.EventID, len(got.Text))
		}
		if strings.Contains(got.Text, "full: brigada history") {
			t.Errorf("the whole report carries a preview pointer: %q", got.Text)
		}
		if r.sinceAll || r.sinceID != 6 {
			t.Errorf("StatusSince(all=%v, since=%d), want (false, 6)", r.sinceAll, r.sinceID)
		}
	})

	t.Run("job", func(t *testing.T) {
		payload, _ := json.Marshal(map[string]string{"report": whole})
		r := &stubReportReader{page: history.Page{Items: []history.Item{{
			Type: history.TypeEvent, ID: 7, Kind: "foreman_report", ProjectID: 1, JobID: 41,
			Payload: payload, CreatedAt: stamp,
		}}}}
		got, err := readReport(context.Background(), r, 41)
		if err != nil {
			t.Fatalf("readReport --job: %v", err)
		}
		if got.Text != whole || got.JobID != 41 || got.EventID != 7 || r.jobID != 41 {
			t.Errorf("report = job %d event %d (queried %d), want the whole report of job 41 event 7",
				got.JobID, got.EventID, r.jobID)
		}
		if strings.Contains(got.Text, "full: brigada history") {
			t.Errorf("the whole report carries a preview pointer: %q", got.Text)
		}
	})
}
