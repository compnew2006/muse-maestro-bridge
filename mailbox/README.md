# Bridge mailbox — hardened Worker (Task 13)

> **ADR-0014:** the self-hosted relay (`cmd/relay`, deploy guide in
> `deploy/README.md`) is the primary deployment going forward, with
> the identical contract plus WebSocket push. This Worker remains
> the live deployment until the owner migrates, and the rollback
> path afterwards.

`worker.js` here is the hardened production version of the gate prototype
(`prototype/mailbox/worker.js` remains the gate reference and rollback
copy). Exactly the same endpoints and semantics (`GET /healthz`,
`POST /join`, `POST /send`, `GET /inbox`, `POST /ack`), plus rate limits
from D1 state itself, so they survive isolate restarts:

- **Join:** 10 failed attempts for a claimed member in 10 minutes → 429,
  and the valid invite is not consumed while limited.
- **Auth:** 30 failures from one IP (only its hash is stored) in
  10 minutes → 429.
- **Send:** 300 messages from one sender in a minute → 429.
- `claimed_member` in `auth_log` is sanitized to a member-name shape or an
  `ip:<hash>` marker; no raw attacker text in the log.

Local test (no network, no account):

```sh
node --test mailbox/worker.test.mjs
```

## Deploying it (owner's Cloudflare account) and seeding invites

The mailbox URL used in the install prompts comes from this deployment:
the owner deploys this Worker plus its D1 database into the owner's own
Cloudflare account, and the resulting `https://…workers.dev` (or
custom-domain) URL is `{{MAILBOX_URL}}`. Verify before any join:
`GET {{MAILBOX_URL}}/healthz` must return 200.

There is deliberately no admin endpoint and no admin secret in the Worker.
A mailbox invite is seeded by the owner directly in D1: the owner generates
a fresh random one-time secret per member and inserts **only its SHA-256
hash** into the `invites` table (`invite_hash`, `member_id`, `expires_at`,
`used_at` — see `schema.sql`), bound to that member's name with an expiry.
The secret itself is delivered only in that member's chat, inside the
filled install prompt; the member redeems it once (session-only
environment variable), the Worker consumes it atomically, and the issued
member token is stored hash-only in D1. The maestro never generates mailbox
invites. A suspect or expired invite is replaced by seeding a fresh hash,
never by re-sending the old value; invites never live in the repository,
memory, or logs.

## Live deployment status

**Deployed live 2026-12-13 14:06Z** during the contract-layer trial,
after the prototype's `/inbox` returned 500 on a full 100-message page
(101 bound parameters over D1's 100 limit; fixed in PR #25). Settings
were read first (compatibility_date 2026-12-01, single D1 binding
`DB`, no secrets) and preserved; `healthz` 200 and a 568-message
backlog drained through the new code. Redeploy/rollback procedure:

1. Save the script's current settings (compatibility_date and bindings)
   from the Cloudflare dashboard or the read API.
2. Deploy `mailbox/worker.js` with exactly the same bindings (the same D1
   `DB`; no schema migration — `schema.sql` as-is, no new columns).
   For ADR-0013 relay retention also run `retention-indexes.sql` once
   against the existing D1 and add a daily cron trigger (below).
3. Verify: `GET /healthz` = 200, join with a test invite,
   send/pull/acknowledge, then repeated failed join attempts reaching 429.
4. Roll back on any breakage: redeploy `prototype/mailbox/worker.js` with
   the same bindings; D1 data is untouched in either direction.

`schema.sql` also carries indexes for the per-request lookups
(`idx_auth_log_claimed_ts`, `idx_members_token`,
`idx_messages_sender_created`); creating them on the live database is
part of deploying a Worker that relies on them. They exist because on
2026-12-14 the unindexed rate-limit/auth scans burned the account's
D1 daily row-read quota (3.7M rows from this mailbox alone) and took
every app sharing the account down until the midnight-UTC reset.

## Renaming a member (ADR-0011)

No Worker change and no new token: auth resolves the token hash
to whatever `member_id` the row carries. After the maestro
rename executes (`maestro rename --approval …`) and before the
member runs `client rename`, the operator runs
`rename-member.sql` against this D1 database with the two names
substituted, as one batch in order: an in-SQL guard first
refuses (before any write) unless the old row exists and the
new name is free, then `members.member_id` and unacked
`messages` sender/recipient move to the new name, unused
invites bound to either name are deleted, `token_hash` is
untouched. Verify with
the SELECTs in that file (exactly the new row; zero unacked mail
under the old name), then the member renames locally and
announces. If the D1 step fails or is delayed, the member stays
connected under the old name — the maestro routes the reserved
old name to the new roster row — and the step is simply retried.
Never seed a mailbox invite for the old name until the maestro
side releases it (`maestro rename-release`): a join under the
old name would overwrite the renamed member's token row.

## Relay retention (ADR-0013)

Acked message bodies are deleted **7 days after the ack** by
default (env var `ACKED_MESSAGE_RETENTION_DAYS`, clamped to
1–90; unparsable values fall back to 7 rather than disabling
deletion). Auth-log rows and dead (used/expired) invites are
deleted after 90 days. **Unacked mail is never age-deleted** —
delivery must not silently break; durable copies and ack state
live in the maestro/member stores, the relay copy is transport
only and sees ciphertext + metadata.

Cleanup runs two ways, so deletion does not depend on one
configuration step being remembered:

1. `scheduled()` — add a **daily cron trigger** to the Worker
   (Cloudflare dashboard → Worker → Settings → Triggers → Cron
   Triggers, e.g. `17 3 * * *`).
2. Opportunistically, throttled to once per hour, on
   authenticated `/send`/`/inbox`/`/ack` traffic — covers a
   missing cron trigger; a cleanup failure never breaks mail
   flow and retries on the next pass.

Deploy steps for this change (owner/operator; not done by the
PR itself): run `retention-indexes.sql` once against the
existing D1 (indexes only, no data change), deploy the Worker
with the same bindings, add the cron trigger, then verify
`healthz` 200 and send/pull/ack as above. Rollback is the
previous Worker; the extra indexes are harmless to it.
