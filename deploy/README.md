# Deploying the self-hosted relay (ADR-0014)

Operator guide for moving WakilMesh transport from the Cloudflare
Worker mailbox to the owner's server (Contabo). **Nothing here is
automatic**: each step is run by the owner/operator, and live
members keep working on the Worker until their mailbox URL is
switched. Tokens do not change — the D1 tables import as-is.

## 1. Install the binary and unit

```sh
# Build (or take the release binary + SHA256SUMS):
go build -o wakilmesh-relay ./cmd/relay
sudo install -m 0755 wakilmesh-relay /usr/local/bin/wakilmesh-relay

sudo useradd --system --home /var/lib/wakilmesh-relay \
  --shell /usr/sbin/nologin wakilmesh-relay
sudo install -m 0644 deploy/wakilmesh-relay.service \
  /etc/systemd/system/wakilmesh-relay.service
sudo systemctl daemon-reload
```

## 2. Migrate the queue data (members/invites/messages/auth_log)

Export the four tables from D1 (Cloudflare dashboard → D1 →
export, or `wrangler d1 export`), then import into the relay
database. The schema is identical, so the dump's `CREATE TABLE`
statements can be skipped or kept (`IF NOT EXISTS` semantics:
import into a fresh file and let the dump create the tables, or
start the relay once to create the schema and import only the
`INSERT`s).

```sh
sudo -u wakilmesh-relay /usr/local/bin/wakilmesh-relay serve \
  -db /var/lib/wakilmesh-relay/relay.db -addr 127.0.0.1:8787 &
# wait for healthz, stop it (Ctrl-C / SIGTERM), then:
sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
  < d1-export.sql
sudo chmod 600 /var/lib/wakilmesh-relay/relay.db*
```

Verify counts match D1 (`SELECT COUNT(*) FROM members;` etc.)
before going further. Do the export during a quiet window and
expect mail sent to the Worker after the export to stay there:
senders queue durably and re-offer, and the final switch (step 4)
is per member, so a straggler message is recovered by pointing
that member back briefly or by re-exporting `messages` rows with
`acked_at IS NULL`. Never run both relays as live primaries for
the same member.

## 3. TLS proxy + start

```sh
sudo cp deploy/nginx-relay.conf.example \
  /etc/nginx/sites-available/wakilmesh-relay   # edit domain + certs
sudo ln -s ../sites-available/wakilmesh-relay /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
sudo systemctl enable --now wakilmesh-relay
curl -s https://relay.example.com/healthz   # {"ok":true,...}
```

The unit passes `-trust-proxy-headers`; that is only safe because
the nginx example overwrites `X-Real-IP`. If the proxy changes,
keep that property or drop the flag.

Smoke test with a throwaway member (not a live one):

```sh
sudo -u wakilmesh-relay /usr/local/bin/wakilmesh-relay seed-invite \
  -db /var/lib/wakilmesh-relay/relay.db -member smoke-test
# join/send/inbox/ack with any HTTP client, then:
sudo -u wakilmesh-relay /usr/local/bin/wakilmesh-relay revoke \
  -db /var/lib/wakilmesh-relay/relay.db -member smoke-test
```

## 4. Switch members (one at a time, maestro first)

Each member only changes its mailbox URL; the token file is
untouched:

- Maestro: restart `maestro serve` with
  `--mailbox-url https://relay.example.com` (or
  `MAESTRO_MAILBOX_URL`).
- Member client: `client config` / init value for the mailbox
  URL per `docs/install-client.md`, then restart `client serve`.

After the switch the member connects to `/ws` and stops fast
polling automatically (1-minute fallback). A member still on the
old URL keeps polling the Worker; mail between a switched and an
unswitched member does **not** cross relays, so switch the whole
team in one window, maestro first, then verify announce +
heartbeat + one real message each way per member.

New joins after migration: `relay seed-invite -member <name>`
prints the one-time invite for that member's install prompt
(only its hash is stored). Rename: `relay rename -from <old>
-to <new>` replaces the D1 SQL step in ADR-0011.

## 5. Backup

The database is the queue. Back it up with SQLite's online
backup (safe under WAL) on a schedule, e.g. daily:

```sh
sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
  ".backup /var/backups/wakilmesh-relay-$(date +%F).db"
```

Keep backups private (they hold sealed envelopes + metadata +
token hashes) and test a restore before trusting them.

## Rollback

Point members' mailbox URL back at the Worker URL and restart.
Tokens still match (same hashes both sides, unless a member
re-joined on the relay, which rotates only that member's token —
re-seed an invite in D1 for that member). Mail queued only on
the relay stays there until members point back or it is exported
and imported into D1 the same way as step 2. The Worker and D1
are untouched by this deployment, so rollback needs no Cloudflare
change.
