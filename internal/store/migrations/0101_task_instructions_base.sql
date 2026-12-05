-- 0101_task_instructions_base: the base a task's role texts build on
-- (design §5.9 'The base and the project's rules', 'Versioning').
--
-- A role the project's instructions_base map sets to default runs the
-- running binary's shipped default for that role, the base, followed by
-- the project's rules. A task resolves the base once, at creation, and
-- records it beside the rules it copies (tasks.instructions and
-- tasks.instructions_meta, 0035; tasks.reviewer_instructions and
-- tasks.reviewer_instructions_meta, 0065), so a binary upgrade that ships
-- a new default never changes the text a created task runs on:
--   instructions_base                the worker's base text;
--   instructions_base_meta           its JSON provenance {"version",
--                                    "digest", "bytes"}: the defaults
--                                    version it was read from;
--   reviewer_instructions_base       the reviewer's base text;
--   reviewer_instructions_base_meta  its provenance, the same shape.
-- An empty meta is a role on none: the rules are its whole text. Every
-- task that predates this migration ran on its rules alone, which is
-- none, so the empty default is its true record and nothing is
-- backfilled.
ALTER TABLE tasks ADD COLUMN instructions_base TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN instructions_base_meta TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN reviewer_instructions_base TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN reviewer_instructions_base_meta TEXT NOT NULL DEFAULT '';
