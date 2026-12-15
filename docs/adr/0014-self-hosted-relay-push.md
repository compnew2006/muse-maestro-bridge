# ADR-0014 — Self-hosted relay with WebSocket push (Contabo)

Date: 2026-12-15. Status: implemented in this change; **not
deployed**. Live members still use the Cloudflare Worker mailbox
until the owner/operator runs the migration in `deploy/README.md`.
Nothing in this change touches a live member or sends an invite.

Owner decision (2026-12-15): move the transport relay off
Cloudflare (whose shared free D1 quota took every app on the
account down on 2026-12-14) onto the owner's Contabo server, and
replace 5-second polling with instant push.

## Decision

### Same contract, new home

`cmd/relay` + `internal/relay` reimplement the Worker mailbox
(`mailbox/worker.js`) with the identical HTTP contract, so the
existing client and maestro work against it with **unchanged
tokens**:

- `GET /healthz` — same body (`{"ok":true,"service":"muse-bridge-mailbox"}`),
  but only when the queue database answers (a real table); a dead
  database is `503 {"ok":false,"error":"db_unavailable"}`.
- `POST /join` — one-time invite, hash only, atomic consumption;
  issued token stored hash-only.
- `POST /send` — idempotent by message ID, 65536-byte body cap,
  `409 id_conflict` on a different body under the same ID,
  `duplicate:true` on an exact re-offer.
- `GET /inbox` — unacked, oldest first, page of 100, delivered
  marking.
- `POST /ack` — idempotent; another member's mail is `404`.
- Member names are `protocol.ValidMemberName`; Bearer tokens are
  SHA-256-hash-only in SQLite; auth errors never echo a token.
- Rate limits mirror the Worker and are enforced from database
  state: 10 failed joins/member/10min (valid invite not consumed
  while limited), 30 failed joins/IP-hash/10min (rotating claimed
  names does not dodge the join limit), 30 failed auths/IP-hash/
  10min, 300 sends/sender/min. Check-and-record is atomic under
  concurrency for join, auth, and send. The nginx example adds
  `limit_req`/`limit_conn` bounds at the proxy.
- The database file and its WAL/SHM sidecars are forced to
  `0600` in code (on open and on authenticated traffic), not
  left to umask or deploy discipline. Seeding an invite deletes
  the member's earlier unused invites; revoking deletes unused
  invites too, so neither a stale invite nor a pre-revoke invite
  can join.
- Retention mirrors ADR-0013: acked bodies deleted after
  `ACKED_MESSAGE_RETENTION_DAYS` (default 7, clamped 1..90), auth
  log and dead invites after 90 days, unacked mail never
  age-deleted. Cleanup runs at startup, daily, and hourly
  opportunistically on authenticated traffic.

The schema is byte-compatible with `mailbox/schema.sql` (same
tables/columns/indexes), so migrating is a D1 export → SQLite
import of `members`/`invites`/`messages`/`auth_log`; token hashes
carry over, so **no member re-joins and no token changes**. The
queue is SQLite in WAL mode with `synchronous=FULL`: kill and
restart on the same database redelivers unacked mail, never
redelivers acked mail, and duplicate sends stay safe (proven by
`TestRestartDurability`).

Operator subcommands replace hand-seeding D1:
`relay seed-invite` (prints the one-time secret once, stores the
hash), `relay revoke`, `relay rename` (the ADR-0011 relay half,
replacing `mailbox/rename-member.sql`; token untouched).

### Push instead of polling

`GET /ws` (Bearer-authenticated WebSocket, `coder/websocket`)
pushes a small JSON wake-up frame the moment mail lands for a
connected recipient: `{"type":"mail","id":…,"sender":…}`, plus a
`pending` count hint on connect and `hello` on greeting. The
frame is a hint only — the client still pulls `/inbox` and acks
through the durable path, so a dropped or duplicated frame loses
nothing and envelope dedup absorbs repeats. Server pings every
30s; a dead peer is dropped. Every ping (and every mail hint)
first revalidates member + token hash against the database, so a
revoke, rename, or token rotation closes a live socket within
one ping interval. Live connections are capped per member (4)
and in total (128); excess upgrades are `429` before the
handshake. Inbox delivered-marking is one `UPDATE … WHERE
delivered_at IS NULL AND id IN (…)` per page.

`internal/mailbox.Client.Watch` subscribes with reconnect backoff
(1s doubling to 60s, jittered) and reports connectivity (true
only after the relay hello). The backoff resets only after a
stable connection (hello + 30s), so an accept-then-drop relay
keeps it growing. The first connection emits no reconnect
wake-up (startup already announced and pulled — no duplicate
re-announce), and reconnect wake-ups are debounced to one per
30s; pending-mail hints are never debounced. The client `Serve`
loop and the maestro `Run` loop wake on push (mail or reconnect
→ pull + re-announce for catch-up) instead of polling every
5 seconds:

- Push connected → inbox poll only as a rare safety net
  (`mailbox.PushFallbackInterval`, 1 minute; never slower than
  the heartbeat cadence on the client).
- Push not connected (legacy Worker relay answering 404 on
  `/ws`, relay down, bad token) → the configured poll interval
  applies, exactly as before. Migration never strands a member,
  and rollback to the Worker needs no client change beyond the
  URL.

### Deployment shape

The relay binds loopback only and sits behind the existing TLS
reverse proxy (nginx example in `deploy/`): the proxy terminates
TLS, overwrites `X-Real-IP` (the relay reads it only with
`-trust-proxy-headers`), and upgrades `/ws`. systemd unit runs it
as a dedicated user with resource limits and sandboxing
(`deploy/wakilmesh-relay.service`). No secrets in the repo, the
unit, or the proxy config; the database file is the only state.

## Consequences

- The Cloudflare account's D1 quota no longer gates WakilMesh
  transport; the relay's cost is one small process and a SQLite
  file on a server the owner already runs.
- Mail latency drops from up-to-5s polling to immediate push;
  idle members make ~1 request/minute instead of 12.
- The owner now operates the relay host: backups of the SQLite
  file, TLS renewal, and process supervision are theirs (deploy
  guide covers backup + rollback). A relay outage still loses
  nothing — senders queue durably and retry, receivers re-pull on
  reconnect.
- The Worker + D1 stay as the rollback path until the owner
  retires them; both speak the same contract and the same tokens
  after the table import.
- Skill version moves to `wakilmesh/1.19.0` (push behaviour +
  relay home); the sensitive floor (1.10.0) and the
  evidence-delete floor (1.18.0) are unchanged.
