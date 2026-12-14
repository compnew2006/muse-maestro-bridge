# ADR-0013 — Finite evidence retention, participant access expiry, signed deletion

Date: 2026-12-14. Status: implemented in this change; live rollout
pending (maestro binary first, then member skill/client 1.18.0,
then the mailbox Worker deploy by the owner/operator). Nothing in
this change invites or messages any Instinct account.

Supersedes ADR-0012 in part: the keep-forever evidence default,
non-expiring participant access, and "member copies are a skill
obligation only" are replaced below. ADR-0012's access matrix,
participant-only `file.request`, owner-approved one-task purge,
owner export, and retention guards otherwise stand.

## Why

The second-account Instinct evaluation asked for locked rules
before it would consider joining: a specific default retention
for evidence/mail/results after task closure, owner-configurable
within bounds, warning before automatic deletion, deletion only
under documented policy or documented owner approval, automatic
expiry of participant access, and honest deletion limits for
member-local and relay copies. Keep-forever was a placeholder
("the owner has set no duration"), not a decision worth keeping:
it grows exposure indefinitely and makes every future deletion a
special event instead of a routine, warned, audited one.

## Decision

### Finite retention (default 90 days, warning 14 days)

- A task closes when it enters a purgeable terminal state
  (`accepted`, `cancelled`, `outcome_resolved`); the store stamps
  `closed_at` then (schema v14; pre-existing terminal tasks are
  backfilled from `updated_at`).
- **Default policy: evidence content, task mail, and result
  envelopes are deleted 90 days after closure.** Ninety days is
  one quarter: long enough for disputes, follow-up repair, and an
  owner export, short enough that content does not accumulate
  forever. The owner is **warned 14 days before** the deletion
  date (persisted alert + audit; two weekly owner cycles to
  export or hold).
- Owner-configurable within bounds (`maestro evidence-policy
  --set`, actor + reason required, audited): retention 7–730
  days, warning 1–30 days and less than retention, participant
  access 0–90 days and not more than retention. The floor stops
  a typo deleting evidence before disputes surface; the ceiling
  keeps "finite" honest — keep-forever is no longer a setting.
  A task that must stay longer gets an owner **hold**
  (`maestro evidence-hold`, reason required, audited; retention
  skips held tasks entirely) or an owner export.
- The warning promises a date: deletion happens at the later of
  `closed_at + retention` and the warned delete-after date.
  Shortening the policy never accelerates a warned task, and a
  task already overdue when the policy first runs (legacy tasks
  on upgrade) gets its warning plus the full warning grace —
  no surprise deletion.
- Deletion under this standing policy is the documented owner
  approval; the effective policy (default or owner-set) is
  audited at every service start, each warning and purge is
  audited and alerted, and `maestro evidence-retention` previews
  the clock. A one-off earlier deletion still goes through the
  owner-approved `evidence-purge` (ADR-0012).
- A purge does not end the clock while content remains: unacked
  mail an owner purge kept, and content arriving after any
  purge, stays on the retention clock (warning first if the
  task never warned; a warned task past its date purges the
  remainder on the next pass) and the repeat purge reopens
  previously-acked deletion orders, because members may hold
  copies of the new content.
- Policy purge deletes acked **and unacknowledged** task
  envelopes (except the deletion order/ack record itself),
  artifact content/chunks, the brief and project-step brief
  (tombstoned), and free-text log detail — the same content
  scope as owner purge. Hashes, metadata, decisions, traces,
  task/result/review records, and the audit chain remain: they
  are the accountability record, not content. Owner purge keeps
  its ADR-0012 behaviour of never deleting unacked mail.
- Operational retention classes (acked non-task queue mail,
  dedup, dead invites, audit prefix, traces) keep their ADR-0012
  rules: keep-forever unless the owner configures a scheduled
  policy or approves a manual run. They are not evidence, and
  operational retention never deletes task mail at any age or
  task state — task mail is owned entirely by this policy, so
  no deletion bypasses the warning or the deletion orders.

### Participant access expiry (default 30 days)

- Participants (executor, past assignees, seated reviewers,
  artifact submitter/creator) may fetch a task's artifacts until
  **30 days after closure** — a month of follow-up — then
  `file.request` refuses them visibly, audited with reason
  `participant_access_expired` and the expiry date, and no bytes
  are queued. Configurable 0–90 days in the same policy.
- Owner/maestro access does not expire: `evidence-export` and
  explicit `file-send` work until the content itself is purged.
- Expiry stops new fetches; it cannot claw back copies already
  delivered. Those are handled by the deletion order below.

