# Deploying the self-hosted relay (ADR-0014)

Operator guide for moving WakilMesh transport from the Cloudflare
Worker mailbox to the owner's server (Contabo). **Nothing here is
automatic**: each step is run by the owner/operator, and live
members keep working on the Worker until their mailbox URL is
switched. Tokens do not change — the D1 tables import as-is.

## 1. Install the binary and unit

There is **no release binary for `cmd/relay` yet** — build it
from source at the commit being deployed and record that commit.
Do not take a relay binary from a release that does not list it
in its `SHA256SUMS`.

```sh
# Build from source (Go 1.26, matching go.mod):
go build -o wakilmesh-relay ./cmd/relay
sudo install -m 0755 wakilmesh-relay /usr/local/bin/wakilmesh-relay

sudo useradd --system --home /var/lib/wakilmesh-relay \
  --shell /usr/sbin/nologin wakilmesh-relay
# The state directory exists BEFORE the import below, owned by
# the service user and closed to everyone else. (The systemd
# unit's StateDirectory would also create it 0700, but the
# migration import runs before the first service start.)
sudo install -d -m 0700 -o wakilmesh-relay -g wakilmesh-relay \
  /var/lib/wakilmesh-relay
sudo install -m 0644 deploy/wakilmesh-relay.service \
  /etc/systemd/system/wakilmesh-relay.service
sudo systemctl daemon-reload
```

## 2. Migrate the queue data (members/invites/messages/auth_log)

Record the D1 counts first — the import is verified against
them, not eyeballed:

```sql
SELECT 'members', COUNT(*) FROM members
UNION ALL SELECT 'invites', COUNT(*) FROM invites
UNION ALL SELECT 'messages', COUNT(*) FROM messages
UNION ALL SELECT 'messages_unacked', COUNT(*) FROM messages WHERE acked_at IS NULL
UNION ALL SELECT 'auth_log', COUNT(*) FROM auth_log;
```

Export the four tables from D1 (Cloudflare dashboard → D1 →
export, or `wrangler d1 export --remote --no-schema` for a
data-only dump). **Protect the export file**: it contains token
hashes, invite hashes, sealed envelopes, and metadata. Keep it
`0600`, on the server only, never in git/chat/cloud drives, and
delete it as soon as the import is verified.

```sh
umask 077
# ... produce d1-export.sql (data-only: INSERTs, no CREATE TABLE) ...
chmod 600 d1-export.sql
ls -l d1-export.sql   # must be -rw------- before going further
```

Import into a **fresh** database file. The relay creates the
schema first (start it once, wait for `healthz`, stop it), then
the data-only dump loads with `.bail on` so the first error
stops the import instead of half-loading the queue. Because the
dump carries no `CREATE TABLE`, there is no "table already
exists" failure mode; if your export does include schema,
re-export with `--no-schema` rather than importing it over the
relay-created schema.

```sh
# Port must be free before starting the schema-creating instance:
if ss -ltn | grep -qE ':8787[[:space:]]'; then
  echo "STOP: port 8787 is already in use"; ss -ltnp | grep -E ':8787[[:space:]]'
else echo "port 8787 free"; fi
sudo -u wakilmesh-relay /usr/local/bin/wakilmesh-relay serve \
  -db /var/lib/wakilmesh-relay/relay.db -addr 127.0.0.1:8787 &
# Wait for healthz (schema now exists), then stop the background
# instance explicitly — do not import while it is still running:
until curl -sf http://127.0.0.1:8787/healthz >/dev/null; do sleep 1; done
kill %1
wait %1 2>/dev/null || true
# Verify the port is actually free before importing; if something
# still listens (e.g. the child survived sudo), stop, kill that
# pid (shown below), and re-check — never import under a live relay:
if ss -ltn | grep -qE ':8787[[:space:]]'; then
  echo "STOP: port 8787 still in use, do not import yet"; ss -ltnp | grep -E ':8787[[:space:]]'
else echo "port 8787 free, safe to import"; fi
# The 0600 export is handed to the service user inside its 0700
# state directory so sqlite3 (running as that user) can read it
# without widening permissions:
sudo install -m 0600 -o wakilmesh-relay -g wakilmesh-relay \
  d1-export.sql /var/lib/wakilmesh-relay/import.sql
sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
  ".bail on" ".read /var/lib/wakilmesh-relay/import.sql"
echo "import exit: $?"   # must be 0; anything else = stop, fix, redo from a fresh file
sudo shred -u /var/lib/wakilmesh-relay/import.sql 2>/dev/null || \
  sudo rm -f /var/lib/wakilmesh-relay/import.sql
```

