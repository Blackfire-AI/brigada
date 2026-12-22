package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// releaseSHAAsked is the commit the tests ask for.
const releaseSHAAsked = "0123abcdef4567"

// newReleaseEnv is an issue env whose project allows releases: gate_release
// auto and a land target off the default branch.
func newReleaseEnv(t *testing.T) *issueEnv {
	t.Helper()
	e := newIssueEnv(t, false)
	e.setting("gate_release", `"auto"`)
	e.setting("land_target", `"staging"`)
	return e
}

// setting writes one of the project's settings as JSON, past the checks of
// SetProjectSettings.
func (ie *issueEnv) setting(key, value string) {
	ie.t.Helper()
	ie.exec("UPDATE projects SET settings = json_set(settings, '$.' || ?, json(?)) WHERE id = ?", key, value, ie.project)
}

func (ie *issueEnv) request(issues ...int) (ReleaseRequested, error) {
	return ie.eng.RequestRelease(ie.ctx, ReleaseRequest{Project: ie.project, SHA: releaseSHAAsked, Issues: issues})
}

// refusedRelease asserts err is a release refusal holding want, and that the
// store holds the releases and the events it held before.
func (ie *issueEnv) refusedRelease(name string, err error, want string, releases, events int64) {
	ie.t.Helper()
	if !errors.Is(err, ErrReleaseRefused) || errors.Is(err, ErrIssueRead) || !strings.Contains(fmt.Sprint(err), want) {
		ie.t.Errorf("%s: err = %v; want a release refusal with %q", name, err, want)
	}
	if r, ev := ie.int("SELECT COUNT(*) FROM releases"), ie.int("SELECT COUNT(*) FROM events"); r != releases || ev != events {
		ie.t.Errorf("%s: %d releases and %d events, want %d and %d", name, r, ev, releases, events)
	}
}

// TestReleaseRequestRefusals: every refusal names its reason and leaves no
// row and no event.
func TestReleaseRequestRefusals(t *testing.T) {
	many := make([]int, maxReleaseIssues+1)
	for i := range many {
		many[i] = i + 1
	}
	allowed := map[string]string{"gate_release": `"auto"`, "land_target": `"staging"`, "require_issue": "false", "tracker": "null"}
	cases := []struct {
		name, want string
		settings   map[string]string
		sha        string
		issues     []int
		reads      int32 // the forge reads the refusal may take
	}{
		{name: "gate never", settings: map[string]string{"gate_release": `"never"`}, want: "gate_release is never"},
		{name: "gate unset", settings: map[string]string{"gate_release": "null"}, want: "gate_release is never"},
		{name: "land target unset", settings: map[string]string{"land_target": "null"}, want: "nothing to release"},
		{name: "land target is the default branch", settings: map[string]string{"land_target": `"main"`}, want: "nothing to release"},
		{name: "sha of 6", sha: "abcdef", want: "7 to 40 hexadecimal digits"},
		{name: "sha of 41", sha: strings.Repeat("a", 41), want: "7 to 40 hexadecimal digits"},
		{name: "sha not hex", sha: "staging", want: "7 to 40 hexadecimal digits"},
		{name: "51 issues", issues: many, want: "at most 50 issues, and this request names 51"},
		{name: "issue zero", issues: []int{0}, want: "0 is not an issue number"},
		{name: "a pull request", issues: []int{7, 31}, want: "31 is a pull request", reads: 2},
		{name: "a missing number", issues: []int{57, 7}, want: "issue 57 does not exist", reads: 1},
		{name: "a forge error", issues: []int{40}, want: "the tracker could not be read, so the issues could not be checked: gh is not logged in", reads: 1},
		{name: "no answer", issues: []int{41}, want: "the tracker gave no answer", reads: 1},
		{name: "tracker none", settings: map[string]string{"tracker": `"none"`}, issues: []int{7}, want: "no forge is read"},
		{name: "require_issue", settings: map[string]string{"require_issue": "true"}, want: "require_issue is on"},
	}
	e := newReleaseEnv(t)
	e.answer(31, &Issue{Number: 31, State: "open", PullRequest: true}, nil)
	e.answer(57, nil, fmt.Errorf("%w (gh: Not Found)", ErrIssueNotFound))
	e.answer(40, nil, fmt.Errorf("%w: gh is not logged in on the engine's host", ErrIssueRead))
	e.answer(41, nil, nil)
	for _, c := range cases {
		for k, v := range allowed {
			e.setting(k, v)
		}
		for k, v := range c.settings {
			e.setting(k, v)
		}
		sha := c.sha
		if sha == "" {
			sha = releaseSHAAsked
		}
		events, reads := e.int("SELECT COUNT(*) FROM events"), e.calls.Load()
		_, err := e.eng.RequestRelease(e.ctx, ReleaseRequest{Project: e.project, SHA: sha, Issues: c.issues})
		e.refusedRelease(c.name, err, c.want, 0, events)
		if got := e.calls.Load() - reads; got != c.reads {
			t.Errorf("%s: %d forge reads, want %d", c.name, got, c.reads)
		}
	}
}

