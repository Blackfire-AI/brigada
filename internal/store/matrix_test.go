package store

import (
	"strings"
	"testing"
)

// rolePostInsert is a feed post: its own conversation, no recipient,
// no reply_to, ask, deadline or source (design §19.7).
const rolePostInsert = `INSERT INTO role_messages (id, conversation, from_role_id, from_address, to_role_id, to_address,
	kind, body, reply_to, ask, deadline, source, state, origin, event_id, created_at)
	VALUES (?, ?, ?, 'p/a', NULL, '', 'post', 'a feed post', NULL, '', '', '', 'sent', 'engine', ?, ?)`

// roleChatInsert is one row of a chat event: a sender and a recipient
// with no role id, keyed by their addresses, and the event the
// homeserver gave it.
const roleChatInsert = `INSERT INTO role_messages (id, conversation, from_address, to_address, kind, body, state, origin, event_id, matrix_event, created_at)
	VALUES (?, ?, 'p/a', ?, 'message', 'words', 'sent', 'engine', ?, ?, ?)`

// TestMatrixMigration pins 0114 on a store built at 0113 that holds a
// message, a request, its reply and a verify: every row survives
// unchanged with its new columns empty, a post with no recipient is
// accepted and a non-post without one refused, one row per chat event
// and recipient is held by the unique index, a member's sender side is
// still accepted, and roles.matrix_account is unique where it is set.
func TestMatrixMigration(t *testing.T) {
	path, db := buildBefore(t, "matrix", 113)
	project := insertProject(t, db)
	res, err := insertRole(db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := res.LastInsertId()
	if res, err = insertRole(db, "b", project); err != nil {
		t.Fatal(err)
	}
	b, _ := res.LastInsertId()
	exec(t, db, roleMessageInsert, 1, 1, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 2, 1, a, b, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 3, 1, b, a, "reply", 2, "", "", "", "sent", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 4, 1, a, b, "verify", nil, "a check", "2027-01-01T00:00:00Z", "the plan", "open", roleMessageEvent(t, db), ts)
	exec(t, db, "UPDATE role_messages SET state = 'answered' WHERE id = 2")
	if _, err := db.Exec(rolePostInsert, 5, 5, a, roleMessageEvent(t, db), ts); err == nil {
		t.Fatal("a post was accepted before 0114")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT state FROM role_messages WHERE id = 2 AND kind = 'request' AND ask = 'a spec' AND deadline = '2027-01-01T00:00:00Z' AND source = 'the user'"); got != "answered" {
		t.Errorf("the request after the upgrade: state %q, want it unchanged", got)
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE id = 3 AND kind = 'reply' AND reply_to = 2 AND state = 'sent'"); n != 1 {
		t.Errorf("the reply after the upgrade: %d rows, want 1", n)
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE id = 4 AND kind = 'verify' AND state = 'open'"); n != 1 {
		t.Errorf("the verify after the upgrade: %d rows, want 1", n)
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE matrix_room <> '' OR matrix_event <> '' OR posted_at <> '' OR channel <> ''"); n != 0 {
		t.Errorf("rows with a chat value after the upgrade = %d, want 0: nothing is backfilled", n)
	}

	// A post has no recipient, and no other kind may go without one.
	exec(t, s.db, rolePostInsert, 5, 5, a, roleMessageEvent(t, s.db), ts)
	refused := []struct {
		name string
		stmt string
		args []any
	}{
		{"a message with no recipient", `INSERT INTO role_messages (id, conversation, from_address, to_address, kind, body, state, origin, event_id, created_at)
			VALUES (6, 1, 'p/a', '', 'message', 'words', 'sent', 'engine', ?, ?)`, []any{roleMessageEvent(t, s.db), ts}},
		{"a post with a recipient's address", `INSERT INTO role_messages (id, conversation, from_address, to_address, kind, body, state, origin, event_id, created_at)
			VALUES (7, 1, 'p/a', 'p/b', 'post', 'a feed post', 'sent', 'engine', ?, ?)`, []any{roleMessageEvent(t, s.db), ts}},
		{"a post with a recipient's role id", `INSERT INTO role_messages (id, conversation, from_address, to_role_id, to_address, kind, body, state, origin, event_id, created_at)
			VALUES (8, 1, 'p/a', ?, '', 'post', 'a feed post', 'sent', 'engine', ?, ?)`, []any{b, roleMessageEvent(t, s.db), ts}},
		{"a post carrying an ask", `INSERT INTO role_messages (id, conversation, from_address, to_address, kind, body, ask, deadline, source, state, origin, event_id, created_at)
			VALUES (9, 1, 'p/a', '', 'post', 'a feed post', 'a spec', '2027-01-01T00:00:00Z', 'the user', 'sent', 'engine', ?, ?)`, []any{roleMessageEvent(t, s.db), ts}},
		{"a post in state open", `INSERT INTO role_messages (id, conversation, from_address, to_address, kind, body, state, origin, event_id, created_at)
			VALUES (10, 1, 'p/a', '', 'post', 'a feed post', 'open', 'engine', ?, ?)`, []any{roleMessageEvent(t, s.db), ts}},
	}
	for _, c := range refused {
		if _, err := s.db.Exec(c.stmt, c.args...); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s: err = %v; want a CHECK to refuse it", c.name, err)
		}
	}

	// One row per chat event and recipient: two recipients of one
	// event are two rows, each with its own engine event, and a third
	// on the same pair is refused even with an event of its own. The
	// sender and the recipient here are members of the chat, with no
	// role id and their addresses alone.
	const chatEvent = "$evt:chat.example.org"
	exec(t, s.db, roleChatInsert, 11, 11, "p/b", roleMessageEvent(t, s.db), chatEvent, ts)
	exec(t, s.db, roleChatInsert, 12, 12, "p/c", roleMessageEvent(t, s.db), chatEvent, ts)
	if _, err := s.db.Exec(roleChatInsert, 13, 13, "p/b", roleMessageEvent(t, s.db), chatEvent, ts); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("a second row for one event and recipient: err = %v; want UNIQUE to refuse it", err)
	}

	// One account belongs to one role; '' is not an account and is
	// not indexed.
	exec(t, s.db, "UPDATE roles SET matrix_account = '@a:chat.example.org' WHERE id = ?", a)
	if _, err := s.db.Exec("UPDATE roles SET matrix_account = '@a:chat.example.org' WHERE id = ?", b); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("two roles with one account: err = %v; want UNIQUE to refuse it", err)
	}
	exec(t, s.db, "UPDATE roles SET matrix_account = '@b:chat.example.org' WHERE id = ?", b)
	if _, err := insertRole(s.db, "c", project); err != nil {
		t.Errorf("a role with no account: %v; want '' to be accepted beside an account", err)
	}
}