Verify the counts in the relay database match the D1 counts
recorded above (same SQL), including `messages_unacked`. The
relay forces `relay.db`, `relay.db-wal`, and `relay.db-shm` to
`0600` in code; confirm with `ls -l /var/lib/wakilmesh-relay/`
anyway. Only after counts match, delete the export:

```sh
shred -u d1-export.sql 2>/dev/null || rm -f d1-export.sql
```

Do the export during a quiet window. Mail sent to the Worker
after the export stays there until step 4's mandatory
reconciliation — it is not lost, but the migration is not
complete until that step passes. Never run both relays as live
primaries for the same member, and do not join/revoke/rename
anyone on the Worker between export and switch (token changes
would not be in the import; if one happens, repeat this step).

## 3. TLS proxy + start

```sh
sudo cp deploy/nginx-relay.conf.example \
  /etc/nginx/sites-available/wakilmesh-relay   # edit domain + certs
sudo ln -s ../sites-available/wakilmesh-relay /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
# Port must be free before the service starts (a leftover
# schema-creating instance or anything else on 8787 would make
# the unit fail or, worse, answer in its place):
if ss -ltn | grep -qE ':8787[[:space:]]'; then
  echo "STOP: port 8787 is already in use"; ss -ltnp | grep -E ':8787[[:space:]]'
else echo "port 8787 free"; fi
sudo systemctl enable --now wakilmesh-relay
curl -s https://relay.example.com/healthz   # {"ok":true,...} (503 if the DB is down)
```

The example vhost carries `limit_req`/`limit_conn` zones
(join/auth/send floods and connection pinning are bounded at the
proxy as well as in the relay) and the WebSocket `Connection`
map. The `map` and `limit_*_zone` directives live at `http`
level: the example file is included from `sites-enabled`, which
nginx includes inside `http`, so they work as shipped — if your
nginx layout includes the file inside a `server` block instead,
move those directives to `nginx.conf`'s `http` block.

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

### Mandatory: reconcile unacked D1 mail after the switch

Mail that landed on the Worker between the step-2 export and
the last member switching is still only in D1. This step is
**not optional** and the migration is not complete without it:

