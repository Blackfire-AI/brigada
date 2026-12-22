-- 0107_role_tokens: the role-turn tokens (roles.md §7, §11; §12.1,
-- §12.2). When a lease grants a role's turn, the engine mints a
-- short-lived token scoped to the role and the turn's project — NULL
-- for a role bound to no project (0106) — as it mints a foreman turn's
-- lease token (0008): the runner holds the secret in memory alone and
-- spends it through the MCP bridge. Only the sha256 hex of the secret is
-- stored, never the secret; the row dies with the lease it was minted
-- for (complete, fail, release, cancel, expiry, a hard cap, a fence
-- bump), and authentication checks the expiry itself.
--
-- A table of its own, beside lease_tokens: a foreman token's rows, mint
-- and scope stay as 0008 made them, and a role token can never be read
-- as a foreman's. Like lease_tokens it is the engine's alone, never
-- touched by the token file's sync.

CREATE TABLE role_tokens (
    id          INTEGER PRIMARY KEY,
    token_hash  TEXT NOT NULL UNIQUE, -- sha256 hex of the secret; the secret itself is stored nowhere
    role_id     INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,    -- the token's scope: the role whose turn it is
    project_id  INTEGER REFERENCES projects(id) ON DELETE CASCADE,          -- the turn's project; NULL for a role bound to no project
    job_id      INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,     -- the role turn the token was minted for
    lease_id    TEXT NOT NULL,                                               -- the lease that minted it
    expires_at  TEXT NOT NULL,                                               -- tracks the lease's expiry: a heartbeat extends both
    created_at  TEXT NOT NULL
);

CREATE INDEX idx_role_tokens_job ON role_tokens(job_id);
CREATE INDEX idx_role_tokens_expiry ON role_tokens(expires_at);
