# Queue backpressure policy revision 0001

Synthetic decision 0001 for the area context contract fixture corpus.

## Context

Decision 0001 records a synthetic choice about queue backpressure 0001 so the fixture corpus has realistic prose and distinct headings. It exists only under internal/tools/testdata and is never loaded by the engine.

## Decision

Keep the convention boundary explicit: callers select a handful of relevant decisions, compose a bounded context block, and leave superseded files on disk for history without offering them in fresh queries.