// TestMatrixTables pins what 0114 creates: a room's kind and its
// direct pair, a member's address and header, and a channel's members
// as the roles file gives them.
func TestMatrixTables(t *testing.T) {
	f := newFixture(t)
	exec(t, f.db, `INSERT INTO matrix_rooms (room_id, kind, account_a, account_b, created_at)
		VALUES ('!one:chat.example.org', 'direct', '@a:chat.example.org', '@b:chat.example.org', ?)`, ts)
	exec(t, f.db, `INSERT INTO matrix_rooms (room_id, kind, account_a, account_b, created_at)
		VALUES ('!two:chat.example.org', 'direct', '@a:chat.example.org', '@b:chat.example.org', ?)`, ts)
	if _, err := f.db.Exec(`INSERT INTO matrix_rooms (room_id, kind, account_a, account_b, created_at)
		VALUES ('!three:chat.example.org', 'direct', '@b:chat.example.org', '@a:chat.example.org', ?)`, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("a direct room with an unsorted pair: err = %v; want the CHECK to refuse it", err)
	}
	if _, err := f.db.Exec(`INSERT INTO matrix_rooms (room_id, kind, created_at)
		VALUES ('!four:chat.example.org', 'dm', ?)`, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("a room of an unknown kind: err = %v; want the CHECK to refuse it", err)
	}
	exec(t, f.db, `INSERT INTO matrix_rooms (room_id, kind, name, alias, created_at)
		VALUES ('!five:chat.example.org', 'channel', 'app', '#app:chat.example.org', ?)`, ts)
	exec(t, f.db, `INSERT INTO matrix_rooms (room_id, kind, name, owner_account, created_at)
		VALUES ('!six:chat.example.org', 'feed', 'engineering', '@a:chat.example.org', ?)`, ts)

	// A member's address is the file's alone, and its header arrives
	// from the rooms it joins.
	exec(t, f.db, "INSERT INTO matrix_members (account, address) VALUES ('@d:chat.example.org', 'p/d')")
	if _, err := f.db.Exec("INSERT INTO matrix_members (account, address) VALUES ('@e:chat.example.org', 'p/d')"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("two members with one address: err = %v; want UNIQUE to refuse it", err)
	}
	if got := queryString(t, f.db, "SELECT header FROM matrix_members WHERE account = '@d:chat.example.org'"); got != "" {
		t.Errorf("a new member's header = %q, want it empty while unknown", got)
	}
	if got := queryString(t, f.db, "SELECT coalesce(header_at, 'none') FROM matrix_members WHERE account = '@d:chat.example.org'"); got != "none" {
		t.Errorf("a new member's header_at = %q, want it NULL while unknown", got)
	}
	exec(t, f.db, "UPDATE matrix_members SET header = '{\"role\":\"design\"}', header_at = ? WHERE account = '@d:chat.example.org'", ts)
	if got := queryString(t, f.db, "SELECT header FROM matrix_members WHERE address = 'p/d'"); got != `{"role":"design"}` {
		t.Errorf("the learned header = %q, want it kept", got)
	}

	// The channel's members as the roles file gives them.
	exec(t, f.db, `INSERT INTO matrix_channels (name, members) VALUES ('app', '["product", "github.com/acme/app/engineering"]')`)
	if got := queryString(t, f.db, "SELECT members FROM matrix_channels WHERE name = 'app'"); got != `["product", "github.com/acme/app/engineering"]` {
		t.Errorf("the channel's members = %q, want them kept as given", got)
	}
}

