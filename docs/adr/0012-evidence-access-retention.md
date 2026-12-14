# ADR-0012: Evidence access, retention, purge, and owner export

- Status: ordered by the owner 2026-12-14, implementing the
  "clear rules for access to evidence and its deletion" condition
  from the second-account (Instinct) evaluation verdict.
  Implemented in `feat/evidence-access-retention`; schema v13,
  skill `wakilmesh/1.17.0` (floor stays 1.10.0).

## Context — where evidence actually lives

Before this ADR the rules were scattered and partly implicit:

- A result's content (outcome, evidence text, verification items)
  is **not** a column anywhere. It lives in the sealed
  `task.result` envelope in the maestro queue (sealed to the
  maestro), in sealed `review.request` copies to each seated
  reviewer, in the executor's own client queue, and as ciphertext
  in the relay mailbox. The maestro record keeps metadata only:
  `task_results` (envelope id, sender, disposition), review
  rounds/seats, `false_commits`, the effects log, traces, and the
  hash-chained audit log (metadata only, no payloads).
- The brief rests in plaintext in `tasks.assign_payload`;
  artifact bytes rest in `artifact_versions.content` with their
  SHA-256; effect descriptions/targets/receipts and gate-return
  details rest in their append-only logs.
- Retention covered acked queue mail, dedup keys, dead invites,
  audit prefix (checkpointed), and traces — default keep-forever,
  manual runs owner-gated, scheduled runs an operator flag. It
  had two holes: acked-queue retention could delete the only
  maestro copy of a result still in review (review dispatch then
  fails: the envelope is gone) or of the accepted result of
  record; and there was no way to delete one task's evidence
  content, or to export it for the owner, at all.
- `file.request` distributed **any** artifact version to **any**
  member who named its id — including non-canonical, conflict,
  and rejected versions of another task's evidence.

## Decision

### Who may see what

| Surface | Owner | Maestro | Executor | Seated reviewer | Other member | Relay |
| --- | --- | --- | --- | --- | --- | --- |
| Task brief | yes (export/CLI) | yes | own task | criteria + contract in the request | no | ciphertext + metadata |
| Result + evidence content | yes (export) | yes (sealed to it) | own result | the round's result, sealed to them alone | no | ciphertext + metadata |
| Verdicts/findings | yes (export) | yes | findings on repair/reject; acceptance notice | own verdict only; no other seat's | no | ciphertext + metadata |
| Effects log | yes | yes | own proposals/decisions | no (judged via result + evidence) | no | ciphertext + metadata |
| Artifacts | yes | yes | submitter/creator + task participants | task participants | **no** (see below) | ciphertext + metadata |
| Audit log / traces | yes (CLI, anchor, export) | yes | no | no | no | no |
| Roster/task metadata | yes | yes | own scope (MCP) | own scope (MCP) | own scope (MCP) | metadata |

Technical enforcement, not agreement:

- Envelopes are sealed pairwise; a reviewer receives the result
  only inside a `review.request` sealed to that seat, verdicts
  return to the maestro only, and nothing about a round is sent
  to anyone until the quorum records (independence in fact).
- MCP is scoped by host identity: member `team_status` is
  self/peers/own queue; maestro `team_status` is roster + task
  metadata and carries **no evidence content**. There is no MCP
  evidence read, export, purge, or retention tool.
- `task-show` prints metadata only (dispositions, rounds,
  counts), never outcome/evidence text.
- **`file.request` is access-checked** (`Store.CanAccessArtifact`,
  enforced in `handleFileRequest` before distribution): the
  requester must be the version's submitter, the artifact's
  creator, the task's assignee or a past assignee, or a seated
  reviewer of that task. Anyone else is refused visibly (notice
  to the requester, `artifact.request_refused` in the audit log,
  no bytes queued). Wider distribution stays possible as an
  explicit maestro act (`maestro file-send`), which is the
  recorded access decision — never a member's unilateral fetch.
- Export and purge exist only on the maestro's local operator
  surface (the trusted surface of ADR-0006; a recorded owner
  decision there is auditable, not cryptographic proof).

Skill agreement only, stated as such (never a guarantee): a
member does not forward evidence beyond its scope, paste it into
memory or chat, or keep local copies after an owner deletion
order; the maestro agent does not relay one task's evidence to a
non-participant; the owner keeps the audit anchor and any export
outside the maestro. The bridge cannot reach into a member's
account to delete its client queue, files, or memory — purge
below is maestro-side, and member-side deletion is an owner
order the member executes and reports.

