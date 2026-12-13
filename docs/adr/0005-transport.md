# ADR-0005: Transport — an owner-owned Worker mailbox (gate closed live 2026-12-12)

- Status: **accepted and proven live (2026-12-12)** — the transport half of
  the double gate closed between the maestro and member-b accounts through a
  Cloudflare Worker mailbox in the owner's account.
- Source: implementation plan Task 1 (the second half of the double gate) and
  Review Focus (transport failure = failure of the hosting decision itself),
  the design's "Left to the implementer", and `prototype/wake/NOTES.md`.

## Context

The owner decision: the maestro hosts, and clients connect to it directly.
That assumes the maestro account accepts an inbound connection from other
Muse accounts at a **stable, documented, TLS-protected address**, and that
the address stays stable across service and runtime restarts. If no such
inbound surface exists, the hosting decision itself needs revisiting before
any build (the plan's Review Focus) — alternatives then, such as an external
broker or transport over an existing channel, are owner decisions, not
implementer assumptions.

In the local docs (`~/docs/`) there is no documented surface for a stable
inbound address for a service the agent runs on its account: custom
connectors are an outbound path from the agent to a provider, not receiving;
and local services (systemd guest) are documented as programs that stay
running, with no promise of an external address or survival across VM
replacement. [Confirmed] Absence of documentation is not proof of absence of
capability — so this half of the gate is decided by a live experiment, not by
reading.

## What was proven locally (throwaway prototype, one account)

The same prototype in `prototype/wake/`:

- [Confirmed by experiment] Local loopback connection: an HTTP server on
  `127.0.0.1:8791` accepting `POST /msg` and replying JSON, and
  `GET /healthz` replying `ok`. No local TLS (loopback does not need it; the
  real thing does).
- [Confirmed by experiment] Trial authentication with a one-time token
  generated locally at server start (`crypto/rand`, 24 bytes), printed once
  to the operator, with only its SHA-256 hash kept in memory; never written
  to disk or into git. The first successful acceptance consumes it, reuse is
  401, a wrong token is 401 without consuming the correct one, and comparison
  is constant-time. Restarting the server generates a fresh token and
  implicitly invalidates the old one.
- [Confirmed by experiment] An accepted message is written to a durable queue
  (fsync) before the reply, so server death after acceptance does not lose
  it, and a duplicate id does not duplicate it. (Evidence and output in
  ADR-0003.)
- Explicit limits: this is a simulation of a one-time join invite, not an
  identity design, message signing, or a persistent session; those are in
  Task 1B (trust root), 2 (envelope and invites), and 4 (persistent client
  connection and reconnection).

## Exactly what awaited the second account — the explicit stopping point

No connection between two accounts had been tried, and the opposite was never
claimed. When the second account was delivered, these steps were to be
executed and their results recorded here:

1. **The stable inbound address:** run the trial maestro service on the
   maestro account and identify an address the second account actually
   reaches (what surface? a public address? a tunnel? a private network?) —
   and document who owns the address and whether it is officially supported
   or a fragile workaround.
2. **TLS:** an encrypted connection with a certificate the client verifies
   without disabling verification; document the certificate's source and
   renewal, or record its absence as a gate failure.
3. **Cross-account authentication:** a one-time, short-lived invite from the
   maestro, the client joining with it, refusal of its reuse, and refusal of
   a message from outside the team with the refusal logged.
4. **Two-way message exchange:** client→maestro and maestro→client over the
   same connection, with round-trip time measured.
5. **Address stability and maestro restart:** restart the maestro service
   (then, if safely possible, observe the effect of a runtime restart) and
   verify: the same address works, the client reconnects alone, and messages
   sent during the absence are delivered after return with no duplication and
   no loss.
6. **The ruling:** success in steps 1–5 = closing the transport half of the
   gate; failure of any of them — especially the absence of a secure stable
   inbound address — = stop and revisit the hosting decision with the owner
   before any other build.

Until those steps were done, the only correct transport description was:
"proven locally on loopback with a one-time token; between accounts,
unproven".

## The Cloudflare Tunnel attempt from the maestro side (2026-12-12, on owner order)

The owner chose Cloudflare Tunnel as the transport-half candidate, preserving
the host-at-the-maestro decision. What actually happened through the
Cloudflare connector:

- [Confirmed] A tunnel named `muse-maestro-bridge` was created in the owner's
  account, with ingress routing `bridge.art-x-media.com` to
  `http://127.0.0.1:8791` (the local prototype server), and a proxied CNAME
  DNS record named `bridge` on the `art-x-media.com` domain (no existing
  record was touched; the domain held only the root and www). Tunnel
  credentials stayed outside git at mode 600.
- [Confirmed by experiment] The external address answers from Cloudflare with
  530 (no connector connected) and a valid TLS certificate for the address
  itself — that is, the "stable address + certificate" half is ready on the
  Cloudflare side.
- [Confirmed by experiment] **The `cloudflared` connector cannot egress from
  this Muse account environment**: edge discovery needs SRV records for
  `_v2-origintunneld._tcp.argotunnel.com`, and the environment's internal DNS
  answers with an error (server misbehaving / REFUSED) even though the
  records exist externally (verified via DNS-over-HTTPS: region1/region2 on
  port 7844); bypassing the resolver with `--dns-resolver-addrs 1.1.1.1:53`
  did not change the result, and connecting to port 7844 through the
  environment's egress gateway (HTTP proxy) timed out. Egress from this
  environment is constrained to an HTTP gateway, and a direct tunnel
  connection (QUIC/TCP 7844) is outside it.
- Result: the tunnel candidate is **blocked by the runtime environment, not
  by its design**. The owner's options: (a) run the connector and service on
  a machine the owner holds outside the Muse environment (a VPS or Mac mini)
  — which in fact moves hosting off the maestro account; (b) a Cloudflare
  Worker mailbox in the owner's account (an owner-owned relay working over
  the HTTPS the environment permits) — which partially amends the "no
  external broker" decision; (c) wait for / request an inbound surface or
  wider egress from Muse. Until the owner decided, the tunnel and address
  remained with no connector (530), and closing the transport half was never
  claimed.

