-- 0137_task_given_notes: the notes a task's jobs were actually leased with
-- (§6.2 "Notes for the next job"), so an automatic restart repeats them
-- instead of losing them. A pending note (tasks.note) is only a promise;
-- a row here is a note a work or fix job really carried at its lease.
--
-- task_id is the task; job_id the job leased with the note (NULL once that
-- job is gone). text is the note verbatim for source 'note'; for source
-- 'question' it is the questions row's id, the worker's question and the
-- foreman's answer being kept whole in questions, one entry together.
-- source marks what the entry is:
--   note       a foreman or user note a job was leased with
--   question   a worker's question and the foreman's answer, one entry
--   withdrawn  a note an empty plan_amend note withdrew: it stays out of
--              later prompts; an empty note never withdraws a question
-- Rows are ordered by id, oldest first. A foreman or user task_restart
-- deletes the task's rows (answers too) and starts a new list; an
-- automatic restart keeps them. No store before this migration holds a
-- given note, so there is nothing to backfill.
CREATE TABLE task_given_notes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused: id orders the notes oldest first
    task_id    INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    job_id     INTEGER REFERENCES jobs(id) ON DELETE SET NULL, -- the job leased with the note
    text       TEXT NOT NULL,                    -- the note verbatim; for source 'question', the questions row id
    source     TEXT NOT NULL CHECK (source IN ('note', 'question', 'withdrawn')),
    created_at TEXT NOT NULL
);
CREATE INDEX task_given_notes_task ON task_given_notes (task_id, id);
