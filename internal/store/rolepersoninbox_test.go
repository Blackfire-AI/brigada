package store

import (
	"testing"
)

// TestRolePersonInboxMigration pins 0123 on a store built before it: the
// pending messages of a person role that ask nothing are consumed, while
// its pending requests and an agent role's messages stay pending.
func TestRolePersonInboxMigration(t *testing.T) {
	path, db := buildBefore(t, "role_person_inbox", 122)
	project := insertProject(t, db)
	role := func(name string) int64 {
		res, err := insertRole(db, name, project)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	agent, sam := role("a"), role("sam")
	exec(t, db, "UPDATE roles SET performer = 'person', harness = '', model = '', person_label = 'Sam' WHERE id = ?", sam)

	var next int64
	message := func(to int64, kind string) int64 {
		next++
		event := insertID(t, db, "INSERT INTO events (kind, project_id, created_at) VALUES ('role_message', ?, ?)", project, ts)
		var replyTo any
		ask, deadline, source, state := "", "", "", "sent"
		switch kind {
		case "reply":
			replyTo = 1
		case "request", "verify":
			ask, deadline, source, state = "a spec", "2027-01-01T00:00:00Z", "the user", "open"
		}
		exec(t, db, `INSERT INTO role_messages (id, conversation, from_address, to_role_id, to_address,
			kind, body, reply_to, ask, deadline, source, state, origin, event_id, created_at)
			VALUES (?, 1, 'p/b', ?, 'p/x', ?, 'words', ?, ?, ?, ?, ?, 'engine', ?, ?)`,
			next, to, kind, replyTo, ask, deadline, source, state, event, ts)
		exec(t, db, "INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, ?, 'pending')", event, to)
		return event
	}
	want := map[int64]string{
		message(sam, "message"):   "consumed",
		message(sam, "reply"):     "consumed",
		message(sam, "request"):   "pending",
		message(sam, "verify"):    "pending",
		message(agent, "message"): "pending",
	}
	other := insertID(t, db, "INSERT INTO events (kind, project_id, created_at) VALUES ('role_delivery_update', ?, ?)", project, ts)
	exec(t, db, "INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, ?, 'pending')", other, sam)
	want[other] = "pending"
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	for event, state := range want {
		if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_inbox WHERE event_id = ? AND state = ?", event, state); got != 1 {
			t.Errorf("the row of event %d is not %s after the upgrade", event, state)
		}
	}
}
