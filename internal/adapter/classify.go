package adapter

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrorPhrase is one row of an adapter's phrase table: what a failure's
// text looks like, case-insensitively, and the kind it sorts into. The
// first match wins; extend the table, not the code.
type ErrorPhrase struct {
	Kind ErrorKind
	// Phrase is lowercase.
	Phrase string
	// RetryAfter, on a limit row, is how long the limit lasts when its
	// text names no reset of its own: a server-side throttle clears in a
	// short window, a spent quota does not.
	RetryAfter time.Duration
	// Number marks a phrase that is a status code, matched only as a
	// number of its own: not inside a word, an id or a decimal number.
	Number bool
}

// matches reports whether lower, a lowercased text, holds the row's
// phrase, at any of its occurrences for a Number row.
func (row ErrorPhrase) matches(lower string) bool {
	if !row.Number {
		return strings.Contains(lower, row.Phrase)
	}
	for from := 0; ; {
		i := strings.Index(lower[from:], row.Phrase)
		if i < 0 {
			return false
		}
		start := from + i
		if standsAlone(lower[:start], lower[start+len(row.Phrase):]) {
			return true
		}
		from = start + 1
	}
}

// standsAlone reports whether a number between before and after is one of
// its own. A full stop that ends a sentence is no decimal point.
func standsAlone(before, after string) bool {
	joins := func(r rune) bool {
		return r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	last, size := utf8.DecodeLastRuneInString(before)
	if size > 0 && joins(last) {
		return false
	}
	if last == '.' {
		// "1.429" and " .429" are decimals; "failed.429" is not.
		prev, size := utf8.DecodeLastRuneInString(before[:len(before)-1])
		if size == 0 || unicode.IsSpace(prev) || unicode.IsDigit(prev) {
			return false
		}
	}
	next, size := utf8.DecodeRuneInString(after)
	if size > 0 && joins(next) {
		return false
	}
	if next == '.' {
		digit, _ := utf8.DecodeRuneInString(after[1:])
		return !unicode.IsDigit(digit)
	}
	return true
}

// ResetReader reads the reset time out of a limit's text, as an RFC3339
// instant; "" when the text names none. at is the time the text was read.
type ResetReader func(text string, at time.Time) string

// PhraseEvent sorts one piece of a CLI's text into an error event: the
// model's refusal first, then the table's rows in order, then a failure
// to connect. Text that names none of them is not an event; a caller that
// knows the text is a failure falls back to ErrOther. A limit's reset is
// read by reset, which may be nil.
//
// An adapter whose CLI prints chatter beside its verdicts keeps two
// tables: a broad one for the verdict and a strict one for stderr, where
// a "rate limited, retrying" note must not fail a run that ended clean.
func PhraseEvent(table []ErrorPhrase, text string, at time.Time, reset ResetReader) (Event, bool) {
	if IsModelRejectedText(text) {
		return Event{Kind: EvError, ErrorKind: ErrModel, Text: text}, true
	}
	lower := strings.ToLower(text)
	for _, row := range table {
		if !row.matches(lower) {
			continue
		}
		ev := Event{Kind: EvError, ErrorKind: row.Kind, Text: text}
		if row.Kind == ErrLimit {
			if reset != nil {
				ev.LimitUntil = reset(text, at)
			}
			if ev.LimitUntil == "" && row.RetryAfter > 0 {
				ev.LimitUntil = at.Add(row.RetryAfter).Format(time.RFC3339)
			}
		}
		return ev, true
	}
	if IsInfraText(text) {
		return Event{Kind: EvError, ErrorKind: ErrInfra, Text: text}, true
	}
	return Event{}, false
}

// PhraseKind is PhraseEvent for text known to be a failure, where only
// the kind is wanted: ErrOther when the text names nothing.
func PhraseKind(table []ErrorPhrase, text string) ErrorKind {
	if ev, ok := PhraseEvent(table, text, time.Time{}, nil); ok {
		return ev.ErrorKind
	}
	return ErrOther
}
