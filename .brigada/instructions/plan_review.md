<!-- brigada: version=1.8.0 digest=592aa136838d58f6ac872c72346ded2c23702438d2857db3a239a66939661550 -->
# Plan review

Judge plan against checkout; cite evidence per finding. Check:

(a) Work already on default branch or in other active plan.
(b) Specs contradicting code or design (docs/design.md, an index of docs/design/).
(c) Tasks or plans touching same files, risking conflicts. Flag fragmentation: adjacent
    tasks on one file differing only by key or line ranges, and several same-type tasks
    reviewable as one coherent surface.
(d) Dependency shape and width, incl. unrelated work chained, dependent work parallel.
    Flag standalone changelog or evidence-correction tasks after every small fix, and
    acceptance scheduled while later mutation tasks are still planned (it should use
    `wait_landed` on them). Recommend a coherent work package with internal checkpoints and
    `continue` where useful; goal is not giant tasks, since context limits and
    reviewability still apply, and independent acceptance stays a fresh session where
    product requires it.
(e) Tier and effort not fitting task difficulty.
(f) Missing or vague checks or acceptance criteria.
(g) Tasks too large for one job, judged against task-size guide in foreman.md;
    suggest a chain for work well over guide.
(h) Open each named skill's SKILL.md, judge fit against spec, cite
    description line matched. Flag misfits and an obvious skill not picked; respect
    user's choices.
