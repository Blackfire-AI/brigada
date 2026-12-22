package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// pastBusyTimeout outlasts the store's busy timeout (5 s), so a write
// lock held this long is met as SQLITE_BUSY.
const pastBusyTimeout = 6 * time.Second

// holdWriteLock takes the store's write lock and returns once it is
// held; the returned release gives it up and waits for that.
func (e *env) holdWriteLock() (release func()) {
	holding, let, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- e.st.Update(e.ctx, func(*sql.Tx) error {
			close(holding)
			<-let
			return nil
		})
	}()
	select {
	case <-holding:
	case err := <-done:
		e.t.Errorf("take the write lock: %v", err)
		return func() {}
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(let)
			if err := <-done; err != nil {
				e.t.Errorf("release the write lock: %v", err)
			}
		})
	}
	e.t.Cleanup(release)
	return release
}

// TestIdempotencyBusyPastBoundIs503: a lookup still busy when the bound
// runs out answers a retryable 503, not 500, and the handler never runs.
func TestIdempotencyBusyPastBoundIs503(t *testing.T) {
	e := newEnv(t)
	e.api.idemBusy = 50 * time.Millisecond
	release := e.holdWriteLock()
	acted := 0
	rec := keyedCall(e, "busy-503", func(http.ResponseWriter, *http.Request, identity) { acted++ })
	release()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("lookup on a held store = %d (Retry-After %q) %s, want 503 with Retry-After",
			rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if got := decode[errBody](t, rec.Body.Bytes()); got.Code != codeBusy {
		t.Errorf("error code = %q, want %q", got.Code, codeBusy)
	}
	if acted != 0 {
		t.Errorf("the handler ran %d time(s) past a failed lookup", acted)
	}
}

// keyedCall runs h behind the idempotency wrapper for one keyed POST.
func keyedCall(e *env, key string, h handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/test", strings.NewReader("{}"))
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	e.api.idempotent(h)(rec, req, identity{name: "root"})
	return rec
}

// TestIdempotencyStoreWaitsOutBusy: the store met busy after the handler
// acted is retried until the lock is free, and a repeat replays it.
func TestIdempotencyStoreWaitsOutBusy(t *testing.T) {
	e := newEnv(t)
	acted := 0
	h := func(w http.ResponseWriter, _ *http.Request, _ identity) {
		acted++
		release := e.holdWriteLock()
		time.AfterFunc(pastBusyTimeout, release)
		writeJSON(w, http.StatusOK, answerBody{Answer: "acted"})
	}
	first := keyedCall(e, "store-busy", h)
	again := keyedCall(e, "store-busy", h)
	if first.Code != http.StatusOK || again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
		t.Fatalf("first = %d %s, repeat = %d %s; want the same success", first.Code, first.Body, again.Code, again.Body)
	}
	if acted != 1 {
		t.Errorf("the handler acted %d times, want 1", acted)
	}
	if n := e.count(t, "SELECT COUNT(*) FROM idempotency WHERE key = 'store-busy'"); n != 1 {
		t.Errorf("stored responses = %d, want 1", n)
	}
}

// TestIdempotencyStoreBusyPastBoundAnswersSuccess: once the handler has
// acted, a store that stays busy answers its success and logs, since a
// retryable answer would have the caller act again.
func TestIdempotencyStoreBusyPastBoundAnswersSuccess(t *testing.T) {
	e := newEnv(t)
	e.api.idemBusy = 50 * time.Millisecond
	var logged bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logged, nil))
	release := func() {}
	rec := keyedCall(e, "store-held", func(w http.ResponseWriter, _ *http.Request, _ identity) {
		release = e.holdWriteLock()
		writeJSON(w, http.StatusOK, answerBody{Answer: "acted"})
	})
	release()
	if rec.Code != http.StatusOK || decode[answerBody](t, rec.Body.Bytes()).Answer != "acted" {
		t.Fatalf("store on a held store = %d %s, want the handler's success", rec.Code, rec.Body)
	}
	if !strings.Contains(logged.String(), "idempotency store failed") {
		t.Errorf("the failed store is not logged: %s", logged.String())
	}
}

// TestKeyedCallRetriesBusy: the client repeats a 503 with the same key,
// and the plan it carries is created once.
func TestKeyedCallRetriesBusy(t *testing.T) {
	e := newAuthorityEnv(t)
	e.api.idemBusy = 50 * time.Millisecond
	release := e.holdWriteLock()
	var keys []string
	var codes []int
	rc := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		resp, err := e.client.Transport.RoundTrip(r)
		if err == nil {
			codes = append(codes, resp.StatusCode)
			release() // the lock goes once the first answer is in
		}
		return resp, err
	})}, e.secrets["foreman1"])

	res, err := rc.CreatePlan(context.Background(), PlanCreate{
		Title: "busy plan",
		Tasks: []PlanTask{{Title: "a", Name: "a", Spec: "s", Check: "c", Class: "implement"}},
	}, "retry-key")
	if err != nil || res.PlanID == 0 {
		t.Fatalf("create through a busy store = %+v, %v", res, err)
	}
	if len(codes) != 2 || codes[0] != http.StatusServiceUnavailable || codes[1] != http.StatusOK ||
		keys[0] != "retry-key" || keys[1] != "retry-key" {
		t.Errorf("answers %v under keys %v, want 503 then 200 under one key", codes, keys)
	}
	if n := e.count(t, "SELECT COUNT(*) FROM plans WHERE title = 'busy plan'"); n != 1 {
		t.Errorf("plans named 'busy plan' = %d, want 1", n)
	}
}

// TestClientRetriesOnlyKeyed503: an unkeyed 503 and a keyed non-503 are
// answered at once, and a keyed 503 ends with the budget or the context.
func TestClientRetriesOnlyKeyed503(t *testing.T) {
	calls, status := 0, http.StatusServiceUnavailable
	c := NewClientWithHTTPClient(&http.Client{Transport: funcTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}, "token")
	c.busyBudget = 400 * time.Millisecond
	ctx := context.Background()
	expect := func(name string, ctx context.Context, key string, wantCalls int) {
		t.Helper()
		calls = 0
		err := c.callKeyed(ctx, http.MethodPost, "/v1/test", key, struct{}{}, nil)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != status || calls != wantCalls {
			t.Errorf("%s: %v after %d calls, want status %d after %d", name, err, calls, status, wantCalls)
		}
	}
	expect("unkeyed 503", ctx, "", 1)
	expect("keyed 503 past the budget", ctx, "k", 2)
	done, cancel := context.WithCancel(ctx)
	cancel()
	expect("keyed 503, context over", done, "k", 1)
	status = http.StatusInternalServerError
	expect("keyed 500", ctx, "k", 1)
}