// TestReleaseRequestIssueTimeout: the issues are read under one deadline,
// and its passing refuses the request.
func TestReleaseRequestIssueTimeout(t *testing.T) {
	e := newReleaseEnv(t)
	e.eng.issueBound = time.Millisecond
	e.answers[7] = func(ctx context.Context) (*Issue, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	events := e.int("SELECT COUNT(*) FROM events")
	_, err := e.request(7, 8)
	e.refusedRelease("timeout", err, "the read took longer than 1ms", 0, events)
	if n := e.calls.Load(); n != 1 {
		t.Errorf("forge reads = %d, want the second issue never read", n)
	}
}

// TestReleaseRequestAccepted: the user's request with a closed issue named
// twice is one row in state requested, one event marked as the user's and
// the queued job of its merge phase, named on the row; a second request is
// refused naming the first, until it settles.
func TestReleaseRequestAccepted(t *testing.T) {
	e := newReleaseEnv(t)
	e.answer(12, &Issue{Number: 12, State: "closed"}, nil)
	res, err := e.request(12, 7, 12)
	if err != nil || res.ReleaseID == 0 || res.State != "requested" {
		t.Fatalf("request = %+v, %v; want an accepted release", res, err)
	}
	if n := e.calls.Load(); n != 2 {
		t.Errorf("forge reads = %d, want each number once", n)
	}
	row := e.str(`SELECT requester || '|' || COALESCE(requester_role_id, 'none') || '|' || requester_address || '|' || sha || '|' || resolved_sha || '|' ||
		issues || '|' || land_target || '|' || default_branch || '|' || state || '|' || outcome || '|' || push_unclear || '|' || COALESCE(approved_gate, 'none')
		FROM releases WHERE id = ? AND project_id = ?`, res.ReleaseID, e.project)
	if want := "user|none||" + releaseSHAAsked + "||[12,7]|staging|main|requested||0|none"; row != want {
		t.Errorf("row = %q, want %q", row, want)
	}
	payload := e.str("SELECT payload FROM events WHERE kind = 'release_requested' AND project_id = ?", e.project)
	if want := fmt.Sprintf(`{"caller":"user","issue_numbers":[12,7],"release":%d,"sha":%q}`, res.ReleaseID, releaseSHAAsked); payload != want {
		t.Errorf("event = %s, want %s", payload, want)
	}
	job := e.str(`SELECT j.kind || '|' || j.key || '|' || j.labels || '|' || j.prompt || '|' || j.status || '|' || COALESCE(j.task_id, 'none')
		FROM jobs j JOIN releases r ON r.candidate_job = j.id WHERE r.id = ?`, res.ReleaseID)
	if want := fmt.Sprintf(`release|release:%d|["git"]|{"release":%d,"phase":"merge"}|queued|none`, e.project, res.ReleaseID); job != want {
		t.Errorf("job = %q, want %q", job, want)
	}

	events := e.int("SELECT COUNT(*) FROM events")
	_, err = e.request()
	e.refusedRelease("second", err, fmt.Sprintf("release %d of the project is live (requested)", res.ReleaseID), 1, events)
	if !errors.Is(err, ErrReleaseLive) {
		t.Errorf("second: err = %v; want ErrReleaseLive", err)
	}
	e.exec("UPDATE releases SET state = 'settled', outcome = 'red', settled_at = ? WHERE id = ?", seedTS, res.ReleaseID)
	if next, err := e.request(); err != nil || next.ReleaseID <= res.ReleaseID {
		t.Errorf("after the first settled = %+v, %v; want a new release", next, err)
	}
}

// TestReleaseRequestChecksAgain: what changes while the issues are read is
// seen by the write transaction, which refuses and records nothing.
func TestReleaseRequestChecksAgain(t *testing.T) {
	for name, c := range map[string]struct {
		change   func(e *issueEnv)
		want     string
		releases int64
	}{
		"the gate": {func(e *issueEnv) { e.setting("gate_release", `"never"`) }, "gate_release is never", 0},
		"a live release": {func(e *issueEnv) {
			e.exec(`INSERT INTO releases (id, project_id, requester, sha, land_target, default_branch, created_at, updated_at)
				VALUES (77, ?, 'user', 'abc1234', 'staging', 'main', ?, ?)`, e.project, seedTS, seedTS)
		}, "release 77 of the project is live", 1},
		"the tracker": {func(e *issueEnv) { e.setting("tracker", `"github"`) }, "tracker changed", 0},
	} {
		e := newReleaseEnv(t)
		e.eng.releaseBeforeWrite = func() { c.change(e) }
		events := e.int("SELECT COUNT(*) FROM events")
		_, err := e.request(7)
		e.refusedRelease(name, err, c.want, c.releases, events)
	}
}
