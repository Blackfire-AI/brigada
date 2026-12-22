package engine

import (
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/turn"
)

// seedForemanBacklog writes count pending judgment events of about size
// bytes each without waking a turn, so the next evaluation sees them all.
func seedForemanBacklog(t *testing.T, e *env, count, size int, wake bool) {
	t.Helper()
	err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		for i := 0; i < count; i++ {
			if err := inboxEventTx(tx, evTaskNeedsHelp, e.project, e.task, 0,
				eventPayload{Question: fmt.Sprintf("event %02d %s", i, strings.Repeat("x", size))}, e.clock.Now()); err != nil {
				return err
			}
		}
		if wake {
			_, err := e.eng.wakeOutcomeTx(tx, e.project, e.clock.Now())
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed the foreman backlog: %v", err)
	}
}

// inboxSectionOf cuts the rendered inbox out of a composed prompt: from
// the first event block, waiting line or user-message framing to the end.
func inboxSectionOf(prompt string) string {
	start := len(prompt)
	for _, marker := range []string{"\n<event>\n", "\nAny <event> blocks above"} {
		if i := strings.Index(prompt, marker); i >= 0 && i < start {
			start = i
		}
	}
	if start == len(prompt) {
		return ""
	}
	return prompt[start:]
}

func assertInboxBounded(t *testing.T, prompt string) {
	t.Helper()
	if n := len(inboxSectionOf(prompt)); n > turn.InboxBound {
		t.Fatalf("the prompt's inbox text is %d bytes, want at most %d", n, turn.InboxBound)
	}
}

// carriedEventNumbers reads the sequence numbers "event NN" of the event
// blocks in a prompt, in order.
var backlogEventRe = regexp.MustCompile(`(?m)^task_needs_help task \d+ [^:]*: event (\d+) x+`)

func carriedEventNumbers(prompt string) []int {
	var out []int
	for _, m := range backlogEventRe.FindAllStringSubmatch(prompt, -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, n)
	}
	return out
}

func TestForemanInboxBoundAcrossTurns(t *testing.T) {
	e := newEnv(t)
	const total = 40
	seedForemanBacklog(t, e, total, 5000, true)

	seen := map[int]int{}
	var order []int
	for turnNo := 1; len(seen) < total && turnNo <= 12; turnNo++ {
		if turnNo == 2 {
			// While turn 2 runs, a user message arrives: it claims the
			// next turn's budget before the older waiting events.
			if _, err := e.eng.AskForeman(e.ctx, "", "stop and report", "cli"); err != nil {
				t.Fatalf("ask: %v", err)
			}
			if e.foremanJobs() != 2 {
				t.Fatalf("a turn was queued while turn 2 ran")
			}
		}
		g := e.leaseForeman()
		prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
		assertInboxBounded(t, prompt)
		nums := carriedEventNumbers(prompt)
		if len(nums) == 0 {
			t.Fatalf("turn %d carried no events", turnNo)
		}
		if turnNo == 1 && !strings.Contains(prompt, "events wait (oldest from") {
			t.Errorf("turn 1 lacks the waiting line:\n%s", prompt[len(prompt)-400:])
		}
		if turnNo == 3 && !strings.Contains(prompt, "stop and report") {
			t.Errorf("turn 3 lacks the user message that arrived behind the backlog")
		}
		order = append(order, nums...)
		for _, n := range nums {
			seen[n]++
		}
		// Only the rows the prompt carried are delivered to this turn;
		// the rest are still pending while it runs.
		msgs := strings.Count(prompt, "\n<user-message>\n")
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE job_id = ? AND state = 'delivered'", g.JobID); got != int64(len(nums)+msgs) {
			t.Fatalf("turn %d carries %d events and %d messages but %d rows are delivered to it", turnNo, len(nums), msgs, got)
		}
		if turnNo == 1 {
			if pending := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); pending == 0 {
				t.Fatal("the 200 KB backlog left nothing pending after turn 1")
			}
		}
		if ans := e.complete(g, Completion{Result: "judged"}); ans != AnsOK {
			t.Fatalf("complete turn %d: %s", turnNo, ans)
		}
	}
	if len(seen) != total {
		t.Fatalf("turns delivered %d distinct events, want %d", len(seen), total)
	}
	for i := 0; i < total; i++ {
		if seen[i] != 1 {
			t.Errorf("event %d delivered %d times, want once", i, seen[i])
		}
		if order[i] != i {
			t.Fatalf("events arrived out of order: %v", order)
		}
	}
	if left := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state <> 'consumed'"); left != 0 {
		t.Errorf("%d rows left unconsumed at the end", left)
	}
}

