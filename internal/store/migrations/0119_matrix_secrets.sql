-- 0119_matrix_secrets: the secrets of the Matrix accounts the engine
-- registered itself (design §11 and §19.7, 'Stored secrets').
--
-- matrix_secrets holds one row per account the engine registered with
-- messaging.matrix.registration_token: its access token and the password
-- the engine generated, kept as they are since the engine presents them
-- to the homeserver. A login with the password replaces the token. A
-- token the config file sets for the same account wins over the stored
-- one. No command, API route, plan file, log, status, event, error or
-- history reads the rows out. No account was registered before this
-- migration, so it seeds no row.
CREATE TABLE matrix_secrets (
    account      TEXT PRIMARY KEY,  -- the Matrix user id, @<local>:<server>
    access_token TEXT NOT NULL CHECK (access_token <> ''),
    password     TEXT NOT NULL CHECK (password <> ''),
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);
