-- 0115_matrix_sync: the Matrix adapter's sync tokens, direct rooms and
-- the route of a message (design §19.1, §19.6 and §19.7).
--
-- matrix_sync holds an account's /sync since token. messaging_positions
-- keeps an INTEGER position, which cannot hold a token, so a route
-- adapter's token lives here under the account (§19.7, 'Receiving').
-- The token is set only after a batch's events are recorded.
CREATE TABLE matrix_sync (
    account    TEXT PRIMARY KEY,   -- the account the engine syncs for
    since      TEXT NOT NULL,      -- the homeserver's next_batch token
    updated_at TEXT NOT NULL
);

-- A pair of accounts may have more than one direct room (§19.7): a
-- person can open one from their client, and two engines can each
-- create one at the first message between their accounts. 0114's
-- unique index becomes a plain one of the same name.
DROP INDEX matrix_rooms_direct;
CREATE INDEX matrix_rooms_direct ON matrix_rooms(account_a, account_b) WHERE kind = 'direct';

-- role_messages.route marks how a message goes: 'chat' for a message
-- recorded to go through the chat, set when it is recorded, 'engine' for
-- the built-in route. A message already posted to a chat is a chat send;
-- there is no other way to tell a chat send from a built-in message once
-- inbox rows are pruned.
ALTER TABLE role_messages ADD COLUMN route TEXT NOT NULL DEFAULT 'engine';
UPDATE role_messages SET route = 'chat' WHERE matrix_event <> '';