// TestMatrixSyncMigration pins 0115 on a store built at 0114 that holds
// a built-in message and a posted chat send: matrix_sync appears, the pair's index stops being
// unique, and route is 'chat' on the posted chat send and 'engine' on
// every other row, and 'engine' by default.
func TestMatrixSyncMigration(t *testing.T) {
	path, db := buildBefore(t, "matrix_sync", 114)
	project := insertProject(t, db)
	res, err := insertRole(db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := res.LastInsertId()
	if res, err = insertRole(db, "b", project); err != nil {
		t.Fatal(err)
	}
	b, _ := res.LastInsertId()
	exec(t, db, roleMessageInsert, 1, 1, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, db), ts)
	exec(t, db, roleChatInsert, 2, 2, "p/b", roleMessageEvent(t, db), "$evt:chat.example.org", ts)
	const room = `INSERT INTO matrix_rooms (room_id, kind, account_a, account_b, created_at)
		VALUES (?, 'direct', '@a:chat.example.org', '@b:chat.example.org', ?)`
	exec(t, db, room, "!one:chat.example.org", ts)
	if _, err := db.Exec(room, "!two:chat.example.org", ts); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("a second direct room before 0115: err = %v; want UNIQUE", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'matrix_sync'"); n != 1 {
		t.Errorf("matrix_sync tables after the upgrade = %d, want 1", n)
	}
	exec(t, s.db, "INSERT INTO matrix_sync (account, since, updated_at) VALUES ('@a:chat.example.org', 's1', ?)", ts)
	if _, err := s.db.Exec("INSERT INTO matrix_sync (account, since, updated_at) VALUES ('@a:chat.example.org', 's2', ?)", ts); err == nil {
		t.Error("two since tokens for one account were accepted")
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'matrix_rooms_direct' AND sql NOT LIKE '%UNIQUE%' AND sql LIKE '%kind = ''direct''%'"); n != 1 {
		t.Error("matrix_rooms_direct is not a non-unique partial index after the upgrade")
	}
	exec(t, s.db, room, "!two:chat.example.org", ts)
	exec(t, s.db, room, "!three:chat.example.org", ts)
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM matrix_rooms"); n != 3 {
		t.Errorf("direct rooms of one pair = %d, want 3", n)
	}
	if got := queryString(t, s.db, "SELECT route FROM role_messages WHERE id = 1"); got != "engine" {
		t.Errorf("the built-in message's route = %q, want engine", got)
	}
	if got := queryString(t, s.db, "SELECT route FROM role_messages WHERE id = 2"); got != "chat" {
		t.Errorf("the posted chat send's route = %q, want chat", got)
	}
	exec(t, s.db, roleMessageInsert, 3, 3, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, s.db), ts)
	if got := queryString(t, s.db, "SELECT route FROM role_messages WHERE id = 3"); got != "engine" {
		t.Errorf("a new row's default route = %q, want engine", got)
	}
}

