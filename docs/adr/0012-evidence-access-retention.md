# ADR-0012: Evidence access, retention, purge, and owner export

- Status: ordered by the owner 2026-12-14, implementing the
  "clear rules for access to evidence and its deletion" condition
  from the second-account (Instinct) evaluation verdict.
  Implemented in `feat/evidence-access-retention`; schema v13,
  skill `wakilmesh/1.17.0` (floor stays 1.10.0).
- **Superseded in part by ADR-0013** (2026-12-14): the
  keep-forever evidence default, non-expiring participant access,
  and skill-only member-copy deletion below are replaced by
  finite retention with warning, participant access expiry, and
  signed deletion orders/acknowledgements. The access matrix,
  participant-only fetch, owner purge, owner export, and
  operational retention guards stand. Historical text below is
  kept as written.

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
one-shot owner approval (`kind=evidence_purge`, category
irreversible deletion) bound to the task, the reason, and the
exact scope the owner is shown — acked-envelope count and
digest, pending count, artifact content/chunk counts,
redaction counts, project-brief presence, and a warning when
canonical artifact content is in scope (purging it breaks
fetching that version for every task). After `owner-approve`,
`maestro evidence-purge --approval <id>` executes exactly that
purge once. Refused without approval, refused for a task not
in a purgeable terminal state, and refused **unspent** if the
scope changed since the request (mail acked, late artifact, an
earlier purge) — checked at request and again at execution, so
an approval never deletes more or different content than the
owner approved; re-request instead.

What it removes, in one transaction, audited as
`evidence.purged` with counts and an aggregate SHA-256 over the
deleted envelopes (id + wire hash):

- acked queue envelopes for the task at the maestro (result,
  review copies, verdicts, notices — the content copies);
  unacknowledged mail is kept and counted, never silently lost,
  and a later purge after acknowledgement removes it;
- artifact version **content** submitted under the task
  (fetching it afterwards fails visibly as purged), incomplete
  uploads' chunk bytes, and version reference/decision-reason
  text;
- the brief text in `tasks.assign_payload` **and** its verbatim
  copy in `project_steps.assign_payload` for a project-step
  task, replaced by a tombstone brief that preserves title,
  classification, sensitive actions, plan revision, and the
  contract (so the context handle of record does not change);
- free-text detail in the task's effects log
  (description/target), effect receipts, effect owner-decision
  and task-freeze reasons, false-commit details, override
  details/narrowed scope, and approval
  details/decision reasons/action keys (the effect-approval
  key copies target+description) — redacted to a purge marker
  inside the retention guard (schema v13 makes those five
  append-only update triggers guard-gated, exactly like
  audit/traces deletion already was; outside the guard they
  still abort, and the trigger swap on existing databases is
  transactional).

What remains, deliberately: the task row and title, result and
review metadata (envelope ids, dispositions, seats, verdicts),
effect decisions/codes/rules, artifact version metadata with
SHA-256 and size, traces, and the audit chain including the
purge entry itself. The record still proves who did what, when,
and under which approval. Honest limit: some historical audit
details quote free text (an override reason, an approval
detail, a gate-return detail), and purge does not rewrite the
audit chain — those copies remain until audit-prefix retention
removes them; new effect-decision audit entries no longer copy
the effect target. Purge removes the content surfaces, not
every quoted fragment in the accountability log.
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
only on the explicit flag — `file.chunk` envelope payloads are
artifact bytes too and are omitted, marked, without it), traces,
and the audit entries for the task. The file is created 0600
and refuses to overwrite; intent is audited before writing
(`evidence.export_started`) and completion after
(`evidence.exported`, with the bundle's SHA-256), and if the
completion audit fails the file is removed. Export before
purge is the owner's way to keep the content outside the
maestro.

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
- Known limits, stated: artifact-to-task linkage is the
  submitter-asserted envelope task id (the maestro does not
  verify the submitter participated in that task at upload), so
  access/export/purge scope inherits that claim; participant
  access does not expire, and a member pending re-confirmation
  after key rotation keeps participant fetch rights (revocation
  still blocks at envelope accept). Tightening either is a
  later owner decision, not silently assumed here.
