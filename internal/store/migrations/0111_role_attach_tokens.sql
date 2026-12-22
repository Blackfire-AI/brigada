-- 0111_role_attach_tokens: attaching to a role (roles.md §5, the
-- storage of step 7). A user's interactive session with a role holds the
-- same attach hold the foreman's does (0015); the hold now says whose it
-- is. attach_holds.role_id names the role a hold attaches to; NULL is a
-- foreman hold, which is every row that exists before this migration, so
-- they all stay as they were.
--
-- The session's token is scoped to the role, not to a turn: it
-- authenticates as the role's abilities and no more, is minted with the
-- hold, moves with the hold's heartbeat and dies with the hold's release
-- or expiry. A table of its own, beside role_tokens (0107): that
-- table's job_id and lease_id are NOT NULL and belong to a turn, and
-- rebuilding it would touch the turn tokens; and it is never read as a
-- foreman's token (lease_tokens, hold_tokens) nor as a turn's. Only the
-- sha256 hex of the secret is stored, never the secret.

ALTER TABLE attach_holds ADD COLUMN role_id INTEGER REFERENCES roles(id) ON DELETE CASCADE; -- the role the hold attaches to; NULL = a foreman hold

CREATE TABLE role_attach_tokens (
    id          INTEGER PRIMARY KEY,
    token_hash  TEXT NOT NULL UNIQUE, -- sha256 hex of the secret; the secret itself is stored nowhere
    role_id     INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,    -- the token's scope: the role attached to
    project_id  INTEGER REFERENCES projects(id) ON DELETE CASCADE,          -- the role's project; NULL for a role bound to no project
    hold_id     INTEGER NOT NULL REFERENCES attach_holds(id) ON DELETE CASCADE, -- the hold the token was minted for
    expires_at  TEXT NOT NULL,                                               -- tracks the hold's expiry: a heartbeat extends both
    created_at  TEXT NOT NULL
);

CREATE INDEX idx_role_attach_tokens_hold ON role_attach_tokens(hold_id);
CREATE INDEX idx_role_attach_tokens_expiry ON role_attach_tokens(expires_at);
