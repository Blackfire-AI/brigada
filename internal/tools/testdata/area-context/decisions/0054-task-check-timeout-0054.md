# Task check timeout budget revision 0054

Synthetic decision 0054 for the area context contract fixture corpus.

## Context

Decision 0054 records a synthetic choice about task check timeout 0054 so the fixture corpus has realistic prose and distinct headings. It exists only under internal/tools/testdata and is never loaded by the engine.

## Decision

Keep the convention boundary explicit: callers select a handful of relevant decisions, compose a bounded context block, and leave superseded files on disk for history without offering them in fresh queries.
