# ADR-0008: Agent Contract Protocol layer

- Status: ordered by the owner 2026-12-13; implemented on
  `feat/agent-contract-layer` (skill `muse-bridge/1.10.0`, store
  schema v9). Merge follows the usual independent review.
- Source: owner order 2026-12-13, citing arXiv:2612.16953 as the
  design input, alongside ADR-0002 (RoMem-lite), ADR-0006 (trust
  root), and the existing task lifecycle/review record.

## Attribution and its limits

arXiv:2612.16953 is a **preprint / proof-of-concept**, not
peer-reviewed evidence. This ADR does not claim its results
transfer to this bridge, and no number in this repository rests on
it. What the owner adopted from it is a set of design concepts —
a stable context handle per task, bounds declared before
execution, structured error signals instead of free text, an
executable verification gate before a result may complete, and
measuring false commits — re-implemented here in the bridge's own
terms and judged by this bridge's own tests and false-commit log.
If the preprint is revised or refuted, the layer stands or falls
on that local evidence.

## Context

Before this layer, a result entered review on assertion plus
free-text `evidence`: the shape required the field, nothing
checked that the result answered the context it was assigned
under, that any particular check had been run, or that a failure
was reported as a failure. Bounds lived in prose (`scope_of_work`)
with no declared file scope, tools, time budget, or allowed
actions, and refusals/declines/blockers were free text the record
could not count. Reviewers judged evidence against taste because
the requirement was never declared.

## Decision

1. **Contract on every assignment.** `task.assign` carries a
   `contract`: `context_handle` (stable for the task's life),
   `file_scope`, `tools`, `time_budget_seconds`,
   `allowed_actions`, `required_evidence` (kinds `tests_passed`,
   `file_checksum` with SHA-256, `source_confirmed`,
   `qualified_review`, `execution_receipt`). The maestro fills a
   deterministic default when the caller omits the contract or
   fields of it (handle `ctx-<task-id>`, 4-hour budget,
   `execution_receipt`), so no assignment goes out without one —
   named, available-queue, and project steps alike. The client
   refuses a contract-less assign visibly (`contract_missing`).
   Legacy stored payloads without a contract still parse; their
   effective contract is the same deterministic default, which
   `sendAssign` puts on the wire, so wire, gate, and status
   cannot disagree.
2. **Structured error codes.** A closed, categorised `ErrorCode`
   set travels in result `error {code, detail}`, accept
   `decline_code`, progress `blocker_code`, verdict
   `finding_codes`, escalate `code`, gate-return notices, and
   audit metadata. Each field accepts only its own category:
   `decline_code` only decline codes, `blocker_code` only
   blocker codes (and requires blocker text), `finding_codes`
   only finding codes and never on an accept verdict, a result
   `error.code` only member result-error codes (never a gate
   code — that is the maestro's judgment), and an escalate
   `code` only result-error/blocker codes. The escalate code is
   carried into the task event and audit record; the client
   senders set it where one applies (approval request and
   sensitivity raise default `permission_denied`, a direct
   escalate report `blocked`, explicit code wins). Unknown or
   wrong-category codes are malformed. Detail text accompanies
   a code; it never replaces it.
3. **Executable verification gate at the maestro store.** Inside
   the envelope-accept transaction, a candidate result (the
   assignee's, from running/repair/stuck-from-running/
   outcome-unknown) reaches `pending_review` only if it echoes
   the contract handle, carries well-formed evidence of every
   required kind, and does not honestly report an error.
   Otherwise it is **returned** (`returned_unverified`): the task
   stays running/repair (stuck returns to its pre-stuck state;
   outcome-unknown stays unresolved), no review round opens, and
   the member is notified with the structured code and the
   handle to echo (`task_result_returned`). Codes:
   `missing_verification_evidence`,
   `invalid_verification_evidence`, `context_handle_mismatch`,
   `honest_error_reported`. The result's contract fields
   (handle, verification entries, error code) are parsed
   leniently on the maestro envelope path
   (`task.ParseResultForGate`; strict everywhere else, including
   sender-side `ParseResult`) precisely so invalid evidence —
   bad SHA-256, unknown kind, empty detail, malformed handle,
   unknown/wrong-category error code — reaches this gate and
   returns with notice and log row instead of being
   parse-rejected pre-auth with no disposition or record.
   `file_checksum` evidence binds to the result: when the
   result names `files`, the evidence `ref` must match one of
   them, else the evidence is invalid. An honest structured
   error returns without completion — reporting failure is
   correct behaviour, not a completion and not an offence: it
   is recorded in the log with its code but is **not** a false
   commit, is excluded from the false-commit headline count,
   and alerts as `task_honest_error`, never `task_false_commit`
   (which completion-claim returns raise).
4. **False-commit log.** Every gate return is a durable,
   append-only `false_commits` row (task, envelope, member, code,
   detail, time; one row per envelope, so redelivery cannot
   inflate it), plus an audit event in the same transaction
   (`false_commit`/`honest_error` flags distinguish the two).
   Queryable per task or overall (`Store.FalseCommits`, honest
   rows marked `Honest`); `CountFalseCommits` is the headline
   number and excludes honest errors, which
   `CountHonestErrors` counts separately. Surfaced in
   `maestro task-show`/`tasks` (`false_commits=` /
   `honest_errors=`) and MCP `team_status`
   (`false_commits`/`honest_errors` per task). This is the
   measurement instrument: whether contracts reduce false
   commits is read from this log, not asserted — and honest
   failure reporting must never inflate it.
5. **Reviewers judge against the contract.** `review.request`
   carries the contract and the criteria name the handle and
   required evidence. The gate checks presence, shape, and
   handle; the truth of claimed evidence remains reviewer
   judgment (skill section 16 honest limit).
6. **Surfaces.** CLI `task-assign` contract flags, `printTask`
   handle/required-evidence, client owner-gate `--code` flags,
   MCP `send_task` contract fields, `submit_result`
   handle/verification/error, `review_verdict` finding codes. Skill bumped to `muse-bridge/1.10.0`; the
   sensitive-work floor moves with it, so a member on 1.9.0 takes
   no sensitive work until updated.

## Compatibility

- Payload fields are additive and optional at parse; pre-contract
  payloads (assign, result, verdict, escalate) still parse.
- The standalone store `RecordResult` path over a pre-contract
  record remains the legacy path (no result content to judge);
  over a contract task it gates like any result, and
  `RecordResultContent` carries the parsed result explicitly.
  The envelope path always gates.
- Store schema v8 → v9 adds `false_commits` idempotently; no
  older data is touched.

## Consequences

- A result that would previously have entered review on assertion
  now returns to its executor with a code; members must echo the
  handle and attach evidence (skill 1.10.0 teaches this; the
  return notice repeats the handle).
- The default contract is a floor (`execution_receipt`), not a
  recommendation: a maestro who never tightens it gets a weak
  gate. Tightening per deliverable is a skill obligation.
- Bounds (`file_scope`/`tools`/`allowed_actions`/budget) are
  declared and recorded, not technically enforced against the
  member's machine — the bridge cannot see it. Exceeding them is
  an escalation obligation; the gate enforces only the evidence
  bar. This limit is stated in the skill, not hidden.