### Default retention

**Keep forever is the default for every class** (all durations
zero), and that is now codified as `store.DefaultRetentionPolicy`
instead of being only a flag default. Deletion happens only two
ways: a manual run under a one-shot owner approval
(`maestro retention`), or a scheduled policy the owner configured
(`maestro serve --*-retention-days`), which is standing approval
and is now recorded in the audit log at service start
(`retention.policy_active`) so it is never silent. Classes:
acked queue mail, dedup keys, dead invites, audit prefix
(checkpoint seq+hash remains; the chain verifies from it),
traces. Tasks, task results, review rounds, approvals,
overrides, effects, false-commits, and artifact version records
are never retention-deleted. Unacknowledged mail is never
deleted at any age.

New guard: acked-queue retention **never** deletes mail tied to
a task that is not in a purgeable terminal state
(`accepted`/`cancelled`/`outcome_resolved` — `rejected` can be
reassigned, so it is protected too), and never deletes the
accepted result envelope of record. That envelope leaves only
through evidence purge below.

### Evidence purge (owner-approved, one task)

`maestro evidence-purge --task <id> --reason …` records a
one-shot owner approval (`kind=evidence_purge`, bound to the
task and the reason, category irreversible deletion); after
`owner-approve`, `maestro evidence-purge --approval <id>`
executes exactly that purge once. Refused without approval, and
refused for a task not in a purgeable terminal state — checked
at request **and** again at execution, so a stale approval
cannot purge a task that went back to work.

What it removes, in one transaction, audited as
`evidence.purged` with counts and an aggregate SHA-256 over the
deleted envelopes (id + wire hash):

- acked queue envelopes for the task at the maestro (result,
  review copies, verdicts, notices — the content copies);
  unacknowledged mail is kept and counted, never silently lost,
  and a later purge after acknowledgement removes it;
- artifact version **content** submitted under the task
  (fetching it afterwards fails visibly as purged);
- the brief text in `assign_payload`, replaced by a tombstone
  brief that preserves title, classification, sensitive actions,
  plan revision, and the contract (so the context handle of
  record does not change);
- free-text detail in the task's effects log
  (description/target), effect receipts, false-commit details,
  override details/narrowed scope, and approval
  details/decision reasons — redacted to a purge marker inside
  the retention guard (schema v13 makes those three append-only
  update triggers guard-gated, exactly like audit/traces
  deletion already was; outside the guard they still abort).

What remains, deliberately: the task row and title, result and
review metadata (envelope ids, dispositions, seats, verdicts),
effect decisions/codes/rules, artifact version metadata with
SHA-256 and size, traces, and the audit chain including the
purge entry itself. The record still proves who did what, when,
and under which approval; it no longer holds the content.
Member-side copies and relay ciphertext are outside the
maestro's reach (skill agreement above); backups taken before a
purge still contain the content and carry the same sensitivity
until they age out under the owner's backup policy.

Audit-log deletion stays the retention prefix path: entries
older than the approved cutoff are removed as a contiguous
prefix, a checkpoint (seq+hash, linked to the previous
checkpoint) remains, the surviving chain verifies from it, an
external anchor at or before the checkpoint still matches, and
the deletion itself is audited in the surviving chain.

### Owner export

`maestro evidence-export --task <id> --out <file>
[--include-artifact-content]` writes one JSON bundle for the
owner: task record and brief, every queue envelope for the task
(payload opened where sealed to the maestro; envelopes sealed to
a member are listed as metadata with the recipient named, never
fabricated), result/review/effect/false-commit/approval/
override records, artifact version metadata (content base64
only on the explicit flag), traces, and the audit entries for
the task. The file is created 0600, refuses to overwrite, and
the export is audited (`evidence.exported`, with the bundle's
SHA-256); if the audit write fails the file is removed, so
there is no unaudited export copy. Export before purge is the
owner's way to keep the content outside the maestro.

## Consequences

- Rollout: maestro first (schema v13 trigger migration is
  idempotent on open; older backups restore and migrate), then
  member skill 1.17.0. A pre-1.17 member's `file.request` for
  another task's artifact now gets a visible refusal instead of
  bytes; participants are unaffected.
- The evaluation condition is met by rule + enforcement +
  tests, not by a new retention duration: the owner has not set
  one, so the documented default stays keep-forever until he
  does. Setting durations later is configuration, not code.
