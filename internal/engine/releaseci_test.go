package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const ciToken = "s3cret-forge-token"

// ciEnv is a release env whose project reads a fake forge, with one release
// in ci_wait.
type ciEnv struct {
	*issueEnv
	forge *giteaForge
	path  string // the status route of the release's candidate
	id    int64
	reads atomic.Int32 // the reads begun: the requests of page 1
}

func newCIEnv(t *testing.T) *ciEnv {
	t.Helper()
	e := &ciEnv{issueEnv: newReleaseJobEnv(t), forge: newGiteaForge(t)}
	e.eng.cfg.TrackerToken = func(string) (string, bool, error) { return ciToken, true, nil }
	// These tests cover the wait itself; the gate has its own. ask lets this
	// release, the user's own, go on to its push, and holds it after byRole.
	e.setting("gate_release", `"ask"`)
	e.setting("tracker", `"gitea"`)
	e.setting("tracker_url", strconv.Quote(e.forge.srv.URL))
	owner, repo, err := giteaParts(issueRepoGH)
	if err != nil {
		t.Fatal(err)
	}
	e.path = fmt.Sprintf("/api/v1/repos/%s/%s/commits/%s/status", owner, repo, releaseM)
	e.statuses(50)
	e.id = e.waiting()
	return e
}

// waiting requests a release and brings it to ci_wait.
func (e *ciEnv) waiting() int64 {
	e.t.Helper()
	id := e.mustRequest()
	e.answerMerge(id, mergedRecord(id))
	return id
}

// byRole makes the release a role's request.
func (e *ciEnv) byRole() {
	e.t.Helper()
	e.exec("UPDATE releases SET requester = 'role', requester_address = ? WHERE id = ?", releaseLead, e.id)
}

// releaseLead is the address of the role byRole names.
const releaseLead = "example.invalid/brigada/lead"

func status(id int64, context, state string) giteaCommitStatus {
	return giteaCommitStatus{ID: id, Context: context, State: state, TargetURL: fmt.Sprintf("/o/r/actions/runs/%d", id)}
}

// statuses makes the forge list these statuses, newest first, perPage at a
// time. Like an older forge it counts the page alone in total_count and
// gives the state of the page alone.
func (e *ciEnv) statuses(perPage int, list ...giteaCommitStatus) {
	e.answerCI(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		from := min((page-1)*perPage, len(list))
		got := list[from:min(from+perPage, len(list))]
		state := ""
		if len(got) > 0 {
			state = "success"
		}
		for _, s := range got {
			if s.State != "success" {
				state = s.State
			}
		}
		_ = json.NewEncoder(w).Encode(giteaCombinedStatus{State: state, TotalCount: len(got), Statuses: got})
	})
}

func (e *ciEnv) answerCI(answer http.HandlerFunc) {
	e.forge.mu.Lock()
	defer e.forge.mu.Unlock()
	e.forge.answers[e.path] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			e.reads.Add(1)
		}
		answer(w, r)
	}
}