1. In D1, count what is still unacked there, and the table total
   (the total is what the export's id count is checked against):
   `SELECT COUNT(*) FROM messages WHERE acked_at IS NULL;`
   `SELECT COUNT(*) FROM messages;`
2. Export **all** `messages` rows, data-only — do not hand-pick
   the unacked ones. With wrangler, export `messages` with
   `--no-schema`, or dump the table from the dashboard. Set
   `umask 077` in the shell **before** creating the export file
   and protect it (`0600`, delete after use) exactly as in
   step 2. Importing every row is safe and simpler than
   filtering: `messages.id` is the primary key, so
   `INSERT OR IGNORE` skips every row the relay already has
   (its acked state there wins — nothing acked is resurrected),
   stragglers land exactly once, and any acked row the relay
   lacked imports as acked, so it is never delivered (the inbox
   only serves `acked_at IS NULL`) and retention purges it.
   Hand-filtering unacked rows only adds a way to drop one.
3. Rewrite the inserts to `INSERT OR IGNORE` (anchored to line
   starts, so message bodies are untouched; the pattern accepts
   both `INSERT INTO messages` and the quoted
   `INSERT INTO "messages"` form D1/wrangler may emit), count
   the ids, and import with `.bail on`:

   ```sh
   umask 077
   # ... produce d1-messages.sql (data-only, ALL messages rows) ...
   chmod 600 d1-messages.sql
   sed -E 's/^INSERT INTO ("messages"|messages)([^A-Za-z0-9_]|$)/INSERT OR IGNORE INTO messages\2/' \
     d1-messages.sql > d1-messages-ignore.sql
   chmod 600 d1-messages-ignore.sql
   # Count ids BEFORE anything is shredded: the first count must
   # equal the D1 messages total from step 1, and the second must
   # equal the first — a mismatch means the export is incomplete
   # or sed missed an insert form; stop and inspect, do not import:
   grep -cE '^INSERT INTO ("messages"|messages)([^A-Za-z0-9_]|$)' d1-messages.sql
   grep -c '^INSERT OR IGNORE INTO messages' d1-messages-ignore.sql
   sudo install -m 0600 -o wakilmesh-relay -g wakilmesh-relay \
     d1-messages-ignore.sql /var/lib/wakilmesh-relay/import.sql
   sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
     ".bail on" ".read /var/lib/wakilmesh-relay/import.sql"
   echo "import exit: $?"   # must be 0; anything else = stop, do NOT shred, fix and redo
   ```

4. Recount unacked in the relay and confirm every D1-unacked id
   is present there; watch each recipient pull and ack. Repeat
   the D1 check once more after a quiet period (a member that
   was still pointing at the Worker may have sent late) — the
   migration closes only when D1 shows no unacked mail that the
   relay lacks.
5. Only after the import exit code was 0, the id counts matched,
   and step 4 verified, delete the export files:
   `sudo shred -u /var/lib/wakilmesh-relay/import.sql` (or
   `sudo rm -f` it) and `shred -u d1-messages.sql
   d1-messages-ignore.sql` (or `rm -f` them).

New joins after migration: `relay seed-invite -member <name>`
prints the one-time invite for that member's install prompt
(only its hash is stored; seeding replaces any earlier unused
invite for that member). Rename: `relay rename -from <old>
-to <new>` replaces the D1 SQL step in ADR-0011. Revoke also
deletes the member's unused invites and closes live push
sockets at the next ping revalidation.

## 5. Backup

The database is the queue. Back it up with SQLite's online
backup (safe under WAL) on a schedule, e.g. daily:

```sh
sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
  ".backup /var/backups/wakilmesh-relay-$(date +%F).db"
sudo chmod 600 /var/backups/wakilmesh-relay-$(date +%F).db
```

Keep backups private (they hold sealed envelopes + metadata +
token hashes) and test a restore before trusting them.

## Rollback

Rollback is the mirror of the migration, including the same
mandatory unacked reconciliation — pointing members back
without it strands mail that only exists on the relay:

1. Export **all** the relay's `messages` rows, protected `0600`
   as above — same reasoning as step 4: `INSERT OR IGNORE` on
   the `id` primary key skips rows D1 already has (D1's acked
   state wins), acked rows D1 lacked import as acked and are
   never delivered, and no unacked row can be dropped by
   hand-filtering. Set `umask 077` **before** the redirect
   creates the export file, count the ids before anything is
   deleted, and rewrite with the same quoted/unquoted pattern:

   ```sh
   umask 077
   # Record the relay total and unacked count first (same SQL as
   # step 4.1, against relay.db) — the id count is checked
   # against the total.
   sudo -u wakilmesh-relay sqlite3 /var/lib/wakilmesh-relay/relay.db \
     ".mode insert messages" \
     "SELECT * FROM messages;" \
     > relay-messages.sql
   chmod 600 relay-messages.sql
   sed -E 's/^INSERT INTO ("messages"|messages)([^A-Za-z0-9_]|$)/INSERT OR IGNORE INTO messages\2/' \
     relay-messages.sql > relay-messages-ignore.sql
   chmod 600 relay-messages-ignore.sql
   # Count ids BEFORE anything is shredded: first count = relay
   # messages total, second = first; any mismatch = stop:
   grep -cE '^INSERT INTO ("messages"|messages)([^A-Za-z0-9_]|$)' relay-messages.sql
   grep -c '^INSERT OR IGNORE INTO messages' relay-messages-ignore.sql
   ```

2. Import them into D1 and check the exit code before deleting
   anything:

   ```sh
   wrangler d1 execute --remote --file=relay-messages-ignore.sql
   echo "import exit: $?"   # must be 0; anything else = stop, do NOT shred, fix and redo
   ```

   (Or import via the dashboard.) `INSERT OR IGNORE` keeps it
   idempotent against rows D1 already has. Verify the D1
   unacked count now covers every relay-unacked id, and only
   then delete the export files (`shred -u relay-messages.sql
   relay-messages-ignore.sql`, or `rm -f` them).
3. Point members' mailbox URL back at the Worker URL and
   restart. Tokens still match (same hashes both sides, unless
   a member re-joined on the relay, which rotates only that
   member's token — re-seed an invite in D1 for that member;
   likewise a rename done on the relay must be mirrored in D1
   with `mailbox/rename-member.sql`).
4. Repeat the relay unacked check after the switch-back quiet
   period, exactly as step 4: the rollback closes only when the
   relay holds no unacked mail that D1 lacks.

The Worker and D1 are otherwise untouched by this deployment,
so rollback needs no other Cloudflare change. Keep the relay
database file (0600, backed up) until the rollback is verified
complete; deleting it early deletes the only copy of any
unreconciled mail.
