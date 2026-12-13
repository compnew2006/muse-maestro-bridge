# Worker mailbox prototype — transport gate (throwaway)

Owner decision, 2026-12-12: a Cloudflare Worker mailbox in the owner's
account is the transport-half candidate, after Cloudflare Tunnel was blocked
by Muse environment egress. This is an **owner-owned** relay and partially
amends the "no external broker" decision; the maestro remains the
decision-maker and registry, and the mailbox is transport and queue only.

## What was built

- A Worker named `muse-bridge-mailbox` at
  `https://muse-bridge-mailbox.noiemany.workers.dev`
  (workers.dev chosen as the cleanest option: no new DNS and no touching of
  any existing service; `bridge.art-x-media.com` remains reserved for the
  tunnel attempt).
- D1 named `muse-bridge-mailbox` for the durable queue. D1, not KV: we need
  atomic invite consumption, idempotent insert by message id, and ordered
  pulling of unacknowledged mail, and KV with its eventual consistency does
  not give those guarantees.
- No admin endpoint and no admin secret in the Worker: invites are seeded in
  D1 directly from the maestro side (SHA-256 hash only), and the member
  redeems one once for a member token stored hash-only. Identity, signing,
  and the trust root are in Task 1B/2, not here.
- Endpoints: `GET /healthz`, `POST /join`, `POST /send`, `GET /inbox`
  (unacknowledged only), `POST /ack`. Authentication failure is refused 401
  and logged in `auth_log` with no token.

## Live evidence (2026-12-12, from this side over HTTPS)

```text
healthz 200
unauth inbox 401 | unauth send 401 | bad token 401
maestro join 200 (token issued) | invite reuse 401
send to absent member-b 200 queued
duplicate send 200 duplicate:true | id conflict 409
member-b join after absence 200
member-b inbox: gate-msg-1 from maestro ("hello while absent")
ack 200 | inbox after ack [] | ack again 200 (idempotent)
reply member-b->maestro 200 | maestro inbox: gate-msg-2
```

A defect found and fixed during testing: invite-expiry comparison was textual
between two different time formats and refused a valid join; it became a
`datetime()` comparison in SQL, and the whole thing was redeployed and
retested.

Explicit limits: this is transport proof through an owner-owned relay from
one side (two trial clients from this side), not a live second-account
connection and not agent wake. Gate trial tokens were never saved; any later
join needs a fresh invite. The double gate stayed open until the second
account's client connected to the mailbox and its agent was woken live.
