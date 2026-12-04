-- 0098_retro_runner: what a retro's jobs need of the runner and of the
-- store (design §14.3, §12.3).
--
-- runners.capabilities is the JSON list of capabilities the runner
-- advertised at its last register, '[]' for every runner that predates
-- the column until it registers again. Only a runner that lists 'retro'
-- leases a retro's work, fix and review jobs or a land job with a retro
-- member.
--
-- role_instructions.path is the repo-relative file the project's
-- instructions map names for the role, as the last import read it: the
-- role files a retro may edit are named from it. '' on every row that
-- predates the column, and on a row no import wrote, until the next
-- import records it.
ALTER TABLE runners ADD COLUMN capabilities TEXT NOT NULL DEFAULT '[]';
ALTER TABLE role_instructions ADD COLUMN path TEXT NOT NULL DEFAULT '';
