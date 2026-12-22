-- 0134_opencode_session_drop: v1.8.0 could move an opencode session to
-- opencode's own model, which the session then keeps. Each foreman and
-- resume role on opencode with no named model (§4.2) drops its stored
-- session once: sessions.harness_session_id is cleared, and the generation
-- moves on, so a turn still running cannot write the old id back.
UPDATE sessions SET harness_session_id = NULL
WHERE key IN (SELECT 'foreman:' || id FROM projects
        WHERE foreman_harness = 'opencode' AND foreman_model IN ('', 'default'))
    OR key IN (SELECT 'role:' || id FROM roles
        WHERE performer = 'agent' AND harness = 'opencode' AND model IN ('', 'default') AND session = 'resume');

UPDATE projects SET foreman_session_gen = foreman_session_gen + 1
WHERE foreman_harness = 'opencode' AND foreman_model IN ('', 'default');

UPDATE roles SET session_gen = session_gen + 1
WHERE performer = 'agent' AND harness = 'opencode' AND model IN ('', 'default') AND session = 'resume';
