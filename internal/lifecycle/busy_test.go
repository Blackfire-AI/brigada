package lifecycle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

type fakeCounts struct {
	jobs, attaches int
	releases       int
	releaseErr     error
}

func (f fakeCounts) LiveJobs(context.Context) (int, error)     { return f.jobs, nil }
func (f fakeCounts) LiveAttaches(context.Context) (int, error) { return f.attaches, nil }
func (f fakeCounts) ReleasesAwaitingCI(context.Context) (int, error) {
	return f.releases, f.releaseErr
}

// A release that waits for CI, and that count's read error, keep the
// engine up. It starts no engine.
func TestEngineBusyScheduleEntries(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	none := func() int { return 0 }
	for _, c := range []struct {
		name string
		in   fakeCounts
		want bool
	}{
		{"nothing", fakeCounts{}, false},
		{"one release in ci_wait", fakeCounts{releases: 1}, true},
		{"a read error of the releases", fakeCounts{releaseErr: errors.New("store unreadable")}, true},
		{"a live job", fakeCounts{jobs: 1}, true},
		{"an attach", fakeCounts{attaches: 1}, true},
	} {
		if got := engineBusy(context.Background(), log, c.in, none); got != c.want {
			t.Errorf("%s: busy = %v, want %v", c.name, got, c.want)
		}
	}
	if !engineBusy(context.Background(), log, fakeCounts{}, func() int { return 1 }) {
		t.Error("a request in flight is not busy")
	}
}
