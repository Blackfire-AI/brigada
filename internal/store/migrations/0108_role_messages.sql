-- 0108_role_messages: the engine's message model between roles
-- (roles.md §8; roles-plan.md step 5). A message from one role to
-- another is one role_message event, one `role_messages` row and one
-- role_inbox row (0105) for its recipient. role_inbox stays the single
-- delivery queue — pending, delivered, consumed and attempts — for
-- everything a role's turn carries; `role_messages` holds what a
-- message is and a request's state, and never a second delivery state.
--
-- conversation is the id of the conversation's first message, which
-- names itself. The sender and the recipient are kept twice: by role id,
-- set NULL when the role is removed, and by their address as text
-- (`<project>/<name>` or a bare name, roles.md §5), so the history
-- reads the same after a removal. A request carries an ask, a deadline
-- and its source (roles.md §11 rule 5) and starts open; a reply names
-- the message it answers, and moves a request it answers to answered;
-- every other message is sent. origin is the adapter the message came
-- through (roles.md §8): 'engine' for the built-in one. event_id is the
-- role_message event that records it, whose role_inbox row delivers it.
-- No store before this migration holds a message, so there is nothing
-- to backfill.
CREATE TABLE role_messages (
    id           INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused: a conversation and a reply name messages by id
    conversation INTEGER NOT NULL REFERENCES role_messages(id), -- the conversation's first message; equal to id on that message
    from_role_id INTEGER REFERENCES roles(id) ON DELETE SET NULL, -- the sender; NULL once the role is removed
    from_address TEXT NOT NULL CHECK (from_address <> ''),        -- the sender's address when it sent
    to_role_id   INTEGER REFERENCES roles(id) ON DELETE SET NULL, -- the recipient; NULL once the role is removed
    to_address   TEXT NOT NULL CHECK (to_address <> ''),          -- the recipient's address when it was sent
    kind         TEXT NOT NULL CHECK (kind IN ('message', 'request', 'reply')),
    body         TEXT NOT NULL CHECK (body <> ''),
    reply_to     INTEGER REFERENCES role_messages(id),            -- the message a reply answers; NULL on every other kind
    ask          TEXT NOT NULL DEFAULT '',                        -- a request's ask; '' on every other kind
    deadline     TEXT NOT NULL DEFAULT '',                        -- a request's deadline, the engine's UTC time text; '' on every other kind
    source       TEXT NOT NULL DEFAULT '',                        -- where a request's ask comes from; '' on every other kind
    state        TEXT NOT NULL CHECK (state IN ('sent', 'open', 'answered', 'overdue')), -- a request: open, answered or overdue; any other kind: sent
    origin       TEXT NOT NULL CHECK (origin <> ''),              -- the adapter it came through: 'engine' for the built-in one
    event_id     INTEGER NOT NULL UNIQUE REFERENCES events(id),   -- the role_message event; its role_inbox row is the delivery
    created_at   TEXT NOT NULL,
    CHECK ((kind = 'reply') = (reply_to IS NOT NULL)),
    CHECK (kind <> 'request' OR (ask <> '' AND deadline <> '' AND source <> '')),
    CHECK (kind = 'request' OR (ask = '' AND deadline = '' AND source = '')),
    CHECK ((kind = 'request') = (state <> 'sent'))
);

-- A conversation's messages in order, and the open requests by
-- deadline, which the deadline's sweep reads.
CREATE INDEX role_messages_conversation ON role_messages(conversation, id);
CREATE INDEX role_messages_open ON role_messages(deadline) WHERE state = 'open';
