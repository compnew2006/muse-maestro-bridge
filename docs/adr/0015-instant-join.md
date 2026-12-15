# ADR-0015 — Instant join: one prompt, reply fingerprint, auto-confirm on match

Date: 2026-12-15. Owner order: a new member links immediately after
installing and replying — one install prompt under the owner's direct
order in the member's own chat, invite inside it, no evaluation phase
and no manual confirmation step in between.

## Decision

- An invite may be issued **instant** (`maestro invite --instant`,
  behind the same recorded owner approval as any invite). It stays
  one-time, short-lived (TTL at most 24h), hash-only at rest, and
  bound to one member name and one role. The role is worker or
  reviewer only: instant never grants maestro, a sensitive role, or
  any widened permission, and role changes remain sensitive actions.
- The member installs, initializes its identity, and **replies with
  its fingerprint in its own chat before joining**. The maestro
  records that reply value on the live instant invite
  (`maestro instant-expect --member <name> --fingerprint <fp>`)
  without asking the owner again — the owner's direct order in the
  member's chat (consent gate, PR #53) is the authorization, and the
  reply channel is the fingerprint security control, exactly as in
  ADR-0006.
- When the sealed join announcement's fingerprint matches the
  recorded expectation, the member is confirmed **in the join
  transaction itself** (`fingerprint.auto_confirmed`, audited), and
  the maestro assigns the first task. No intermediate manual step.
- A recorded expectation that does **not** match refuses the join
  visibly and audited (`fingerprint_mismatch`), without consuming
  the invite, so a corrected reply can still join.
- No recorded expectation means joined-pending: the announcement
  alone never auto-confirms. Expired, consumed, and revoked instant
  invites refuse exactly like ordinary invites.

## Limits, stated plainly

- The expectation is only as trustworthy as the reply channel: it is
  the fingerprint read from the member's own chat, never a value
  taken from the join announcement or any network content.
- Instant join removes the manual confirmation wait, not the consent
  gate: install text alone still authorizes nothing, a refusal is
  final, and sensitive work still waits for confirmation, a current
  skill version, and recorded owner approval per action.
- Schema v15 adds `invites.instant` and
  `invites.expected_fingerprint`; older invites default to
  non-instant with no expectation.