## Cloudflare Worker mailbox in the owner's account (2026-12-12, owner decision)

After the tunnel was blocked, the owner chose a Worker mailbox in the owner's
account as the transport-half candidate. This partially amends the "no
external broker" decision: the relay is owner-owned (the owner's account,
domain, and data), the maestro remains the decision-maker and registry, and
the mailbox is transport and a durable queue only — no intelligence and no
decision in it.

What was proven live from the maestro side over HTTPS (detail and evidence in
`prototype/mailbox/NOTES.md`):

- [Confirmed by experiment] A stable address
  `https://muse-bridge-mailbox.noiemany.workers.dev` with a valid TLS
  certificate, working through the HTTPS egress the Muse environment permits,
  with no new DNS and no touching of any existing service.
- [Confirmed by experiment] A one-time invite seeded hash-only in D1 and
  consumed atomically; its reuse is 401. No admin endpoint and no admin
  secret in the Worker. Member tokens are stored hash-only.
- [Confirmed by experiment] Idempotent sending by message id (an identical
  duplicate returns `duplicate`, a content conflict is 409), pulling
  unacknowledged mail only, idempotent acknowledgement, and a message sent
  during the recipient's absence delivered at join with no loss and no
  duplication. The unauthenticated get 401, logged in `auth_log` with no
  tokens.
- D1, not KV, for the queue: atomic consumption, idempotent insert, and
  ordered pulling need guarantees KV's eventual consistency does not give.

What was not yet proven then: the second account's client connecting to the
mailbox from its environment, waking its agent when a message arrived, and
round-trip time between two accounts. The double gate stayed open until that;
no Task 1B before closing it live. The tunnel and the
`bridge.art-x-media.com` address remained with no connector (530) as a
documented artifact of a blocked attempt, and nothing depended on them.

## Live closure (2026-12-12, between two accounts)

- [Confirmed by experiment] member-b joined live with a one-time invite
  (23:19:17 Cairo, 200), invite reuse was refused 401, and the token is stored
  there outside any repository with restricted permissions.
- [Confirmed by experiment] Two-way exchange with acknowledgement, no
  duplication, and unauthenticated refusal from both sides: member-b's join
  message was pulled and acknowledged by the maestro, `gate-memory-1` was
  pulled and acknowledged by member-b and answered with a structured reply
  that arrived and was acknowledged, resending with the same id and content
  returns `duplicate` with no second copy, and a request with no token or a
  wrong token is 401.
- [Confirmed by experiment] The wake-measurement messages `gate-wake-1/2`
  arrived, were handled, answered, and acknowledged (times in ADR-0003).
- The repository was temporarily public by owner decision so the second
  account could read it (GitHub was not signed in there), then made private
  again. No secrets were in the repository; what was temporarily exposed was
  the design, plan, and spec.

Ruling: **the transport half is closed** on the owner-owned mailbox candidate.
The `bridge.art-x-media.com` tunnel remains a blocked artifact with no
connector and nothing depends on it. Known limits carried to later tasks: the
message body is plaintext in D1 until the identity/signing design (Task
1B/2), and rate-limiting plus `claimed_member` constraint in hardening.
