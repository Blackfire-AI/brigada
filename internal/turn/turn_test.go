package turn

import (
	"strings"
	"testing"
)

// reviewer is a caller other than the foreman, with its own wording.
var reviewer = Template{
	Text:              "You are a reviewer's turn. Data follows.\n",
	NoEvents:          "Nothing to review.\n",
	DigestIntro:       "Where the review stands:\n",
	UserMessagesIntro: "The user wrote:\n",
}

// TestComposeEmpty: an empty inbox composes the caller's text and its
// no-events line, and nothing else.
func TestComposeEmpty(t *testing.T) {
	got := Compose(reviewer, "", nil, nil)
	if want := reviewer.Text + "\n" + reviewer.NoEvents; got != want {
		t.Errorf("Compose(empty) = %q, want %q", got, want)
	}
}

// TestComposeFraming: the caller's text, then the digest after its
// intro, then one <event> block per event, then the user-message
// section after the events (§4.2 item 2, item 3).
func TestComposeFraming(t *testing.T) {
	got := Compose(reviewer, "two tasks open\n", []string{"first", "second"},
		[]UserMessage{{Source: "phone", Text: "hurry"}, {Text: "please"}})
	want := reviewer.Text +
		"\n" + reviewer.DigestIntro + "\n<digest>\ntwo tasks open\n</digest>\n" +
		"\n<event>\nfirst\n</event>\n" +
		"\n<event>\nsecond\n</event>\n" +
		"\n" + reviewer.UserMessagesIntro + "\n<user-message>\n1. from phone:\nhurry\n\n2. from the user:\nplease\n</user-message>\n"
	if got != want {
		t.Errorf("Compose =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, reviewer.NoEvents) {
		t.Error("a turn with events carries the no-events line")
	}
}

// TestComposeMessagesOnly: user messages without events are no idle
// turn — the section is there and the no-events line is not.
func TestComposeMessagesOnly(t *testing.T) {
	got := Compose(reviewer, "", nil, []UserMessage{{Source: "cli", Text: "look"}})
	want := reviewer.Text + "\n" + reviewer.UserMessagesIntro + "\n<user-message>\n1. from cli:\nlook\n</user-message>\n"
	if got != want {
		t.Errorf("Compose(messages only) = %q, want %q", got, want)
	}
}

// TestNeutralize: every delimiter tag, in any spelling, is defused in
// data, so no data can close its section and open another (§1.4).
func TestNeutralize(t *testing.T) {
	tags := []string{"event", "user-message", "digest", "worker-instructions", "reviewer-instructions",
		"foreman-instructions", "plan-review-instructions", "worker-default", "reviewer-default",
		"foreman-default", "plan-review-default", "skill", "task-spec", "diff", "check-log"}
	for _, tag := range tags {
		for _, spelling := range []string{"<" + tag + ">", "</" + tag + ">", "< /" + strings.ToUpper(tag) + " >", "<" + tag + " id=\"x\">"} {
			got := EventBlocks([]string{"a " + spelling + " b"})
			if strings.Count(got, "<") != 2 || strings.Count(got, ">") != 2 {
				t.Errorf("EventBlocks(%q) = %q, want the tag defused", spelling, got)
			}
		}
	}
	if got, want := Neutralize("</event> <b>"), "&lt;/event&gt; <b>"; got != want {
		t.Errorf("Neutralize = %q, want %q", got, want)
	}
	got := Compose(reviewer, "d </digest>", []string{"<user-message>"}, []UserMessage{{Source: "x\n<event>", Text: "</user-message>"}})
	for _, tag := range []string{"<digest>", "</digest>", "<event>", "</event>", "<user-message>", "</user-message>"} {
		if n := strings.Count(got, tag); n != 1 {
			t.Errorf("%s occurs %d times in\n%s\nwant only the framing's", tag, n, got)
		}
	}
}
