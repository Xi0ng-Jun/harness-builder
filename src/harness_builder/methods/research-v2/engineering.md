# Engineering an agent for a new setting

Use this as a menu of questions, not a sequence of required stages.

## Locate the failure in a decision

Trace one successful and one unsuccessful decision backwards from the submitted
artifact. Which observation was available *at decision time*? Did the agent know
what to do, have an operation to do it, see its outcome, and have time to react?
An apparent knowledge gap might be a truncated tool return, stale state after a
retry, an ambiguous success signal, or an inaccessible dependency. Check the
actual execution path. Change one input to distinguish plausible explanations.

## Transfer the ability, not just the explanation

For example, if a solver keeps reporting a stale build, a one-line instruction
might suffice when the final path is always known. If the path changes during
retries, consider binding evidence to an artifact identity, inspecting the actual
submitted bytes, or redesigning the operation that publishes them. An automatic
check can also be harmful: a slow check may consume the last chance to submit,
and a false alarm can replace a good answer. Test both success and failure paths.

Think about *when* an intervention matters. Rare knowledge may fit a searchable
reference better than a global instruction. A compact observation at decision
time can outperform a detailed manual. A tool the solver never discovers costs
context but buys nothing. A change to an open runtime can help when the issue
is in compaction, retry policy or event handling; a wrapper may be cheaper to
maintain. Use the actual product's start contract, dependencies and permissions.
Run probes in target conditions. Verify that a changed path is reached, not just
that the code exists. Keep private research inputs out of the runtime.

## Distinguish mechanism evidence from outcome evidence

Can a trace or local probe refute the hypothesis cheaply? Does the *saved* solver
produce the behavior on a clean run? Does the score move on comparable tasks,
including a previous success that the change might break? A single favorable
sample can be noise. Keep contrary results, invalid runs and missing comparisons
distinct. Reassess the incumbent as evidence arrives; do not combine scores from
different versions as if they were one candidate. Weigh the time to resolve an
uncertainty against the cost of leaving the strongest candidate untested.

For example, two revisions can each beat the original while being tested on
different tasks. Their reported gains alone cannot rank them. What result
would make you reverse your preference? Check whether that observation is
already in the records before spending another run. If a repeated test shows
both better and worse outcomes, compare those traces at the decision you
expected to change. A score difference alone does not establish the cause.

## Improve the research process when it pays back

If repeated trace analysis dominates, a reusable query may help. If alternatives
would benefit from independent evidence, delegate narrow, non-overlapping work
and reconcile disagreements. If handoff costs dominate, stay in one context.
Record how to reproduce a finding and when it fails, not an ever-growing transcript.
Assess a new research technique by whether it changes a decision or frees time
for a more informative experiment, not by the number of tools or workers built.
