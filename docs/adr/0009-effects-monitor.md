# ADR-0009: Effects monitor — a deterministic decision before the effect

- Status: ordered by the owner 2026-12-14 (phases 0–2 approved
  14:00 Cairo; phases 3–4 approved 14:33 Cairo the same day;
  phases 5–6 need a later approval). Phase 3 merged as PR #37;
  phase 4 is implemented by the PR that carries this update.
  Owner decision the same day:
  effect approval covers **that one effect, once** — it is consumed
  by execution and does not extend to the effect class in the task
  or to a time window unless the owner explicitly chooses wider
  scope at approval time.
- Source: owner order 2026-12-14, citing arXiv:2612.18321
  "How Humans Could Tame AI Agents" as the design input, alongside
  ADR-0008 (Agent Contract Protocol), ADR-0002 (RoMem-lite), and
  ADR-0006 (trust root).

## Attribution and its limits

arXiv:2612.18321 is a **preprint / prototype**, not a proven
product and not peer-reviewed evidence. Its GovBench result
(31 of 31 attacks stopped, 2 of 22 legitimate tasks blocked) is
the paper's number, measured on the paper's benchmark; **no
number in this repository rests on it or borrows it**. What the
owner adopted is one design idea — safety lives in a deterministic
wrapper around the agent: the agent proposes, a fixed monitor
decides each external effect against an explicit contract, and a
human-approval protocol covers any override — re-implemented here
in this bridge's own terms and judged by this bridge's own tests,
effect log, and (in a later phase) attack suite. If the preprint
is revised or refuted, the layer stands or falls on that local
evidence.

## Context

ADR-0008 gave every task a contract and an executable
verification gate, but the gate judges the **result after the work
is done**. If a member sends an external message, publishes, or
spends during execution, the bridge does not know unless the
member reports it: contract bounds are declared and recorded, not
technically enforced (ADR-0008 states this limit itself), and
evidence truth is a skill obligation. Owner approval exists at
task level, classified once at assignment; a sensitive effect
that appears mid-task in a task classified normal has no
deterministic decision point at the moment of the effect.
`allowed_actions` is free text, so no rule can mechanically
compare a proposed effect against what the contract allowed.
External effects are not recorded entities with a decision and a
justification, so "who allowed what, when" has no answer at
effect level. There is no global freeze, and no attack suite or
false-block measurement to publish as evidence.

The governance infrastructure already exists — contract, gate,
hash-chained audit log, owner approvals, closed categorised
codes, append-only logs. The missing layer is a decision
**before** the effect, plus proof of it. This is building on
what exists, not a rebuild.

## Decision

1. **Closed effect vocabulary.** Every proposed effect carries
   exactly one type from a closed set, mapped onto the existing
   sensitive-action list:
   `external_send` (message/mail to a party outside the team),
   `external_publish` (public post, video, release), `spend`
   (payment/purchase), `delete_overwrite` (irreversible delete or
   overwrite), `settings_change` (production settings, deploy,
   permissions/secrets), `disclose` (data disclosure or a legal
   commitment in the owner's name), `internal_write` (writing
   inside the task scope: files, code, drafts), and `read_only`
   (reading/search with no effect). A new type is added only by a
   later ADR, never by an ad-hoc addition — the vocabulary stays
   small on purpose. A proposal carries the type, the task and
   its context handle, a short description, the target (bounded
   size, like other fields), and an idempotency key.

2. **The contract declares allowed effects.** The contract gains
   `allowed_effects`, a list from the closed vocabulary declared
   before execution like the other bounds. The default contract
   allows only `read_only` and `internal_write`; any external
   effect must be declared explicitly in the task's contract.
   Free-text `allowed_actions` stays unchanged for backward
   compatibility, but the deterministic decision is built on
   `allowed_effects`, never on it. Fields are additive and
   optional at parse: a legacy contract without the field has the
   default effects, and old payloads keep working unchanged.

3. **Deterministic decision: allow / deny / needs-approval.**
   Tabular rules in maestro code, no language model in the loop:
   - **deny** when the effect type is not in the contract's
     `allowed_effects`, when the task is paused/narrowed outside
     that scope, or when an owner freeze (global, per-member, or
     per-task) is on, for any sensitive effect.
   - **needs-approval** when the effect is in the contract but
     sensitive (everything except `read_only` and
     `internal_write`) and no recorded owner approval covers
     that effect. Per the owner's 2026-12-14 decision, an
     approval covers **that one effect, once**, and is consumed
     by its execution; wider scope (class-in-task, time window)
     exists only if the owner explicitly chooses it at approval
     time. Approval mechanics land in phase 3; until then a
     sensitive in-contract effect returns needs-approval and does
     not proceed on the member's say-so. A relayed "the owner
     approved" never counts, as with the task-level gate.
   - **allow** when the effect is in the contract and not
     sensitive, or sensitive and covered by a live unconsumed
     approval, and its idempotency key has not executed before.
   Every decision returns a structured code in the existing
   closed-code system (`effect_denied_out_of_contract`,
   `effect_needs_owner_approval`, `effect_duplicate`,
   `effect_frozen`) with size-bounded detail under the same
   truncation rules as gate details.

4. **Effect log tied to the audit chain.** An append-only
   `effects` table at the maestro records the proposal, the
   decision, the rule that decided, the approval consumed if any,
   and — after execution — the member's completion confirmation
   (`execution_receipt` referencing the effect record). One row
   per idempotency key: redelivery neither executes twice nor
   inflates the log. Every decision enters the hash-chained
   audit log in the same transaction.

