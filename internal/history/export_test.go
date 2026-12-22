package history

// The table's rendering tests sit in package history_test because a package's
// own test files cannot import a package that imports it, and tableview
// imports history. The three names below hand those tests the fixtures the
// in-package tests share; no production file learns them.

func tableEvent(stamp, kind string, task, job int64, payload string) Item {
	it := readableEvent(kind, task, job, payload)
	it.CreatedAt = stamp
	return it
}

// TableEvent is tableEvent as package history_test reaches it.
var TableEvent = tableEvent

// ReadableEvent is readableEvent as package history_test reaches it.
var ReadableEvent = readableEvent

// HeavyRetryPayload is heavyRetryPayload as package history_test reaches it.
const HeavyRetryPayload = heavyRetryPayload
