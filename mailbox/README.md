# Bridge mailbox — hardened Worker (Task 13)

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

Read-only check through the Cloudflare connector on 2026-12-13: the
`muse-bridge-mailbox` script exists, its only binding is D1 named `DB`, and
it has no secrets. **This file was not deployed over the live service in
Task 13**: the live script text cannot be fetched through the connector in
a comparable form, so there is no evidence the live copy matches the
repository prototype verbatim, and a blind deploy could touch a running
service. Deploying is an owner-approved step:

1. Save the script's current settings (compatibility_date and bindings)
   from the Cloudflare dashboard or the read API.
2. Deploy `mailbox/worker.js` with exactly the same bindings (the same D1
   `DB`; no schema migration — `schema.sql` as-is, no new columns).
3. Verify: `GET /healthz` = 200, join with a test invite,
   send/pull/acknowledge, then repeated failed join attempts reaching 429.
4. Roll back on any breakage: redeploy `prototype/mailbox/worker.js` with
   the same bindings; D1 data is untouched in either direction.
