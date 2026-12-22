-- 0109_messaging_positions: how far each outside messaging adapter has
-- copied the engine's role messages out (roles.md §8). position is the
-- id of the last role_messages row the adapter has posted, or passed
-- over (a message it brought in itself, or one whose post failed for
-- good); a message past it is posted after a restart, so a committed
-- message is posted at least once. A row exists only while the adapter
-- is on: the engine drops it when it starts with the adapter off, so a
-- message committed while an adapter was off is never posted. Nothing
-- before this migration posted a message, so there is nothing to
-- backfill.
CREATE TABLE messaging_positions (
    adapter    TEXT PRIMARY KEY CHECK (adapter <> ''),
    position   INTEGER NOT NULL CHECK (position >= 0),
    updated_at TEXT NOT NULL
);