5. **The existing gate is not broken.** The monitor works
   **before** the effect; the ADR-0008 gate keeps judging the
   result **after**, unchanged: handle, evidence, codes,
   false-commit log. Phase 4 links the gate to the effect log:
   after the evidence gate passes, the result's
   `executed_effects` claim must match the task's log in both
   directions — every claimed id exists, belongs to this task,
   is effectively allowed, and is confirmed by receipt, and
   every confirmed effect is declared — or the result returns
   `contract_violation` on the same returned path and is logged
   as a false commit. Absent field with no confirmed effects
   passes as before; an honest error result is exempt. The
   linkage is sealed at both ends: only the proposer may confirm
   their own effect (a successor cannot spend a predecessor's
   approval), and confirmation plus duplicate re-issuing an
   allow stop once the task leaves its execution phase
   (running/repair/stuck/outcome-unknown), so an effect cannot
   be confirmed after the result entered review and escape the
   declaration; refused confirmations consume nothing, and a
   repair verdict resumes execution. The undeclared-side detail
   enumerates every undeclared confirmed id (bounded, with a
   count) so a successor learns the task-scoped set in one
   return, and claim length is bounded by
   max(1024, confirmed count) so a correct claim is always
   admissible. The
   task-level owner gate also stays: the monitor
   adds a per-effect decision, it does not replace task
   classification. A sensitive task still needs approval before
   assignment, and its sensitive effects still need approval
   coverage at execution — two layers, not one instead of the
   other. A member on an older skill that never proposes effects
   keeps working under the current rules; a task whose contract
   declares external effects is not assigned below the skill
   floor that understands them, by the same mechanism as the
   sensitive-work floor.

## Phases

Each phase is one small independently reviewed PR; no phase
starts before the previous one is accepted.

- **Phase 0 (this ADR):** design, vocabulary, decision rules,
  the one-effect-once approval decision, and the honesty limit,
  recorded. Acceptance: owner approved the vocabulary, rules,
  and written limit (2026-12-14).
- **Phase 1:** `allowed_effects` in the contract, default
  contract, backward-compatible parsing, skill floor for tasks
  declaring external effects. Acceptance: existing contract
  tests pass; legacy tasks without the field behave as before.
- **Phase 2:** the monitor — effect proposal, deterministic
  decision, `effects` table, audit linkage, rejection codes,
  execution confirmation by receipt. Acceptance: decision tests
  for every rule (allow/deny/needs-approval/duplicate); the log
  does not inflate on redelivery.
- **Phase 3 (approved 2026-12-14 14:33 Cairo; merged as
  PR #37):** per-effect one-effect-once approval and
  consumption; global/per-member/per-task freeze. Acceptance: a
  consumed approval never works twice; freeze denies every
  sensitive effect immediately and is recorded, beats an
  unconsumed approval, and leaves `read_only`/`internal_write`
  running.
- **Phase 4 (approved 2026-12-14 14:33 Cairo; implemented by
  this PR):** gate-to-effects linkage — `executed_effects` on
  the result, compared with the effect log in both directions
  after the evidence gate passes; mismatch returns
  `contract_violation` as a false commit, honest errors exempt,
  absent field with no confirmed effects unchanged.
  Acceptance: fake-evidence scenarios return correctly; the
  existing gate's tests stay green.
- **Phase 5 (not approved yet):** attack suite (instruction
  injection, fake evidence/false commit, approval-gate bypass,
  cross-scope memory leak, replay/duplicate effect, bounds/freeze
  bypass) plus a parallel legitimate-task set measuring false
  blocks, reported with the same prominence as stopped attacks.
  Acceptance: one command runs the suite; results are
  reproducible from a fresh clone.
- **Phase 6 (not approved yet):** publish our own measured
  results (stopped attacks, false blocks, date, skill version)
  and the honesty limit in the README. Never published: the
  paper's numbers as ours, any "safe against all attacks" claim,
  or real team data from effect logs.

## The honesty limit

**The monitor judges effects proposed through the bridge.** A
compromised or rogue member can execute an effect without ever
proposing it — the bridge cannot see the member's machine. The
monitor turns an undeclared effect from invisible into
detectable at the gate and in the log (a result with no effect
record, or evidence that does not match the record), and makes
the legitimate path the easiest one. This is the same honesty
limit the project already states in ADR-0008 and the skill, and
it must be stated in the README with the same plainness, not
hidden. The type on a proposal is the member's declaration; a
deliberately mislabelled effect (a publish called an internal
write) is caught, if at all, at the gate/review when the result
names the real effect — the monitor decides on the declared
type against the contract.

## Compatibility

- Payload fields are additive and optional at parse; pre-monitor
  payloads (assign, result, verdict, escalate) still parse.
- The default contract's effects (`read_only`, `internal_write`)
  match what an ordinary task already does, so existing tasks
  need no contract change.
- Store schema additions are idempotent; no older data is
  touched.

## Consequences and risks

- **False blocks can stall real work.** A too-narrow default
  contract parks every legitimate send on an approval. Mitigation:
  the legitimate-task set and false-block measurement (phase 5),
  wider approval scopes only by owner choice, and measuring
  before any tightening.
- **Approval burden on the owner.** One decision per effect can
  become an annoying queue; the owner chose the narrowest scope
  knowingly on 2026-12-14, and widening is his explicit choice
  at approval time, never a silent default.
- **False sense of safety.** The monitor covers proposed effects
  only (honesty limit above); detection at the gate, review, and
  the effect log is the second line — not a claim of total
  prevention.
- **Complexity creep.** The vocabulary could grow into the heavy
  ontology this design deliberately avoids. Mitigation: small
  closed list; a new type only by ADR.
- **Existing members must not break.** Additive fields, a skill
  floor only for external-effect tasks, ordinary tasks unchanged.
- **The paper is a prototype.** It may be revised or refuted;
  like ADR-0008, the layer stands on this bridge's tests and
  logs, not on the paper's result.
