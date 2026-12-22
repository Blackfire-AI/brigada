-- 0114_matrix: what the Matrix adapter keeps (design §19.1 and §19.7;
-- design §17.1). role_messages gains matrix_room, matrix_event,
-- posted_at and channel: the room and event a chat send was posted
-- under and when the homeserver took it, empty on the built-in route,
-- and the name of the roles file's channel a send asked for, kept until
-- the adapter posts it (§19.7, 'Sending into a channel or a feed'), so
-- a send into a channel survives a restart before it is posted; '' on
-- every other row. The new kind 'post' is a feed post from its owner
-- with no recipient (§19.7): to_role_id NULL and to_address '' on a
-- post and on no other kind, state 'sent', and no reply_to, ask,
-- deadline or source — every other kind keeps a non-empty to_address
-- and 0113's checks. A sender may be a member of the chat
-- (from_role_id NULL, from_address its address), which the checks
-- already allow, and so may a recipient: the unique index holds one row
-- per chat event and recipient, to_address being the recipient's key
-- since a member has no role id.
--
-- matrix_rooms holds the rooms the adapter creates (§19.7);
-- matrix_members and matrix_channels hold the roles file's members and
-- channels (§17.1); roles.matrix_account is a role's account on the
-- homeserver (§17.1), unique where it is set. SQLite cannot change a
-- CHECK in place; Go edits the tables' stored definitions in the
-- migration's transaction (widenRoleMessagePosts), leaving every row,
-- index and foreign key reference untouched, as 0113 did. No store
-- before this migration holds a chat message, so there is nothing to
-- backfill.
ALTER TABLE role_messages ADD COLUMN matrix_room TEXT NOT NULL DEFAULT '';
ALTER TABLE role_messages ADD COLUMN matrix_event TEXT NOT NULL DEFAULT '';
ALTER TABLE role_messages ADD COLUMN posted_at TEXT NOT NULL DEFAULT '';
ALTER TABLE role_messages ADD COLUMN channel TEXT NOT NULL DEFAULT '';

-- One row per chat event and recipient.
CREATE UNIQUE INDEX role_messages_matrix_event ON role_messages(matrix_event, to_address) WHERE matrix_event <> '';

ALTER TABLE roles ADD COLUMN matrix_account TEXT NOT NULL DEFAULT '';

-- An account belongs to one role, and a role has at most one.
CREATE UNIQUE INDEX roles_matrix_account ON roles(matrix_account) WHERE matrix_account <> '';

CREATE TABLE matrix_rooms (
    room_id       TEXT PRIMARY KEY,                 -- the homeserver's room id
    kind          TEXT NOT NULL CHECK (kind IN ('direct', 'channel', 'feed')), -- what the room is (§19.7)
    name          TEXT NOT NULL DEFAULT '',         -- the channel's or feed's name; '' on a direct room
    alias         TEXT NOT NULL DEFAULT '',         -- the room's alias; '' when none
    owner_account TEXT NOT NULL DEFAULT '',         -- a feed's owner account; '' otherwise
    account_a     TEXT NOT NULL DEFAULT '',         -- a direct room's two accounts, sorted account_a < account_b; '' on the other kinds
    account_b     TEXT NOT NULL DEFAULT '',         -- as account_a
    created_at    TEXT NOT NULL,
    CHECK (kind <> 'direct' OR account_a < account_b)
);

-- A direct room by the two accounts that talk in it.
CREATE UNIQUE INDEX matrix_rooms_direct ON matrix_rooms(account_a, account_b) WHERE kind = 'direct';

CREATE TABLE matrix_members (
    account   TEXT PRIMARY KEY,               -- the member's Matrix user id
    address   TEXT NOT NULL UNIQUE,           -- the address the roles file gives it
    header    TEXT NOT NULL DEFAULT '',       -- the JSON of the member's published ai.brigada.role header; '' while unknown
    header_at TEXT                            -- when the header was learned; NULL while unknown
);

CREATE TABLE matrix_channels (
    name    TEXT PRIMARY KEY,                 -- the roles file's channel name
    members TEXT NOT NULL                     -- JSON array of the entry's role names and addresses as the file gives them
);
