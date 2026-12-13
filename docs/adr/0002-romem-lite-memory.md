# ADR-0002: RoMem-lite memory instead of broad sharing

- Status: approved (amended owner decision, evening of 2026-12-12)
- Source: the design document, owner decision 5 and "Memory model:
  RoMem-lite"; the implementation plan, global constraints and Task 6.

## Context

The owner's first memory decision was broad sharing between members. The
owner amended it on the evening of 2026-12-12 to the RoMem-lite model,
after the RoMem paper (arXiv:2612.17124, 10 December 2026): shared or
task-organized memory lost in the paper's experiments to role-owned memory
(67.94 on average, +5.69 over the strongest alternative, best in 8 of 9
settings).

The bridge's memory goal is specific: a member asks another about something
in that member's memory and gets back a structured reply with source, date,
and confidence, without copying a whole memory or exposing raw records, and
with a log showing who asked about what and when. Sharing with no log is an
explicit anti-goal in the design: a failure even if it works technically.

## Decision

We apply RoMem-lite, a light version of the paper's idea for our team:

- Every account has a raw pool seen in full only by its owner; no whole
  memory is ever copied across the bridge, and raw records never reach the
  maestro.
- The bridge at the maestro keeps only collaboration traces: who handed
  what to whom, who reviewed, what was changed, and what was approved, as a
  simplified handoff/review graph.
- What travels between members is scope-limited insights: private, pairwise,
  or for the task's sub-team — never to everyone by default.
- A memory question returns a documented insight (answer + source + date +
  confidence + scope), not the raw record; the memory owner sets the
  insight's scope and refuses (`memory.refuse`) sensitive or
  out-of-task-scope information.
- Recurring patterns from collaboration traces gradually become reusable
  insights with their scope, instead of raw text accumulating at the
  maestro — and only after measurement (see Consequences).

## Rejected alternatives

1. **Broad sharing** (the first decision): simpler, but it copies or exposes
   what the task does not need, conflicts with the paper's evidence that
   role-owned memory beats shared memory, and makes every member responsible
   for everyone else's memory.
2. **Task-organized shared memory at the maestro:** loses in the paper's
   experiments to role-owned memory, and turns the maestro into a sensitive
   raw-text store and a single leak point.
3. **No memory sharing at all:** cancels the first proof test the owner
   chose (a memory question between two accounts) and puts the owner back as
   the manual relay carrying context personally — the project's first
   anti-goal.

## Consequences

- Memory belongs to its owner; the bridge transports insights and records
  traces, and owns nobody's memory. This matches the project boundary: the
  bridge is infrastructure, and the intelligence lives in the Muse
  accounts.
- **Explicit limit, never claimed otherwise:** insight scope is a
  skill-level agreement, not a technical guarantee; the bridge sees only the
  reply text the member agent returns, so it cannot technically enforce
  raw-record protection. We never claim protection the system cannot
  enforce.
- Transferring the paper's result to our team is measured, not assumed: its
  experiment setup differs from one owner's accounts. Task 6 therefore
  builds the minimum first (documented question/reply/refusal + trace log)
  and measures insight reuse in later work before building the full trace
  graph and insight distillation.
- Every question, reply, and refusal is recorded as a trace at the maestro;
  refusal is a designed, normal path, not an error.
- Memory exceptions and log retention/deletion are owner decisions recorded
  before Task 6 hardening (a decision gate in the plan).
