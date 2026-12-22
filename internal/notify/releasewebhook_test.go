package notify

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestLoopReleaseRejectedWebhook walks a user release's rejection and a
// role release's settlement through the delivery loop with the webhook
// on: the operator's relay gets the one rejection post with the banner's
// words and the log's fields, while release_requested, release_rejected
// and a role requester's release_settled post nothing.
func TestLoopReleaseRejectedWebhook(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, ctx, filepath.Join(t.TempDir(), "store.db"))
	defer st.Close()
	seedProject(t, ctx, st)
	r := newRelay(t)
	fake := &Fake{}
	loop := NewLoop(st, fake, nil).WithWebhook(r.hook())

	const sha = "0123456789abcdef0123456789abcdef01234567"
	appendEvent(t, ctx, st, "release_requested", 1, 0,
		`{"caller":"user","release":7,"sha":"`+sha+`"}`)
	appendEvent(t, ctx, st, "release_rejected", 1, 0,
		`{"caller":"user","release":7,"sha":"`+sha+`"}`)
	last := appendEvent(t, ctx, st, KindReleaseSettled, 1, 0,
		`{"caller":"user","release":7,"sha":"`+sha+`","land_target":"staging","default_branch":"main","outcome":"rejected","reason":"rejected by the user"}`)
	// A historical role-requested release settling sends the operator no
	// webhook either: releaseWords answers only a user requester.
	appendEvent(t, ctx, st, KindReleaseSettled, 1, 0,
		`{"caller":"role","from":"a/lead","release":8,"sha":"`+sha+`","default_branch":"main","outcome":"rejected","reason":"rejected by the user"}`)

	if err := loop.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	wantText := "release 7: rejected 0123456789ab: rejected by the user"
	waitFor(t, "the rejected release's webhook post", func() bool {
		return len(r.received()) >= 1
	})
	// Once the cursor is past the last event every post the log will
	// produce has been queued, and the single worker posts in order.
	waitFor(t, "the notify cursor to pass the last event", func() bool {
		var cursor int64
		if err := st.View(ctx, func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT COALESCE(notify_cursor, 0) FROM meta WHERE id = 1").Scan(&cursor)
		}); err != nil {
			t.Fatalf("read notify cursor: %v", err)
		}
		return cursor >= last
	})

	posts := r.received()
	if len(posts) != 1 {
		t.Fatalf("webhook posts = %d, want exactly one (posts: %+v)", len(posts), posts)
	}
	p := posts[0]
	if p.Path != "/hook" {
		t.Errorf("post path = %q, want /hook", p.Path)
	}
	if p.Body.Kind != KindReleaseSettled || p.Body.Text != wantText ||
		p.Body.Project != "https://example.com/r.git" || p.Body.Task != 0 || p.Body.Plan != 0 || p.Body.Time == "" {
		t.Errorf("webhook body = %+v, want release_settled with %q", p.Body, wantText)
	}
	if notes := fake.Notes(); len(notes) != 1 || notes[0] != (Note{title, wantText}) {
		t.Errorf("banners = %+v, want the one rejection banner", notes)
	}
}
