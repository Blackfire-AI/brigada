-- 0133_attach_session_gen: the session generation an attached chat opened
-- under (§4.2 item 1), as jobs.session_gen is a turn's (0030). Existing
-- holds take the generation their role or project has at the upgrade.
ALTER TABLE attach_holds ADD COLUMN session_gen INTEGER; -- the role's or the foreman's session generation at the attach; the release stores the chat's session id only while it still stands

UPDATE attach_holds SET session_gen = CASE WHEN role_id IS NOT NULL
    THEN (SELECT session_gen FROM roles WHERE id = attach_holds.role_id)
    ELSE (SELECT foreman_session_gen FROM projects WHERE id = attach_holds.project_id) END;
