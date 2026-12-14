# ADR-0011: Member rename with a reserved old name

- Status: ordered by the owner 2026-12-14 (rename `instinct` to
  `instinct781` instead of a fresh join; the colliding
  `instinct781` invites were revoked first). Implemented in
  `feat/member-rename-clean`; live execution is sequenced by the
  maestro, not by this change.

## Context

A member's name is load-bearing everywhere: the fingerprint
hashes it, envelope signatures and payload sealing bind it, the
roster/tasks/reviews/queue reference it, clients pin peers by
name+fingerprint, and the mailbox token resolves to it. The
alternative to rename — revoke and rejoin under the new name —
loses confirmation, task/review continuity, and history linkage,
and a fresh join under a name another account was about to use
is exactly the confusion the owner cancelled.

## Decision

- **Owner-approved, one-shot.** `maestro rename --member <old>
  --to <new> --reason …` records an approval request (the
  role/invite pattern); execution spends it exactly once on the
  exact approved from→to, re-validating state first so a stale
  approval refuses without burning. Refused: no/pending/rejected
  approval, invalid name (the existing member-name shape),
  existing name, reserved name, `owner`, revoked member, and
  renaming the maestro — every client pins the maestro name and
  fingerprint at init, so that is a re-install, not a rename.
- **Identity carries across.** Same signing/encryption keys,
  roles, confirmation, skill, presence, joined-at. The
  fingerprint changes because it covers the name; the
  `member.renamed` audit entry links old and new fingerprints
  with the reason and approval, and that recorded owner approval
  is what carries confirmation across (never reset, never
  silently granted).
- **One transaction moves live references:** roster, dedup,
  queue routing columns, alerts, task assignee and
  candidate/excluded/past lists, task results, review executor
  and seats, artifact/project authorship and step assignees.
  Live invites bound to either name are revoked (including a
  pre-issued invite for the new name — the colliding invite this
  feature replaces); other pending/approved approvals naming
  either name are superseded (their action keys bind a name
  whose meaning just changed; re-request under the new).
  Append-only history — audit, traces, false-commits, effects,
  project checkpoints, past approvals/overrides — keeps the name
  as it was; the alias row plus the audit entry are the durable
  old→new link. Queued wire bytes are never rewritten.
- **The old name stays reserved** (`member_aliases`, schema
  v12): in-flight envelopes signed/sealed under it verify
  against the same keys and route/record under the new name
  (audit detail keeps `alias_from`/`alias_to`); announce and
  heartbeat under it land on the new roster row; maestro mail
  addressed to it seals to the new name. Invite, join,
  registration, and rename onto it are refused with the routing
  target named.
- **Release is a separate explicit act.** `maestro
  rename-release --member <old> --reason …`, its own owner
  approval, frees the name for a fresh join (the second account
  joining as `instinct` later). Until then it cannot be claimed.
  The request warns with the count of unacked queue envelopes
  still carrying the old name on the wire, and execution
  refuses (without burning the approval) while any remain:
  drain first, because after a new join claims the name, late
  mail under it belongs to the new holder and old-name
  envelopes from the renamed member no longer verify as theirs.
- **Mailbox: D1 data move, no Worker change, no new token.**
  Auth resolves the token hash to the row's `member_id`, so
  `mailbox/rename-member.sql` moves `members.member_id` and
  unacked `messages` sender/recipient and deletes unused
  old-name invites; `token_hash` is untouched and the member's
  token file keeps working. Keeping an internal transport name
  was rejected: a later join under the released old name would
  overwrite the token row and strand the renamed member.
- **Client: `client rename --from <old> --to <new>`.** Refuses a
  mismatched expected name, the maestro name, `owner`, any
  previous name of this member, or a pinned peer's name.
  Database moves first, identity file is atomically
  replaced with the same keys under the new name, token file
  untouched, previous names remembered as a list (chain
  A->B->C accepts and opens mail sealed to A or B); then it
  announces under the new name (`--no-announce`
  to defer). A crash between the two writes completes on the
  next `Open`. Peers re-pin with `client peer-rename --from
  <old> --to <new> --fingerprint <new>` (owner channel).
- **Running processes adopt the rename; no restart.** A `serve`
  daemon or MCP bridge holds the identity in memory while
  another process renames on the same database: every daemon
  cycle/poll, send, announce, heartbeat, and status first
  refreshes the in-memory identity when the database member
  differs and this identity is in its previous-name list
  (completing the identity-file replace if the renaming process
  crashed after the database move, refusing any other keys).
  A rename committed mid-poll is adopted before a
  `wrong_recipient` refusal, so new-name mail is never dropped
  and acked away by a stale process. Sequence: leave the
  daemon/bridge running, run `client rename` from any shell on
  the same database, and the next cycle announces/heartbeats
  and polls as the new name.
- **Sequence (each step leaves the member connected):**
  1. New maestro binary live; new client binary on the member
     (still under the old name).
  2. Owner approval recorded; `maestro rename --approval …`
     executes. Old-name mail now routes to the new roster row;
     forwarding addresses the new mailbox name.
  3. `rename-member.sql` on the mailbox D1; verify the SELECTs.
  4. Member: `client rename --from <old> --to <new>` (announces);
     a running serve daemon/MCP bridge on the same database
     adopts the new name on its next cycle/send/status — do
     not restart it, and do not stop it first. Verify presence
     under the new name, confirmed, new
     fingerprint; send/reply a test notice.
  5. Peers `peer-rename`. Later, only when the old name is to be
     reused: drain, `rename-release` approval + execute, then
     fresh protocol + mailbox invites for the new holder.
  Failure at any step retries that step: before (2) nothing
  moved; after (2) old-name announce/heartbeat/mail still land;
  after (3) the transport sender may be the new name while
  envelopes still say the old — the poll accepts the rename
  counterpart; after (4) everything is the new name and the old
  stays reserved.
- Skill `wakilmesh/1.15.0` (floor stays 1.10.0; older binaries
  simply cannot rename or open old-name mail — upgrade the
  renamed member and its peers first). Rebased over the effects
  phase-3 schema v11 / skill 1.14.0 as schema v12 / skill
  1.15.0.

## Limits

- Historical records keep the old name by design; reading
  history across a rename means following the alias/audit link.
- A peer that has not re-pinned refuses the new name as unknown
  sender (visibly, redeliverable) until `peer-rename`.
- Release refuses while unacked queue mail carries the old
  name; mail outside the maestro queue (already forwarded,
  never acked at the relay) remains the operator's to drain
  before a fresh join claims the name.
- The maestro name itself cannot be renamed (see above).
