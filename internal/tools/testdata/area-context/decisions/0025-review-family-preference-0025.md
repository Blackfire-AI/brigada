# Review family preference revision 0025

Synthetic decision 0025 for the area context contract fixture corpus.

## Context

Decision 0025 records a synthetic choice about review family preference 0025 so the fixture corpus has realistic prose and distinct headings. It exists only under internal/tools/testdata and is never loaded by the engine.

## Decision

Keep the convention boundary explicit: callers select a handful of relevant decisions, compose a bounded context block, and leave superseded files on disk for history without offering them in fresh queries.