### Signed member deletion orders and acknowledgements

- Every purge (policy or owner-approved) records a deletion
  order for each participant who may hold a local copy:
  assignee and past assignees, seated reviewers, artifact
  submitters/creators, result senders, and queue counterparties,
  captured before the queue copies are deleted.
- The maestro sends each order as a sealed, signed
  `evidence.delete` envelope (task, reason `retention_expired`
  or `owner_purge`, closure date, purge digest). Direction is
  enforced at the maestro and the client only: orders are
  maestro → member only; a member cannot order another member
  (or the maestro) to delete evidence. The relay is a dumb
  ciphertext broker — it cannot see envelope types and enforces
  no direction; it only routes by member token. Generic send
  on both sides refuses both evidence types — orders exist
  only as recorded lifecycle acts.
- Members announcing a skill below `wakilmesh/1.18.0` cannot
  parse the order type, so their order is recorded
  `blocked_stale_skill` (visible, alerted) and sends
  automatically once they update and re-announce. Revoked or
  unknown members are recorded blocked the same way. Blocked is
  a state, never a silent drop.
- The member client executes the order against its own store:
  inbound payloads for the task are nulled (dedup metadata
  stays, so redelivery cannot resurrect content), outbound wire
  copies are destroyed and marked deleted so pending mail never
  flushes, and assembled artifact chunks/records/files
  distributed under the task are deleted (an artifact version
  also distributed under another task is kept and reported).
  It then queues a signed `evidence.deleted` acknowledgement
  with exact counts and `scope: client_store`, in the same
  transaction as the deletion. The maestro records the ack
  against the order in its accept transaction (exactly once;
  duplicates change nothing). Unacknowledged sent orders are
  re-sent after 7 days; deletion is idempotent and a repeat ack
  truthfully reports zeros. `maestro evidence-orders` shows the
  state of every order.
- The order wakes the member's agent with a summary and the
  remaining obligation: delete memory, chat, and external copies
  under the skill. That part is a skill agreement, not technical
  enforcement (below).
- Both stores set `PRAGMA secure_delete=ON` and truncate the WAL
  after a purge/deletion, so deleted content is overwritten in
  the database file rather than merely unlinked.

### Relay copies

- The mailbox Worker deletes acked message bodies **7 days after
  the ack** (env `ACKED_MESSAGE_RETENTION_DAYS`, clamped 1–90):
  the durable copies live in the maestro/member stores, the
  relay copy is transport only, and a week covers redelivery
  debugging. Auth-log rows and dead (used/expired) invites go
  after 90 days. Unacked mail is **never** age-deleted —
  delivery must not silently break; it is governed by the
  durable maestro/client copies and ack state.
- Cleanup runs on the Worker's `scheduled()` cron trigger and,
  throttled to hourly, opportunistically on authenticated
  traffic, so deletion still happens if the cron trigger was
  never configured. Deploying the Worker, applying
  `mailbox/retention-indexes.sql` to the existing D1, and adding
  the cron trigger are owner/operator steps; this change does
  not deploy anything. The relay sees ciphertext and metadata
  only; deleting there deletes neither maestro nor member
  copies.

## What cannot be guaranteed (stated plainly)

Technical enforcement covers: the maestro store (policy/owner
purge, participant expiry, audited refusals), the relay copy
(acked expiry), and a cooperating member's client store (signed
order, executed deletion, signed counted ack). It does **not**
cover, and no acknowledgement claims it covers:

- copies in the agent's memory, chat history, notes, or files
  copied outside the client store — skill obligation only;
- screenshots, exports, backups, snapshots, or copies made
  before the order arrived;
- a member who refuses, runs modified software, or falsely
  acknowledges — the ack proves the client reported deletion,
  and an uncooperative member's copies are outside technical
  reach (their order stays visibly unacked/blocked, which is
  the honest signal);
- forensic recovery from storage media despite secure-delete
  and WAL truncation.

## Rollout

1. Maestro binary first (schema v14 migration on open: lifecycle
   and deletion-order tables, `closed_at` backfill). The finite
   default is live from that start and audited; legacy overdue
   tasks warn first with full grace.
2. Members update skill + client to `wakilmesh/1.18.0` and
   re-announce; blocked deletion orders then send automatically.
   The sensitive floor stays `wakilmesh/1.10.0`.
3. Owner/operator deploys the mailbox Worker, applies the
   retention indexes to D1, and adds a daily cron trigger
   (see `mailbox/README.md`).

Skill version: `wakilmesh/1.18.0`.