func TestAttachInboxBoundAndRelease(t *testing.T) {
	t.Run("events read consumes exactly what it returns", func(t *testing.T) {
		e := newEnv(t)
		const total = 40
		seedForemanBacklog(t, e, total, 5000, false)
		res := e.attach(false)
		assertInboxBounded(t, res.Prompt)
		carried := carriedEventNumbers(res.Prompt)
		if len(carried) == 0 || len(carried) == total {
			t.Fatalf("the opening prompt carried %d events, want a bounded prefix", len(carried))
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE hold_id = ? AND state = 'delivered'", res.HoldID); got != int64(len(carried)) {
			t.Fatalf("hold %d holds %d rows, want the %d the opening prompt carried", res.HoldID, got, len(carried))
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got != int64(total-len(carried)) {
			t.Fatalf("pending after attach = %d, want %d", got, total-len(carried))
		}
		read, err := e.eng.ForemanEvents(e.ctx, e.project)
		if err != nil {
			t.Fatalf("events read: %v", err)
		}
		if len(read.Events) != total-len(carried) {
			t.Fatalf("events read returned %d rows, want the %d still pending", len(read.Events), total-len(carried))
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got != 0 {
			t.Fatalf("pending after the events read = %d, want none", got)
		}
		// New events during the chat stay pending through releaseAttach
		// and wake the next turn.
		seedForemanBacklog(t, e, 2, 10, false)
		if ans := e.releaseAttach(res.HoldID, "chat-1"); ans != AnsOK {
			t.Fatalf("release: %s", ans)
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state IN ('pending', 'delivered')"); got != 2 {
			t.Fatalf("unconsumed after detach = %d, want the 2 new events", got)
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed'"); got != int64(total) {
			t.Fatalf("consumed = %d, want the %d read by the opening prompt and events", got, total)
		}
		next := e.leaseForeman()
		if got := carriedEventNumbers(e.str("SELECT prompt FROM jobs WHERE id = ?", next.JobID)); len(got) != 2 {
			t.Errorf("the turn after detach carries %v, want the 2 events that arrived during the chat", got)
		}
	})

	t.Run("without an events read the backlog rides the next turn", func(t *testing.T) {
		e := newEnv(t)
		const total = 40
		seedForemanBacklog(t, e, total, 5000, false)
		res := e.attach(false)
		carried := carriedEventNumbers(res.Prompt)
		e.releaseAttach(res.HoldID, "chat-1")
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed'"); got != int64(len(carried)) {
			t.Fatalf("detach consumed %d rows, want the %d the opening prompt carried", got, len(carried))
		}
		if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state IN ('pending', 'delivered')"); got != int64(total-len(carried)) {
			t.Fatalf("detach left %d unconsumed, want %d", got, total-len(carried))
		}
		g := e.leaseForeman()
		prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
		assertInboxBounded(t, prompt)
		nums := carriedEventNumbers(prompt)
		if len(nums) == 0 || nums[0] != carried[len(carried)-1]+1 {
			t.Fatalf("the turn after detach starts at %v, want right after %v", nums, carried)
		}
	})
}

func TestForemanFreshPreviewMatchesBoundedSelection(t *testing.T) {
	e := newEnv(t)
	e.setForemanSession("sess-1")
	seedForemanBacklog(t, e, 40, 5000, true)
	g := e.leaseForeman()
	prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
	if g.FreshPrompt == "" {
		t.Fatal("the resumed turn got no fresh fallback prompt")
	}
	if got, want := carriedEventNumbers(g.FreshPrompt), carriedEventNumbers(prompt); !equalInts(got, want) {
		t.Errorf("fresh prompt events = %v, want the delivered selection %v", got, want)
	}
	if len(inboxSectionOf(g.FreshPrompt)) > turn.InboxBound {
		t.Errorf("fresh prompt inbox exceeds the bound")
	}
	// Recompose the queued turn on a model switch: the recomposed prompt
	// must carry the same bounded selection too.
	if _, err := e.eng.SetProjectForeman(e.ctx, envRepo, "claude", "opus"); err != nil {
		t.Fatalf("switch the foreman: %v", err)
	}
	recomposed := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
	if got, want := carriedEventNumbers(recomposed), carriedEventNumbers(prompt); !equalInts(got, want) {
		t.Errorf("recomposed prompt events = %v, want %v", got, want)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