// TestMatrixSecretsMigration pins 0119 on a store built at 0118 that
// holds a role with a Matrix account and its since token: the role and
// the token are kept, matrix_secrets appears empty, one row per account,
// and an empty token or password is refused.
func TestMatrixSecretsMigration(t *testing.T) {
	path, db := buildBefore(t, "matrix_secrets", 118)
	project := insertProject(t, db)
	if _, err := insertRole(db, "a", project); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "UPDATE roles SET matrix_account = '@a:chat.example.org' WHERE name = 'a'")
	exec(t, db, "INSERT INTO matrix_sync (account, since, updated_at) VALUES ('@a:chat.example.org', 's1', ?)", ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT matrix_account FROM roles WHERE name = 'a'"); got != "@a:chat.example.org" {
		t.Errorf("role account after the upgrade = %q", got)
	}
	if got := queryString(t, s.db, "SELECT since FROM matrix_sync WHERE account = '@a:chat.example.org'"); got != "s1" {
		t.Errorf("since token after the upgrade = %q", got)
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM matrix_secrets"); n != 0 {
		t.Errorf("matrix_secrets rows after the upgrade = %d, want none", n)
	}
	const insert = `INSERT INTO matrix_secrets (account, access_token, password, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`
	exec(t, s.db, insert, "@a:chat.example.org", "tok", "pw", ts, ts)
	if _, err := s.db.Exec(insert, "@a:chat.example.org", "tok2", "pw2", ts, ts); err == nil {
		t.Error("two secrets for one account were accepted")
	}
	if _, err := s.db.Exec(insert, "@b:chat.example.org", "", "pw", ts, ts); err == nil {
		t.Error("an empty access token was accepted")
	}
	if _, err := s.db.Exec(insert, "@b:chat.example.org", "tok", "", ts, ts); err == nil {
		t.Error("an empty password was accepted")
	}
}

// TestMatrixAppserviceMigration pins 0120 on a store built at 0119 that
// holds a role with a Matrix account and its stored secret: both are
// kept, matrix_appservice appears empty, it holds one row at most, and a
// malformed service id, an empty token or one token for both is refused.
func TestMatrixAppserviceMigration(t *testing.T) {
	path, db := buildBefore(t, "matrix_appservice", 119)
	project := insertProject(t, db)
	if _, err := insertRole(db, "a", project); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "UPDATE roles SET matrix_account = '@a:chat.example.org' WHERE name = 'a'")
	exec(t, db, `INSERT INTO matrix_secrets (account, access_token, password, created_at, updated_at) VALUES ('@a:chat.example.org', 'tok', 'pw', ?, ?)`, ts, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT matrix_account FROM roles WHERE name = 'a'"); got != "@a:chat.example.org" {
		t.Errorf("role account after the upgrade = %q", got)
	}
	if got := queryString(t, s.db, "SELECT access_token FROM matrix_secrets WHERE account = '@a:chat.example.org'"); got != "tok" {
		t.Errorf("stored secret after the upgrade = %q", got)
	}
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM matrix_appservice"); n != 0 {
		t.Errorf("matrix_appservice rows after the upgrade = %d, want none", n)
	}
	const insert = `INSERT INTO matrix_appservice (id, service_id, as_token, hs_token, created_at) VALUES (?, ?, ?, ?, ?)`
	for _, bad := range []struct {
		name string
		args []any
	}{
		{"a second row id", []any{2, "brigada-0123abcd", "as", "hs", ts}},
		{"an upper-case service id", []any{1, "brigada-0123ABCD", "as", "hs", ts}},
		{"a short service id", []any{1, "brigada-0123abc", "as", "hs", ts}},
		{"an empty as_token", []any{1, "brigada-0123abcd", "", "hs", ts}},
		{"an empty hs_token", []any{1, "brigada-0123abcd", "as", "", ts}},
		{"one token for both", []any{1, "brigada-0123abcd", "same", "same", ts}},
	} {
		if _, err := s.db.Exec(insert, bad.args...); err == nil {
			t.Errorf("%s was accepted", bad.name)
		}
	}
	exec(t, s.db, insert, 1, "brigada-0123abcd", "as", "hs", ts)
	if _, err := s.db.Exec(insert, 1, "brigada-89abcdef", "as2", "hs2", ts); err == nil {
		t.Error("a second service was accepted")
	}
}