func (e *ciEnv) fails(code int) {
	e.answerCI(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"message":"token %s refused, request %d"}`, ciToken, time.Now().UnixNano())
	})
}

// minute passes n minutes, a sweep every half one, each CI read finished
// before the next sweep.
func (e *ciEnv) minute(n int) {
	e.t.Helper()
	for range 2 * n {
		e.clock.Advance(30 * time.Second)
		e.mustSweep()
		e.eng.WaitReleaseCI()
	}
}

// ciEvents are the release_ci events of the release, oldest first.
func (e *ciEnv) ciEvents() []eventPayload {
	e.t.Helper()
	var out []eventPayload
	for i := range e.int("SELECT COUNT(*) FROM events WHERE kind = 'release_ci'") {
		var p eventPayload
		if err := json.Unmarshal([]byte(e.str("SELECT payload FROM events WHERE kind = 'release_ci' ORDER BY id LIMIT 1 OFFSET ?", i)), &p); err != nil {
			e.t.Fatal(err)
		}
		if p.Release == e.id {
			out = append(out, p)
		}
	}
	return out
}

func (e *ciEnv) row() string {
	e.t.Helper()
	return e.str("SELECT state || '|' || ci_result FROM releases WHERE id = ?", e.id)
}

func (e *ciEnv) awaiting() int {
	e.t.Helper()
	n, err := e.eng.ReleasesAwaitingCI(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// TestReleaseCIJudgement: what one read of the forge's list makes of the
// release, with and without required contexts, over one page and two.
func TestReleaseCIJudgement(t *testing.T) {
	for _, c := range []struct {
		name     string
		perPage  int
		list     []giteaCommitStatus
		required string
		want     string // the row's state and result
		reason   string // in ci_reason
	}{
		{name: "one success", perPage: 50, list: []giteaCommitStatus{status(1, "build", "success")}, want: "pushing|green"},
		{name: "one success and one pending", perPage: 50, list: []giteaCommitStatus{status(2, "lint", "pending"), status(1, "build", "success")},
			want: "ci_wait|pending", reason: "not successful yet: lint"},
		{name: "no status", perPage: 50, want: "ci_wait|pending", reason: "lists no status"},
		{name: "a warning", perPage: 50, list: []giteaCommitStatus{status(1, "build", "warning")}, want: "ci_wait|pending", reason: "not successful yet: build"},
		{name: "a failure beside a pending one", perPage: 50, list: []giteaCommitStatus{status(2, "lint", "pending"), status(1, "build", "failure")},
			want: "settled|red", reason: "build: failure"},
		{name: "an error", perPage: 50, list: []giteaCommitStatus{status(1, "build", "error")}, want: "settled|red", reason: "build: error"},
		{name: "a later success of a failed context", perPage: 50, list: []giteaCommitStatus{status(7, "build", "pending"), status(3, "build", "failure")},
			want: "ci_wait|pending", reason: "not successful yet: build"},
		{name: "a required context missing", perPage: 50, list: []giteaCommitStatus{status(1, "build", "success")}, required: `["build","ci / lint (push)"]`,
			want: "ci_wait|pending", reason: "required and missing: ci / lint (push)"},
		{name: "a required context skipped", perPage: 50, list: []giteaCommitStatus{status(2, "lint", "skipped"), status(1, "build", "success")}, required: `["lint"]`,
			want: "ci_wait|pending", reason: "not successful yet: lint"},
		{name: "a required failure on page 2", perPage: 2, list: []giteaCommitStatus{status(3, "a", "success"), status(2, "b", "success"), status(1, "lint", "failure")},
			required: `["lint"]`, want: "settled|red", reason: "lint: failure"},
		{name: "a pending status on page 2", perPage: 2, list: []giteaCommitStatus{status(3, "a", "success"), status(2, "b", "success"), status(1, "lint", "pending")},
			want: "ci_wait|pending", reason: "not successful yet: lint"},
		{name: "a required success on page 2", perPage: 2, list: []giteaCommitStatus{status(3, "a", "success"), status(2, "b", "success"), status(1, "lint", "success")},
			required: `["lint"]`, want: "pushing|green"},
		{name: "a list that moved under the read", perPage: 2, list: []giteaCommitStatus{status(3, "a", "success"), status(2, "b", "success"), status(2, "b", "success")},
			want: "ci_wait|pending", reason: "changed while they were read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCIEnv(t)
			e.statuses(c.perPage, c.list...)
			if c.required != "" {
				e.setting("release_required_checks", c.required)
			}
			e.minute(1)
			if got := e.row(); got != c.want {
				t.Errorf("the release is %s, want %s", got, c.want)
			}
			if why := e.str("SELECT ci_reason FROM releases WHERE id = ?", e.id); !strings.Contains(why, c.reason) || (c.reason == "") != (why == "") {
				t.Errorf("ci_reason = %q, want %q", why, c.reason)
			}
			for _, r := range e.forge.seen() {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+ciToken {
					t.Errorf("request %s with Authorization %q", r.Method, r.Header.Get("Authorization"))
				}
			}
		})
	}
}

// TestReleaseCIShortList: a list shorter than the forge's own count is a
// read that failed, never a green one.
func TestReleaseCIShortList(t *testing.T) {
	e := newCIEnv(t)
	e.answerCI(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"state":"success","total_count":3,"statuses":[{"id":1,"status":"success","context":"build"}]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	})
	e.minute(1)
	if got, why := e.row(), e.str("SELECT ci_reason FROM releases WHERE id = ?", e.id); got != "ci_wait|error" || !strings.Contains(why, "1 of 3 statuses") {
		t.Errorf("the release is %s: %s", got, why)
	}
}

// TestReleaseCIRedSettles: red ends the release with the failing status's
// URL, queues nothing and records release_ci and release_settled once.
func TestReleaseCIRedSettles(t *testing.T) {
	e := newCIEnv(t)
	e.statuses(50, status(9, "ci / build (push)", "failure"), status(8, "lint", "success"))
	e.minute(3)
	page := e.forge.srv.URL + "/o/r/actions/runs/9"
	p := e.settled(e.id)
	if p.Outcome != "red" || p.CIResult != "red" || p.CIURL != page || !strings.Contains(p.Reason, page) || !strings.Contains(p.Reason, "ci / build (push): failure") || p.Commit != releaseM {
		t.Errorf("release_settled = %+v", p)
	}
	if ev := e.ciEvents(); len(ev) != 1 || ev[0].Outcome != "red" || ev[0].CIURL != page || ev[0].Commit != releaseM || ev[0].SHA != releaseFull {
		t.Errorf("release_ci = %+v", ev)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = 'default_branch_corrected' OR kind = 'release_approved'"); n != 0 || e.liveReleaseJobs() != 0 {
		t.Errorf("%d events and %d live jobs, want the default branch left alone", n, e.liveReleaseJobs())
	}
	if n := e.reads.Load(); n != 1 {
		t.Errorf("the forge was read %d times, want once", n)
	}
	if e.awaiting() != 0 {
		t.Error("a settled release still counts as waiting for CI")
	}
}

// TestReleaseCIGreenIsFinal: green is stored with its page, recorded once
// and never read again, whatever the forge says later and however late it
// gets; the release stays live, held, and no longer keeps the engine up.
func TestReleaseCIGreenIsFinal(t *testing.T) {
	e := newCIEnv(t)
	e.byRole()
	if e.awaiting() != 1 {
		t.Error("a release in ci_wait is not counted")
	}
	e.statuses(50, status(1, "build", "success"))
	e.minute(1)
	owner, repo, _ := giteaParts(issueRepoGH)
	page := fmt.Sprintf("%s/%s/%s/commit/%s", e.forge.srv.URL, owner, repo, releaseM)
	if ev := e.ciEvents(); len(ev) != 1 || ev[0].Outcome != "green" || ev[0].CIURL != page {
		t.Fatalf("release_ci = %+v, want green with %s", ev, page)
	}
	reads := e.reads.Load()
	e.statuses(50, status(2, "build", "failure"))
	e.elapseJump(2 * time.Hour)
	e.minute(70)
	if got := e.row(); got != "held|green" || e.str("SELECT ci_url FROM releases WHERE id = ?", e.id) != page {
		t.Errorf("the release is %s", got)
	}
	if n := e.reads.Load(); n != reads {
		t.Errorf("a green release was read again, %d times", n-reads)
	}
	// An answer that was on its way when green was stored changes nothing.
	events := e.int("SELECT COUNT(*) FROM events")
	e.late(ciAnswer{result: ciRed, reason: "build: failure"})
	if got := e.row(); got != "held|green" || e.int("SELECT COUNT(*) FROM events") != events {
		t.Errorf("a late answer left the release %s", got)
	}
	if e.awaiting() != 0 {
		t.Error("a green release counts as waiting for CI")
	}
	if _, err := e.request(); err == nil {
		t.Error("a green release is not live")
	}
}

// late stores an answer as a read does that ends now.
func (e *ciEnv) late(a ciAnswer) {
	e.t.Helper()
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return e.eng.storeReleaseCITx(tx, e.id, releaseM, a, e.clock.Now())
	}); err != nil {
		e.t.Fatal(err)
	}
}

// TestReleaseCITimeout: no status until the limit settles the release as
// ci_timeout with the last reason, and not a minute before.
func TestReleaseCITimeout(t *testing.T) {
	e := newCIEnv(t)
	e.setting("release_ci_timeout_minutes", "10")
	e.minute(9)
	if got := e.row(); got != "ci_wait|pending" || len(e.ciEvents()) != 0 {
		t.Fatalf("after 9 minutes the release is %s with %d events", got, len(e.ciEvents()))
	}
	e.minute(2)
	p := e.settled(e.id)
	if p.Outcome != "ci_timeout" || !strings.Contains(p.Reason, "within 10m") || !strings.Contains(p.Reason, "lists no status") {
		t.Errorf("release_settled = %+v", p)
	}
	if ev := e.ciEvents(); len(ev) != 1 || ev[0].Outcome != "ci_timeout" || ev[0].Reason != p.Reason {
		t.Errorf("release_ci = %+v", ev)
	}
	if e.awaiting() != 0 {
		t.Error("a timed out release counts as waiting for CI")
	}
}

// TestReleaseCIForgeErrors: a forge that cannot be read is never green and
// never ends the release before the limit. Its reason names the key and,
// for 401, 403 and 404, the scope, and never the token; it is recorded
// once however often it comes back.
func TestReleaseCIForgeErrors(t *testing.T) {
	for _, c := range []struct {
		name  string
		fail  func(e *ciEnv)
		want  string
		scope bool
	}{
		{"401", func(e *ciEnv) { e.fails(401) }, "HTTP 401 Unauthorized", true},
		{"403", func(e *ciEnv) { e.fails(403) }, "HTTP 403 Forbidden", true},
		{"404", func(e *ciEnv) { e.fails(404) }, "HTTP 404 Not Found", true},
		{"500", func(e *ciEnv) { e.fails(500) }, "HTTP 500 Internal Server Error", false},
		{"not JSON", func(e *ciEnv) {
			e.answerCI(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>"+ciToken) })
		}, "no readable status list", false},
		{"no answer", func(e *ciEnv) {
			e.answerCI(func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) })
		}, "could not be reached: EOF", false},
		{"a timeout", func(e *ciEnv) {
			e.eng.cfg.TrackerHTTP = &http.Client{Transport: timeoutTransport{}}
		}, "the request timed out", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCIEnv(t)
			c.fail(e)
			e.minute(59)
			if got := e.row(); got != "ci_wait|error" {
				t.Fatalf("the release is %s before the limit", got)
			}
			ev := e.ciEvents()
			if len(ev) != 1 || ev[0].Outcome != "error" {
				t.Fatalf("release_ci = %+v, want one error", ev)
			}
			for _, want := range []string{c.want, "tracker." + e.forge.host() + ".token"} {
				if !strings.Contains(ev[0].Reason, want) {
					t.Errorf("reason = %q, want %q in it", ev[0].Reason, want)
				}
			}
			if strings.Contains(ev[0].Reason, "read:repository") != c.scope {
				t.Errorf("reason = %q, the scope named: want %v", ev[0].Reason, c.scope)
			}
			e.minute(2)
			if p := e.settled(e.id); p.Outcome != "ci_timeout" || !strings.Contains(p.Reason, c.want) {
				t.Errorf("release_settled = %+v", p)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE instr(payload, ?) > 0", ciToken) + e.int("SELECT COUNT(*) FROM releases WHERE instr(reason || ci_reason || ci_url, ?) > 0", ciToken); n != 0 {
				t.Errorf("the token is stored %d times", n)
			}
		})
	}
}

// timeoutTransport answers no request in time.
type timeoutTransport struct{}

func (timeoutTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: "Get", URL: "http://forge.invalid/" + ciToken, Err: errTimeout{}}
}

type errTimeout struct{}

func (errTimeout) Error() string   { return "read tcp 192.0.2.1:54321: i/o timeout" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return true }

// TestReleaseCIRecordsChangesOnly: a hundred unchanged polls record one
// event and write nothing more; a changed error records another, and the
// same error back after an answer in between does not.
func TestReleaseCIRecordsChangesOnly(t *testing.T) {
	e := newCIEnv(t)
	e.setting("release_ci_timeout_minutes", "600")
	e.fails(502)
	e.minute(1)
	stored := e.str("SELECT updated_at FROM releases WHERE id = ?", e.id)
	e.minute(100)
	if n := e.reads.Load(); n < 100 || n > 102 {
		t.Errorf("%d reads in 101 minutes, want one a minute", n)
	}
	if ev := e.ciEvents(); len(ev) != 1 {
		t.Fatalf("%d release_ci events after a hundred unchanged polls, want 1", len(ev))
	}
	if at := e.str("SELECT updated_at FROM releases WHERE id = ?", e.id); at != stored {
		t.Error("an unchanged answer wrote the row")
	}
	for _, flap := range []func(){func() { e.statuses(50) }, func() { e.fails(502) }} {
		flap()
		e.minute(1)
	}
	if ev := e.ciEvents(); len(ev) != 1 {
		t.Errorf("%d release_ci events after the same error came back, want 1", len(ev))
	}
	e.fails(503)
	e.minute(2)
	if ev := e.ciEvents(); len(ev) != 2 || !strings.Contains(ev[1].Reason, "HTTP 503") {
		t.Errorf("release_ci = %+v, want the changed error recorded", ev)
	}
}

// TestReleaseCIFaultWords: the port and the time in an error make no new
// one, and another status does.
func TestReleaseCIFaultWords(t *testing.T) {
	if !sameCIFault("read 127.0.0.1:4242 at 10:02", "read 127.0.0.1:5353 at 11:15") {
		t.Error("two ports make two errors")
	}
	g := newGiteaReader(nil, "http://forge.invalid", "")
	if sameCIFault(g.ciFault("HTTP 500 Internal Server Error").reason, g.ciFault("HTTP 502 Bad Gateway").reason) {
		t.Error("two statuses make one error")
	}
	if got := faultCause(fmt.Errorf("dial tcp 192.0.2.1:4242: %w", errors.New("connection refused"))); got != "connection refused" {
		t.Errorf("cause = %q", got)
	}
	g.token = ciToken
	page := "http://forge.invalid/o/r/commit/c"
	for target, want := range map[string]string{
		"":                                  page,
		"/o/r/runs/4":                       "http://forge.invalid/o/r/runs/4",
		"https://ci.invalid/4":              "https://ci.invalid/4",
		"javascript:alert(1)":               page,
		"https://u:p@ci.invalid/4":          page,
		"https://ci.invalid/?t=" + ciToken:  page,
		"/" + strings.Repeat("a", maxCIURL): page,
	} {
		if got := g.statusURL(target, page); got != want {
			t.Errorf("statusURL(%q) = %q, want %q", target, got, want)
		}
	}
}

// TestReleaseCIRestartResumes: a new engine on the same store goes on with
// the wait from its stored start: it completes one, and times out another
// at the limit counted from before the restart.
func TestReleaseCIRestartResumes(t *testing.T) {
	restart := func(e *ciEnv) {
		e.eng.StopReleaseCI()
		e.eng = New(e.st, e.eng.cfg)
		t.Cleanup(e.eng.StopReleaseCI)
	}
	e := newCIEnv(t)
	e.minute(40)
	started := e.str("SELECT ci_wait_started_at FROM releases WHERE id = ?", e.id)
	restart(e)
	e.minute(10)
	if got := e.row(); got != "ci_wait|pending" || e.str("SELECT ci_wait_started_at FROM releases WHERE id = ?", e.id) != started {
		t.Fatalf("after the restart the release is %s and its wait began anew", got)
	}
	e.statuses(50, status(1, "build", "success"))
	e.minute(1)
	if got := e.row(); got != "pushing|green" {
		t.Errorf("the release is %s, want the wait completed", got)
	}

	e = newCIEnv(t)
	e.minute(40)
	restart(e)
	e.minute(21)
	if p := e.settled(e.id); p.Outcome != "ci_timeout" {
		t.Errorf("release_settled = %+v", p)
	}
	reads := e.reads.Load()
	e.eng.StopReleaseCI()
	e.waiting()
	e.minute(2)
	if e.reads.Load() != reads {
		t.Error("a stopped engine read the forge")
	}
}

// TestReleaseCISuspension: a sleep longer than the limit does not time the
// release out, whether the sweep or the read that slept meets it first.
func TestReleaseCISuspension(t *testing.T) {
	e := newCIEnv(t)
	e.minute(30)
	e.clock.Advance(5 * time.Hour)
	e.mustSweep()
	e.eng.WaitReleaseCI()
	if got := e.row(); got != "ci_wait|pending" {
		t.Fatalf("after the sleep the release is %s", got)
	}
	// The next sleep falls into a read: the answer's own write meets it.
	e.answerCI(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			e.clock.Advance(5 * time.Hour)
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	e.clock.Advance(time.Minute)
	e.mustSweep()
	e.eng.WaitReleaseCI()
	if got := e.row(); got != "ci_wait|error" {
		t.Fatalf("after a sleep during a read the release is %s", got)
	}
	e.statuses(50)
	e.minute(20)
	if got := e.row(); got != "ci_wait|pending" {
		t.Errorf("51 minutes awake and the release is %s", got)
	}
	e.minute(12)
	if p := e.settled(e.id); p.Outcome != "ci_timeout" {
		t.Errorf("release_settled = %+v", p)
	}
}

// TestReleaseCISlowForge: a forge that does not answer holds up neither the
// sweep nor a caller, gets no second request meanwhile, and StopReleaseCI
// cuts the read off without storing anything.
func TestReleaseCISlowForge(t *testing.T) {
	e := newCIEnv(t)
	asked := make(chan struct{}, 8)
	e.answerCI(func(_ http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	})
	e.clock.Advance(time.Minute)
	e.mustSweep()
	<-asked
	for range 4 {
		e.clock.Advance(time.Minute)
		e.mustSweep()
	}
	if _, err := e.eng.Status(e.ctx, e.project); err != nil {
		t.Error(err)
	}
	e.eng.StopReleaseCI()
	if n := e.reads.Load(); n != 1 {
		t.Errorf("%d reads at once, want 1", n)
	}
	if got := e.row(); got != "ci_wait|" || len(e.ciEvents()) != 0 {
		t.Errorf("the cut off read left the release %s", got)
	}
}

// TestReleaseCIRemovedProject: a release with no job, in ci_wait or held, is
// live work to a removal. Without cancel it is refused, naming the release, and
// nothing changes; with cancel the release settles once. The removed
// project's release is neither counted nor read, a late answer changes
// nothing, and the project registered again takes a new request.
func TestReleaseCIRemovedProject(t *testing.T) {
	for _, green := range []bool{false, true} {
		t.Run(fmt.Sprintf("green %v", green), func(t *testing.T) {
			e := newCIEnv(t)
			if green {
				e.byRole()
				e.statuses(50, status(1, "build", "success"))
			}
			e.minute(1)
			was, events := e.row(), e.int("SELECT COUNT(*) FROM events")
			_, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, false)
			if !errors.Is(err, ErrProjectBusy) || !strings.Contains(fmt.Sprint(err), fmt.Sprintf("the live release %d;", e.id)) {
				t.Fatalf("remove = %v, want a refusal naming release %d", err, e.id)
			}
			if e.row() != was || e.int("SELECT COUNT(*) FROM events") != events || e.str("SELECT archived_at FROM projects WHERE id = ?", e.project) != "" {
				t.Error("a refused removal changed something")
			}
			if ans, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil || ans != AnsOK {
				t.Fatalf("remove with cancel = %s, %v", ans, err)
			}
			if p := e.settled(e.id); p.Outcome != "error" || p.Reason != "the project was removed" {
				t.Errorf("release_settled = %+v", p)
			}
			events, reads := e.int("SELECT COUNT(*) FROM events"), e.reads.Load()
			e.late(ciAnswer{result: ciGreen})
			e.minute(3)
			if e.awaiting() != 0 || e.reads.Load() != reads || e.int("SELECT COUNT(*) FROM events") != events {
				t.Errorf("after the removal: %d waiting, %d more reads", e.awaiting(), e.reads.Load()-reads)
			}
			e.settled(e.id)
			if _, err := e.eng.SetProjectForeman(e.ctx, issueRepoGH, "claude", "sonnet"); err != nil {
				t.Fatal(err)
			}
			e.mustRequest()
		})
	}
}

// TestReleaseCIOfAnArchivedRow: a release a removal by an older build left
// live is neither counted nor read, and an answer to it is not stored.
func TestReleaseCIOfAnArchivedRow(t *testing.T) {
	e := newCIEnv(t)
	e.exec("UPDATE projects SET archived_at = ? WHERE id = ?", fmtTime(e.clock.Now()), e.project)
	e.minute(2)
	e.late(ciAnswer{result: ciRed, reason: "build: failure"})
	if e.awaiting() != 0 || e.reads.Load() != 0 || e.row() != "ci_wait|" {
		t.Errorf("%d waiting, %d reads, the release is %s", e.awaiting(), e.reads.Load(), e.row())
	}
}

// TestRemovalAndOtherReleases: the removal itself also settles a release an
// older build left in requested with no job and a held one, and never one
// in after_release, which still counts as live work.
func TestRemovalAndOtherReleases(t *testing.T) {
	for state, outcome := range map[string]string{"requested": "error", "held": "error", "after_release": ""} {
		e := newReleaseEnv(t)
		id := e.held(state)
		if _, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, false); !errors.Is(err, ErrProjectBusy) || !strings.Contains(err.Error(), fmt.Sprintf("the live release %d;", id)) {
			t.Errorf("%s: remove = %v", state, err)
		}
		if _, err := e.eng.ArchiveProject(e.ctx, issueRepoGH, true); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if got := e.str("SELECT outcome FROM releases WHERE id = ?", id); got != outcome {
			t.Errorf("a release in %s ended as %q, want %q", state, got, outcome)
		}
	}
}
