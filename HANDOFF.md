# HANDOFF — WakilMesh execution record

## Current status (English summary, 2026-12-18)

- **Separate team relay deployed (2026-12-18, owner order
  05:30 Cairo):** a second, fully separate relay for a new
  independent team runs on Contabo at
  `https://wakilmesh2.alarkanlibrary.com` (DNS-only A record,
  Let's Encrypt certificate expiring 2027-03-18, nginx vhost
  backed up before the change and `nginx -t` verified before
  reload). Isolation: its own system user
  `wakilmesh-relay2`, systemd unit `wakilmesh-relay2`, state
  `/var/lib/wakilmesh-relay2/relay.db` (0700/0600), loopback
  port 127.0.0.1:8788, binary built from main `78a9fd3` at
  `/opt/wakilmesh-team2/wakilmesh-relay`. The current team's
  relay (`wakilmesh.alarkanlibrary.com`, port 8787), Odoo, and
  mail were not touched and stayed healthy throughout. Proof:
  `healthz` ok on both relays, and a throwaway `smoke-test`
  mailbox join returned 200 with a token issued, then was
  revoked. A one-time mailbox invite for the new team's
  `maestro` (72h TTL, hash only in the new relay database) was
  seeded and delivered inside the filled maestro install
  prompt kept outside the repo at mode 0600; no invite value
  is recorded here. The new team is not linked to the current
  maestro in any way.

- **v1.24.0 released and broadcast (2026-12-15):** release
  published from main `897af4e` with maestro/client linux/amd64,
  SHA256SUMS, and the signed `wakilmesh-1.24.0-manifest.json`
  (SKILL.md + client-linux-amd64) as release assets. Maestro
  binary first deployed from the release (checksum verified,
  previous kept), then rebuilt from main after the two fetch
  fixes below and redeployed; serve restarted on the Contabo
  relay each time. The first
  broadcast attempts exposed two fetch defects, both fixed,
  independently reviewed, and merged before the successful
  broadcast: PR #62 (manifest fetch now uses the configured
  egress proxy, path chosen per request so NO_PROXY redirects
  keep the public-address dial guard) and PR #63 (redirect hops
  may carry GitHub's signed download query; public-https and
  credential checks unchanged). Broadcast with `--manifest-url`
  succeeded 13:52 Cairo: update tasks assigned to instinct781
  (announcing 1.23.0) and member-b (announcing 1.19.0),
  deadline 15:52 Cairo, owner escalation only past it;
  instinct781 announced wakilmesh/1.24.0 by 13:56 Cairo
  (done=true, result awaiting review), member-b still assigned
  within his deadline at that check. The
  Saudi-number Instinct account received the v1.24.0 update on
  Telegram as strict external reviewer (topic #23, message
  70423, read-only, no invite/keys/install request) and replied
  13:48 Cairo (70424-70428): the manifest note from topic #22
  is closed in file/code scope; still open there are the
  broadcast filter not requiring member confirmation, no public
  CI on tags, and a documented multi-member live trial on
  v1.24.0 including overdue-alert lifecycle.

- **Signed-manifest gate (2026-12-15, skill `wakilmesh/1.24.0`):**
  v1.23.0 was published with binaries and SHA256SUMS only — the
  signed manifest step existed in the release checklist but
  nothing enforced it, and instinct781 rightly declined the
  unsigned update. The 1.23.0 manifest was then signed with
  `maestro update-sign` (SKILL.md + client-linux-amd64) and
  published as the `wakilmesh-1.23.0-manifest.json` release
  asset, and members were told over the bridge to verify with
  `client update-verify` and install. From 1.24.0,
  `maestro update-broadcast` requires `--manifest-url`, fetches
  the published manifest before any task goes out, and refuses
  unless it names the broadcast version, carries the broadcast
  fingerprint, is unexpired and signed, and covers SKILL.md and
  client-linux-amd64; the brief names the manifest address.
- **v1.23.0 deployed live (2026-12-15 ~13:06 Cairo):** maestro
  binary downloaded from the official v1.23.0 release, SHA-256
  verified against SHA256SUMS, previous binary kept as
  `bin/maestro.prev-1.22.0-20261215`, serve restarted on the
  Contabo relay (healthz ok; serve briefly stopped by a system
  restart at 13:08 Cairo and was restarted immediately).
  `maestro update-broadcast` sent the 1.23.0 update task to both
  present members (instinct781 announcing 1.22.0, member-b
  announcing 1.19.0) with deadline 15:06 Cairo; escalation to the
  owner only past that deadline. instinct781 announced
  wakilmesh/1.23.0 at 13:24 Cairo (done=true, result awaiting
  review); member-b had not accepted yet at that check. The
  Saudi-number Instinct
  account received the v1.22.0/v1.23.0 update on Telegram as
  strict external reviewer (topic #22, message 70408, read-only,
  no invite/keys/install request) and replied 13:09 Cairo
  (70409-70414): design assessment raised, end-to-end proof still
  missing; notes include update-broadcast filter not requiring
  member confirmation (release_update.go:308), no public CI on
  the tags, unsigned SHA256SUMS / no signed manifest in release
  assets, and a documented multi-member live trial still needed
  for team board, update flow, and overdue alert lifecycle.
- **Release update broadcast (2026-12-15, owner order 12:36 Cairo,
  ADR-0017, skill `wakilmesh/1.23.0`):** with every new release the
  maestro tells the team to update on its own initiative — the
  owner is not the relay for version news. Fixed order: maestro
  deploys its own binary first (`maestro update-broadcast` refuses
  a version the running maestro does not carry), then sends one
  update task over the bridge to every present member announcing
  an older skill, carrying the official source, the update-key
  fingerprint, and the relay address; members not present are
  reported `skipped_not_present` and get the task when the maestro
  re-runs the command on their return (deterministic task ids
  `wakilmesh-update-<member>-<x>-<y>-<z>`, safe retry, original
  deadline kept). Follow-up is by announcement
  (`maestro update-status`): done means the member announces the
  new skill, not that review accepted the result. Escalation to
  the owner happens only when a member does not accept by the
  deadline (default 2h from broadcast): the serve alert check
  raises `release_update_overdue`, cleared by acceptance or the
  new announcement. The routine update inside those bounds is
  covered by the owner's standing order (normal sensitivity);
  a different source, fingerprint mismatch, unsigned/expired
  manifest, new permission/role/secret, rollback, or key change
  stops and returns to the owner. No schema change. Rollout of
  1.23.0 itself follows the same rule once merged and released:
  maestro binary first, then `update-broadcast` to instinct781
  and member-b, owner nudged only past the deadline. member-b's
  pending earlier update/migration tasks are NOT blindly
  superseded: where they carry steps beyond the version bump
  (relay URL switch, wake-hook check), the maestro either keeps
  them until done or confirms the 1.23.0 brief covers the step —
  the brief now names the relay to use and tells a member on a
  different mailbox URL to switch to it as part of the update.
- **Team board (2026-12-15, owner order 12:24 Cairo):** every
  confirmed member sees the team — names, roles, presence, and each
  member's current task (title, state, start time) — over the
  bridge. New closed-set types `team.board_request` (member →
  maestro, empty payload) and `team.board` (maestro → asking member
  only, sealed), strict shapes in `internal/teamboard`, direction
  enforced at both ends, generic send carries neither. Sensitive
  tasks show as a plain marker (state + start, no title, no task
  id); results, evidence, briefs, classification reasons, sensitive
  actions, fingerprints, and keys have no field to travel in.
  Unconfirmed members get a clear refusal note (audited), revoked
  requests are not accepted, pending/revoked members never appear
  as rows. Duplicate request re-offers the original answer, no
  second copy. Surfaces: `client team` / `client team --show`,
  `maestro team`, MCP `team_status` at a member requests a fresh
  board and shows the newest received (maestro scope carries the
  same rows beside the full record). No push on change — that would
  wake everyone for every state move; the board is fresh at each
  request and stamped `generated_at` (ADR-0016). Skill
  `wakilmesh/1.22.0` (section 18). Independent review 2026-12-15
  returned REPAIR (silent truncation/false size claim, maestro
  always absent, silent board failure + space-id poison, unscoped
  answer dedup, seated reviewers looking free, pinned peers
  dropped in MCP, no coalescing, ADR range typo); all eight
  repaired on the same branch with tests: caps sized to the
  sealed envelope with a hard byte budget and omitted-row counts,
  maestro row present, withheld-marker degrade + visible failure
  note/audit, requester-scoped answer keys, `reviewing` seat
  rows, pinned peers merged in MCP with an honest conditional
  note, 30s coalescing both ends. Independent re-review ACCEPT
  (merge-ready) 2026-12-15 12:43 Cairo; merged PR #56 12:45 Cairo
  (merge commit `20c7083`, full test suite green), released
  v1.22.0 12:46 Cairo (maestro+client linux/amd64, SHA256SUMS,
  download-verified), maestro binary deployed live 12:46 Cairo
  (previous kept as `bin/maestro.prev-1.21.1-20261215`, serve
  restarted, relay healthz ok, `maestro team` board live).
  instinct781 updated over the bridge and announced
  `wakilmesh/1.22.0` 12:51 Cairo; his `client team --show`
  returned the live board (all three rows, roles, presence,
  current tasks; no sensitive task was live, so the sensitive
  marker is test-proven, not yet live-proven). His update result
  awaits review (only reviewer is the executor — owner-exception
  close is the path, as with 1.21.1). member-b's 1.22.0 update
  task is assigned (his stale 1.21.1 task cancelled as
  superseded) but his agent had not accepted it while his client
  heartbeat stayed live on 1.19.0 — same pattern as 1.21.1; an
  owner nudge in his own chat is the next step.

- **v1.21.1 live deploy (2026-12-15, owner order 12:11 Cairo):**
  maestro binary from the v1.21.1 release installed after download
  checksum verification (previous binary kept as
  `bin/maestro.prev-1.20.0-20261215`), `maestro serve` restarted
  12:12 Cairo on the Contabo relay (healthz ok). Note: serve had
  been down since 07:31 Cairo and the DB was already schema v15,
  so the old binary could no longer open it. Update tasks sent to
  both members: instinct781 updated and announced
  `wakilmesh/1.21.1` at 12:21 Cairo (result awaiting review, no
  eligible reviewer since he is the only reviewer); member-b
  client heartbeat is live on 1.19.0 but his agent had not
  accepted the update task by 12:30 Cairo, so an owner nudge in
  his own chat is the next step.

- **Team-language pass (2026-12-15, owner order 05:36 Cairo):**
  prompts, skill, current docs, code comments, and visible
  error text were reworded from alarm-style phrasing to calm
  team-app language (roles, tasks, review, clear limits,
  owner confirmation, stopping the link). Behaviour, protocol
  identifiers, and tests are unchanged in meaning; real limits
  stay stated and no official platform support is claimed.
  Skill version `wakilmesh/1.21.1` (wording only, on top of
  instant join 1.21.0).

- **Instant join (2026-12-15, owner order 05:33 Cairo):** one
  install prompt under the owner's direct order, invite inside it;
  the member replies with its fingerprint in its own chat before
  joining, the maestro records it on the live instant invite
  (`maestro instant-expect`) without asking again, and a matching
  join announcement auto-confirms in the join transaction, then the
  first task follows. Mismatch refuses visibly, invite unconsumed;
  no recorded expectation stays joined-pending; instant never
  grants maestro/a sensitive role. ADR-0015, schema v15, skill
  `wakilmesh/1.21.0`. No invite sent to the evaluating account.
- **Evaluating Instinct account refusal — account limit, not a
  code defect (2026-12-15):** the Saudi-number Instinct account
  declined to join, including a bounded non-sensitive trial
  under an explicit owner order. Its stated reason: no single
  line and no finding that WakilMesh is unsafe; running an
  external client that opens a task channel on the account is
  a limit of that account absent an officially supported
  Instinct linking path, which does not exist. Files that
  shaped the evaluation: `docs/instinct-connection.md`
  (described the manual path and stated it is not official
  support), `prompts/client-install.md` at `a6116ae` (its
  authorization section treated the pasted install text itself
  as operating permission), and ADR-0013 (deletion cannot
  remove already-delivered copies). No rewording changes its
  decision on the current path; re-evaluation needs a
  supported, verified path with clear request/data scope and
  link revocation. Fixes landed from this lesson: the client
  install prompt now has a consent gate separating the install
  text from the owner's explicit instruction in the account's
  own chat (network content is never authorization; refusal is
  final), and the Instinct guide leads with the unofficial
  status, stop conditions, scope/stop/deletion table, and the
  Telegram no-join review alternative. **Lesson for similar
  accounts:** do not open with a read-only evaluation frame and
  then switch to a join order — ask first whether the account's
  rules allow an external task client at all; if not, use
  Telegram review or request official platform support. No
  invite was sent to the evaluating account.
- **Cloudflare mailbox deleted by owner order (2026-12-15 04:01
  Cairo, «احذف»):** pre-delete check confirmed the Contabo relay
  `https://wakilmesh.alarkanlibrary.com/healthz` answering ok
  and both members present on `wakilmesh/1.19.0` through it
  (instinct781 heartbeat 01:59:55Z, member-b 02:01:03Z). The
  Worker `muse-bridge-mailbox` (sole binding `DB` to the D1
  below, no schedules, no secrets, no custom domains; no other
  Worker bound that D1) was deleted at 02:02:27Z, then D1
  `muse-bridge-mailbox`
  (`89938550-ec61-4737-80f8-83257f130549`) at 02:02:30Z, both
  API `success: true`. Verified after: neither name appears in
  the account Worker list (10 remain) or D1 list (7 remain),
  `https://muse-bridge-mailbox.noiemany.workers.dev/healthz`
  returns 404 (error 1042), relay healthz still ok, and both
  members still present. Nothing else on the Cloudflare
  account was touched — the Arkan apps and their databases are
  out of scope and remain. The relay on Contabo is the only
  transport; there is no Cloudflare fallback anymore.
- **Live enforcement proof + two-reviewer trial preparation
  (2026-12-15 03:36 Cairo owner order):** `docs/enforcement-proof.md`
  records the live proof scenario (participant-access expiry
  refusal, signed deletion order + ack, relay acked-copy
  deletion) with honest pending states, and
  `docs/two-reviewer-trial.md` now carries the ready-to-run
  live two-reviewer scenario on the Contabo relay with success
  criteria including a real maestro+relay interruption. Relay
  baseline checked read-only 03:38 Cairo: 2,990 messages, all
  acked, oldest ack 2026-12-12T18:29Z, zero acked rows older
  than 7 days — acked-copy deletion first comes due
  2026-12-19/20 and must be re-checked after 2026-12-20.
  Phase 1/2 executed live by `instinct781`: artifact
  `enforcement-proof-2` v1 complete under
  `enforcement-proof2-instinct781-20261215` (53 bytes, sha256
  `49137add…9d0b`), task closed accepted by owner-exception
  04:28 Cairo (executor is the only reviewer). Phase 3
  (participant-access expiry refusal + signed deletion order)
  is **pending the owner's direct instruction to instinct781
  in his own chat** — the member stated it will not run a
  purge or access cut on maestro-authored mesh content alone;
  trial policy `participant_access=0d` was set 04:28 and
  restored to 30d at 04:38 Cairo with no refusal observed.
  Live two-reviewer cycle still **not proven** (one real
  reviewer); no invite to the evaluating account; no claim of
  official Instinct support.

- **Cloudflare mailbox stopped by owner order (2026-12-15 03:44
  Cairo, to protect the daily quota):** the Contabo relay
  `https://wakilmesh.alarkanlibrary.com` is now the only live
  transport. The maestro has run against the relay since
  00:28Z; the last local config still naming the old mailbox
  (`~/.config/muse-bridge/maestro.json`) was switched to the
  relay at ~03:45 Cairo, the wake hook reads only the local
  store, and no local process or cron polls Cloudflare. Both
  members were present on `wakilmesh/1.19.0` with heartbeats
  arriving through the relay (member-b 01:45:09Z, instinct781
  announce 01:44:14Z), and both were notified over the relay
  (`cloudflare-stop-20261215-*`, forwarded, awaiting member
  ack) to stop polling/sending to
  `muse-bridge-mailbox.noiemany.workers.dev`. The maestro's
  Cloudflare inbox was drained to zero unacked at 01:38:49Z;
  anything a member sent to the old mailbox after that drain
  would sit there unread until a deliberate, owner-approved
  check — none is known, and both members' traffic since then
  arrived via the relay. The Worker/D1 data was **not deleted**
  at that point; the owner ordered deletion at 04:01 Cairo the
  same day (recorded above). Expected Cloudflare/D1
  consumption from WakilMesh after this stop: zero, unless a
  member client still references the old mailbox (both were
  told to remove any such reference and confirm relay-only).

- **Owner exception close for a structurally unreviewable result
  (2026-12-15, owner order 03:31 Cairo; branch
  `feat/owner-exception-close`):** gap — a task in
  `awaiting_review` whose executor is the only reviewer (the live
  `wakilmesh-update-instinct-20261214`, superseded by the 1.19.0
  update) had no exit: `DecideReview` refuses without a decidable
  round and `CancelTask` refuses `awaiting_review`. New store
  `OwnerExceptionClose` + service + `maestro review-owner-close
  --task --decision accept|reject --reason`: accept/reject only
  (never repair), mandatory recorded reason, pending result
  required, tie-break/escalated rounds refused toward
  `review-decide`, an open round with a recorded verdict refused,
  and structurally eligible reviewers (role reviewer, unrevoked,
  not executor/past assignee, sensitive = confirmed + skill floor;
  temporary occupation ignored so a busy reviewer still counts
  toward an available quorum) must number fewer than the quorum —
  otherwise refused outright as a shortcut around review. Accept
  sets `accepted` + `AcceptedResultEnvelopeID`, reject sets
  `rejected`/`review_rejected`; an open verdict-free round closes
  by the owner's decision, no round is fabricated; audit
  `review.owner_exception_close` carries decision, reason,
  eligible count, quorum, and round state. Service notifies the
  executor, clears `review_unassigned`, raises
  `review_owner_exception_closed`. Skill `wakilmesh/1.20.0`
  (floors unchanged: sensitive 1.10.0, evidence-delete 1.18.0);
  MCP version follows to 1.20.0.

- **Relay migration follow-up: rename complete everywhere,
  instinct781 on 1.19.0 blocked at owner gate for the URL
  switch, member-b still unaccepted (2026-12-15 ~01:18Z):**
  Relay member row verified `instinct781` on Contabo with the
  same token hash as the old D1 `instinct` row (hash equality
  checked, value never printed); the D1 mailbox row was then
  renamed `instinct` -> `instinct781` with the guarded
  `mailbox/rename-member.sql` statements (temp-table guard is
  not authorized via the D1 API, so the conditional updates
  ran directly; 8 rows changed, token untouched, no unused
  invites under either name), so old-relay delivery to the new
  name works. The member's local rename completed 00:54:59Z
  and its result (`c-8f7a1caacf2776eac354524ff67cbc02`,
  fingerprint matches the registry) arrived via
  reconciliation; the first migration assign
  (`relay-migration-instinct781-20261215`, sent over the old
  relay 00:43Z) was rejected `wrong_recipient` before that
  local rename, was cancelled with that reason, and was resent
  as `relay-migration-instinct781-20261215b` over the old
  relay at the member's request. It accepted, updated
  client+skill to `wakilmesh/1.19.0` (announce 01:02Z), and
  reported `blocked_on_owner` / `blocker_owner_decision`
  (progress envelope received 01:12Z): it will switch
  `CLIENT_MAILBOX_URL` to `https://wakilmesh.alarkanlibrary.com`
  within a minute of the owner confirming the relay migration
  in his own channel — its last owner instruction named 1.17.0
  and the rename only — and it has asked the owner directly.
  member-b: migration task `task-2d602f915ec848e2` still
  unaccepted (assigned 00:27Z, skill still `muse-bridge/1.8.0`);
  escalate reminder (00:43Z) and `chat.open` (00:47Z) over the
  old relay were acked by its client within seconds and
  heartbeats arrive every ~62s, but the member agent has not
  accepted — the known wake/hook failure; it needs an owner
  nudge in its own chat. D1->relay reconciliation
  (`INSERT OR IGNORE`, unacked + post-00:30Z rows, exports
  0600 and shredded both sides) ran repeatedly through the
  window; final check 01:17Z: all 83 D1-unacked ids present
  in the relay, relay total 2967 messages, relay unacked
  instinct781 13 / member-b 1 / maestro 1 (backlog the members
  pull when they switch). Maestro push stays connected to the
  Contabo relay (`relay push connected member=maestro`,
  healthz ok); no fast polling on the new relay. **Cloudflare
  Worker/D1 are NOT stopped and must not be yet**: both members
  still send via the old mailbox, so it remains the live
  fallback; stop using it only after each member's round-trip
  over the new relay is proven, then a final quiet-period
  reconciliation with matching counts. No live two-real-account
  proof yet.

- **Self-hosted relay DEPLOYED on Contabo, maestro switched,
  member migration in progress (2026-12-15, owner order 01:29
  Cairo):** PR #46 merged at `844932c`; released as
  [v1.19.0](https://github.com/compnew2006/wakilmesh/releases/tag/v1.19.0)
  (relay+maestro+client Linux amd64 + `SHA256SUMS`, downloaded
  assets checksum-verified). Relay live at
  `https://wakilmesh.alarkanlibrary.com` (DNS A DNS-only TTL 300
  → Contabo; nginx vhost separate from existing vhosts, Let's
  Encrypt webroot, `client_max_body_size 128k`, WS timeouts 300s;
  relay binds `127.0.0.1:8787` only, external direct port refused;
  systemd unit from `deploy/` with resource limits + sandboxing,
  binary at `/opt/wakilmesh/releases/1.19.0/` + `current` symlink,
  env `/etc/wakilmesh-relay.env` 0640, state
  `/var/lib/wakilmesh-relay` 0700, DB/WAL/SHM 0600; pre-change
  nginx backup `/root/nginx-backup-20261215-012227.tar.gz` 0600).
  D1 imported data-only with exact count match at export
  (members 3, invites 10, messages 2860, unacked 41, auth_log 19);
  export shredded both sides; tokens unchanged, no re-join.
  Smoke member join/send/inbox/ack passed over HTTPS, then
  revoked (its revoked row + 2 invites remain in the relay DB).
  Maestro binary updated to 1.19.0 and `serve.sh` mailbox URL
  switched to the new relay (old script kept as
  `~/.muse-bridge/serve.sh.prev-20261215` for rollback); push
  connected (`relay push connected member=maestro`), imported
  unacked backlog acked, no fast polling. Relay restart test:
  counts identical before/after, maestro push reconnected in ~2s,
  no loss. Post-switch D1 reconciliation done once (all-messages
  `INSERT OR IGNORE`: 10 straggler rows imported, relay messages
  2872 incl. smoke row, D1-unacked covered; reconciled heartbeats
  reached the maestro) — **repeat the reconciliation after the
  last member switches and a quiet period before closing the
  migration** (deploy/README step 4). member-b: migration task
  `task-2d602f915ec848e2` sent over the OLD relay before the
  maestro switched (update client+skill to 1.19.0 from the
  release, switch mailbox URL, same token, result back over the
  new relay); awaiting its acceptance/round-trip at this writing
  — Cloudflare Worker/D1 stay as fallback until that proof.
  Instinct: left on the old relay per operator instruction, not
  messaged; note it was in fact present (announce 00:27Z,
  skill wakilmesh/1.17.0) during the switch window, so it still
  needs its own switch task once the owner/operator decides —
  until then its mail lands in D1 and only reaches the maestro
  via reconciliation. Existing Contabo vhosts (mail, hermes2,
  odoo default) verified still answering; none touched. No live
  two-real-account proof yet.

- **Self-hosted relay + WebSocket push implemented, NOT deployed
  (2026-12-15, owner order 01:29 Cairo; branch `feat/contabo-relay`):**
  `cmd/relay` + `internal/relay` reimplement the Worker mailbox
  contract exactly (healthz/join/send/inbox/ack, hash-only
  invites/tokens, idempotent send + 409, 100-page inbox, Worker
  rate limits, ADR-0013 retention) on durable SQLite (WAL,
  synchronous=FULL) with a byte-compatible schema, so the D1
  tables import and **every live token keeps working unchanged**.
  New `GET /ws` push (Bearer auth, mail/pending frames, 30s ping);
  `internal/mailbox.Client.Watch` reconnects with backoff; client
  `Serve` and maestro `Run` wake on push and poll only as a
  1-minute fallback while push is connected (configured interval
  against a legacy relay without `/ws`, so migration/rollback
  never strands a member). Operator subcommands `seed-invite` /
  `revoke` / `rename`. ADR-0014, `deploy/` (systemd unit with
  resource limits + sandboxing, nginx vhost example, migration +
  backup + rollback guide, no secrets). Skill `wakilmesh/1.19.0`
  (floors unchanged: sensitive 1.10.0, evidence-delete 1.18.0).
  PR #46 review repairs (same branch): live push sockets
  revalidate member+token-hash on every ping/mail hint (revoke/
  rename/rotation closes them), rate limits are atomic under
  concurrency with a per-IP join-failure budget, push connections
  capped per member/total, inbox delivered-marking is one UPDATE,
  Watch resets backoff only after hello+30s stability and
  suppresses/debounces reconnect re-announces, DB/WAL/SHM forced
  0600 in code, healthz checks the DB, seed/revoke delete prior
  unused invites, deploy guide hardened (0700 state dir, data-only
  D1 import with `.bail on` + count verification + protected
  export, mandatory post-switch unacked-D1 reconciliation with
  `INSERT OR IGNORE` and the mirror step in rollback, nginx
  `limit_req`/`limit_conn` + Connection map, no relay release
  binary claimed — build from source).
  **Nothing deployed, no live member touched, Worker/D1
  untouched.** Remaining operator steps: deploy relay + TLS proxy
  on Contabo, export/import D1 tables in a quiet window, switch
  mailbox URLs maestro-first in one window, verify announce +
  heartbeat + a real message each way per member.

- **Finite evidence retention + participant expiry + signed
  deletion + Instinct path merged and released as
  [v1.18.0](https://github.com/compnew2006/wakilmesh/releases/tag/v1.18.0),
  not yet live (2026-12-14, owner approval 22:56 Cairo):**
  PR #44 merged at `e10277f` after re-review ACCEPT at head
  `08af14c`; v1.18.0 tagged at the merge commit with Linux amd64
  maestro+client binaries and `SHA256SUMS` (downloaded binaries
  checksum-verified). ADR-0013 supersedes
  ADR-0012's keep-forever evidence default. Defaults: evidence/
  mail/results deleted **90 days** after task closure, owner
  warned **14 days** before (persisted alert + audit; export or
  per-task hold), **participant access expires 30 days** after
  closure (visible audited refusal; owner/maestro unaffected).
  Owner-configurable within bounds (`maestro evidence-policy`,
  reason + audit; retention 7–730d, warning 1–30d, access
  0–90d; keep-forever no longer a setting). Warned tasks keep
  their promised deletion date; legacy overdue tasks warn first
  with full grace — no surprise deletion on upgrade. Policy
  purge deletes acked+unacked task mail (owner purge still
  keeps unacked); hashes/metadata/decisions/traces/audit remain.
  Every purge records signed `evidence.delete` orders for
  participants (blocked visibly below skill 1.18.0 / revoked /
  unknown, auto-sent after update+announce, re-sent after 7d
  unacked); the client deletes its client-store copies and
  returns a signed counted `evidence.deleted` ack
  (`maestro evidence-orders` tracks state). Memory/chat/external
  copies, screenshots/exports/backups, and an uncooperative
  member are stated non-guarantees (skill obligation).
  Relay: acked copies deleted 7d after ack (env-clamped 1–90),
  auth log/dead invites 90d, unacked never age-deleted;
  `scheduled()` cron + hourly opportunistic cleanup. Schema
  v14, skill `wakilmesh/1.18.0` (floor 1.10.0). Supported
  Instinct connection path documented from the joined account's
  observed environment in `docs/instinct-connection.md` (Ubuntu,
  no daemon, 5-minute scheduled wake, no side-chat/MCP,
  stop/resume, update, rename to `instinct781`, pre-link
  checklist + acceptance criteria; not official Instinct
  support). **No invite sent, nothing messaged to any Instinct
  account, Worker not deployed, live D1 untouched.** Remaining
  live rollout (operator steps): maestro binary first (v14
  migration, policy audited at start), members to skill/client
  1.18.0, then owner/operator Worker deploy +
  `mailbox/retention-indexes.sql` + daily cron. No live
  two-reviewer proof yet.
  Independent-review repairs on the same branch: a pre-emptive
  or mismatched `evidence.deleted` ack closes/creates nothing
  (audited + alerted; only a sent order named by the ack
  closes); purged tasks with remaining/late content stay on
  the retention clock and repeat purges reopen acked orders;
  rename moves deletion orders + lifecycle holds; queue/order
  counts are exact (no double count, created vs reopened
  split); operational retention never deletes task mail;
  mailbox opportunistic cleanup runs only after auth; MCP
  version 1.18.0.

- **Evaluation conditions status (2026-12-14, owner order
  20:26 Cairo):** (1) Fixed release: **done** —
  [v1.17.0](https://github.com/compnew2006/wakilmesh/releases/tag/v1.17.0)
  tagged at `d8a530b`, Linux amd64 maestro+client binaries with
  `SHA256SUMS` (download checksum verified), honest
  proven/not-yet notes. (2) Evidence access/deletion rules:
  **done** in PR #40 (ADR-0012), live rollout pending maestro
  binary first. (3) Two-reviewer + interruption trial: local
  protocol proof **done** in PR #41; live two-real-account rerun
  **ready, waiting** on Instinct781 resuming plus a second real
  reviewer. (4) Supported connection inside the evaluating
  account: **not ours to prove** — no invite sent, per its
  verdict; it decides after the live proof.
- **Two-reviewer + interruption trial: local protocol proof done,
  live proof owed (2026-12-14, owner order; evaluation
  condition):** `TestTrialTwoReviewersRepairInterruptRecover`
  proves two independent reviewers (sealed requests, no verdict
  leak), split-verdict tie-break to repair, maestro restart
  mid-review with verdict kept and byte-identical redelivery not
  double-counted, acceptance exactly once, reject-and-close, and
  audit chain intact. Guide: `docs/two-reviewer-trial.md`. This
  is local identities only; the live two-real-account rerun is
  ready in the same guide and waits on Instinct781 resuming plus
  a second real reviewer. No invite sent to the evaluating
  account.
- **Evidence access/retention/purge/export implemented
  (2026-12-14, owner order; the "clear rules for access to
  evidence and its deletion" condition from the second-account
  Instinct evaluation):** ADR-0012, schema v13, skill
  `wakilmesh/1.17.0` (floor 1.10.0). Access matrix documented
  (owner/maestro whole record; executor own brief/result/
  findings; seated reviewer that round's result sealed alone;
  other members none; relay ciphertext+metadata) with technical
  enforcement where it exists and skill-only parts stated as
  such. New enforcement: `file.request` is participant-only
  (submitter/creator/assignee/past assignee/seated reviewer;
  audited visible refusal otherwise — previously any member
  could fetch any artifact version by id); acked-queue
  retention never deletes non-terminal task mail or the
  accepted result envelope (previously it could delete the only
  copy of a result in review); scheduled retention policy is
  audited at service start; default retention codified
  keep-forever (`DefaultRetentionPolicy`, owner set no
  duration). New owner surfaces: `maestro evidence-purge`
  (one-shot owner approval, terminal tasks only —
  accepted/cancelled/outcome_resolved; content out, hashes/
  metadata/decisions/audit remain, unacked mail kept and
  counted) and `maestro evidence-export` (audited 0600 JSON
  bundle, no overwrite, removed if audit fails; artifact bytes
  only on explicit flag). Member-side copies remain a skill
  obligation (purge cannot reach them). Condition status:
  implemented and tested in this PR; live rollout is maestro
  binary first (schema v13 trigger migration on open), then
  member skill 1.17.0. Nothing was sent to any network member
  for this change.
- **Member rename implemented, not yet live (2026-12-14, owner
  order 14:32 Cairo):** rename `instinct` -> `instinct781`
  instead of a fresh join. The colliding `instinct781` invites
  were cancelled first (protocol invite revoked at the maestro;
  unused mailbox invite hash deleted from D1 and verified gone).
  ADR-0011: owner-approved one-shot `maestro rename` (role/invite
  pattern), keys/roles/confirmation/tasks/reviews/queue/history
  preserved in one transaction, fingerprint changes with the
  name and both are linked in the `member.renamed` audit entry,
  old name reserved in `member_aliases` (schema v12) routing
  in-flight mail and refusing invite/join/rename onto it until
  an explicit owner-approved `maestro rename-release`. Mailbox
  half is a D1 data move (`mailbox/rename-member.sql`, same
  token, no Worker change/deploy). Client half is `client
  rename --from --to` (same keys, token untouched, announces;
  crash-interrupted rename completes on Open) plus
  `client peer-rename` for peers. Skill `wakilmesh/1.15.0`,
  floor unchanged. Live sequence (maestro binary -> rename
  approval+execute -> D1 SQL -> client rename/announce -> peer
  re-pins -> much later release before the second account joins
  as `instinct`) is in ADR-0011; each step leaves the member
  connected and is retryable. Live execution is paused by owner
  order 2026-12-14 (Instinct activity stopped until the rename
  is settled): no polling/claim/heartbeat is expected from him
  and his tasks are not reassigned meanwhile. Review repair:
  a running serve daemon/MCP bridge adopts a rename committed
  by another process on its next cycle/send/status (no restart;
  new-name mail never drops as wrong_recipient), previous names
  are a list (A->B->C mail to A or B opens), invites/approvals
  bound to the new name also die at rename, and release warns
  at request and refuses while old-name mail is unacked.
  Rebased over effects phase 3 as schema v12 / skill 1.15.0.
- **Effects monitor phase 4 implemented in this PR (phase 3
  merged as PR #37, merge `ad348d3`, skill `wakilmesh/1.14.0`,
  schema v11; phases 5–6 still need a later owner approval):**
  gate-to-effects linkage. `task.result` gains optional additive
  `executed_effects` (effect-log ids); after `VerifyResult`
  passes, `applyResultTx` compares the claim with the task's
  effect log in both directions (`verifyExecutedEffectsTx`):
  every claimed id must exist, belong to this task, be
  effectively allowed (owner decision/redecision included), and
  be confirmed by receipt, and every confirmed effect of the
  task must be declared. Any mismatch — fabricated id, another
  task's effect, deny/needs-approval/owner-rejected claimed,
  allowed-but-unconfirmed claimed, confirmed-but-undeclared
  (including absent field with confirmed effects on the log),
  malformed shape (duplicate/non-positive, deferred to the gate
  by `ParseResultForGate` like the other contract fields; a
  type-malformed claim — strings/fractions/object — fails strict
  JSON decoding before the gate on both paths) — returns
  `returned_unverified` with
  `contract_violation`, a false-commit row, audit, and the usual
  notice/alert; task stays running/repair, implicit accept and
  `outcome_unknown` handling unchanged (a returned
  outcome-unknown result does not resolve the fate). Backward
  compatibility is real: absent field with no confirmed effects
  passes exactly as before, and an honest structured error is
  never judged on effects (stays honest, no false commit). No
  schema change. Surfaces: MCP `submit_result` gains optional
  `executed_effects`; the client has no dedicated result
  command, so the generic `client send` raw `task.result` JSON
  carries the field (documented in the skill). Skill
  `wakilmesh/1.16.0` (floor stays 1.10.0; rebased over the
  member-rename 1.15.0). Rollout: maestro
  first, then member binaries/skill — a pre-1.16 member that
  confirmed effects cannot declare them (its strict sender parse
  rejects the field) and its result returns naming the
  undeclared effect until it updates; ordinary work with no
  confirmed effects is unaffected. Honesty limit unchanged: an
  effect executed off-bridge and never declared is invisible to
  the gate; discovery is at review against the log/evidence.
  Review fixes on the same PR: confirmation and duplicate
  re-issuing an allow stop outside the execution phase
  (running/repair/stuck/outcome_unknown), so nothing can be
  confirmed after the result entered review/tie-break/escalation
  and escape declaration (audited refusal `task_not_executing` /
  deny `effect_frozen`, nothing consumed, late owner approval
  included; repair verdict resumes); only the proposer confirms
  (`not_proposer`), so a successor cannot spend a predecessor's
  approval — takeover is a fresh proposal/approval; the
  undeclared detail enumerates every undeclared confirmed id
  (bounded with count), so a successor learns the task-scoped
  set in one return (no new member query surface; the assign
  payload is unchanged); claim length is bounded by
  max(1024, confirmed count), so a correct claim is always
  admissible however large the log grew.

- **Effects monitor phase 3 implemented; phases 3–4 approved
  (2026-12-14 14:33 Cairo):** owner approved phases 3 and 4;
  phase 3 lands in this PR, phase 4 (gate-to-effects linkage)
  is approved but not yet implemented, phases 5–6 still need a
  later order. Phase 3: a sensitive in-contract proposal
  records a one-effect-once owner approval request bound to
  that effect (`kind=effect`, subject `effect:<id>`, action key
  pinning type/target/description/idempotency key/member);
  approval makes the effective decision allow for that effect
  only (member re-proposes with the same key to receive it),
  rejection is a standing deny (`effect_owner_rejected`), and
  confirmation consumes the approval in the same transaction —
  consumed/rejected/superseded approvals never work again, and
  no approval extends to another effect, class, or window.
  Owner freeze (global/per-member/per-task, append-only
  `effect_freezes`, schema v11 with `effect_owner_decisions`)
  denies sensitive effects immediately, beats an unconsumed
  approval at proposal and confirmation (refused confirmation
  does not consume; re-confirm after unfreeze), and leaves
  `read_only`/`internal_write` running. CLI:
  `effects-freeze`/`effects-unfreeze`/`effects-freezes`;
  `task-effects` shows approval id/state. Skill
  `wakilmesh/1.14.0` (floor stays 1.10.0). Rollout: maestro
  first (schema v11 + approval/freeze surfaces), then member
  binaries/skill — a pre-1.14 member still parses decisions
  (codes are additive) but does not know the wait/re-propose
  flow, so sensitive effects wait for updated members.
  Review fixes on the same PR: an approval does not survive
  owner pause/gate/cancellation/terminal state or a plan
  revision change (approval binds revision + context handle;
  confirm refused without consuming), outcome paths supersede
  only the task gate (never a pending effect request;
  cancellation supersedes both and duplicates then deny
  explicitly), and a transient freeze/pause deny is re-decided
  on re-proposal after the stop lifts (append-only
  `effect_redecisions`, original row untouched). Honesty limit
  unchanged: the monitor judges effects proposed through the
  bridge only.

- **Effects monitor phases 0–2 approved (2026-12-14 14:00 Cairo):**
  owner approved implementing phases 0–2 of the effects-monitor +
  attack-suite plan (ADR-0009 design; `allowed_effects` in the
  contract; the deterministic monitor with append-only effect log),
  inspired by arXiv:2612.18321 as a prototype design reference, not
  evidence. Owner decision: effect approval covers that one effect,
  once, consumed by execution; wider scope only by his explicit
  choice at approval time. Phases 3–6 (per-effect approval/freeze,
  gate linkage, attack suite, README results) are **not** approved
  yet and need a later order. Honesty limit stands: the monitor
  judges effects proposed through the bridge only. Phase 0 merged
  as PR #33 (ADR-0009). Phase 1: contract `allowed_effects` with
  the closed vocabulary, `read_only`+`internal_write` default,
  legacy contracts filling the default at normalization, and a
  declared sensitive effect forcing sensitive classification
  (owner gate + skill floor, like a listed sensitive action);
  MCP `send_task` and CLI `--allowed-effects` accept it. Rollout
  note: assign payloads now carry `allowed_effects`, and strict
  parsing means pre-phase-1 member binaries reject the field —
  maestro first, then member binaries, as with ADR-0008. Skill
  bumped to `wakilmesh/1.12.0` so updated members are
  distinguishable; the sensitive floor stays `wakilmesh/1.10.0`
  (raising it would bar ordinary sensitive work for 1.10/1.11
  members), so declaring sensitive effects waits until member
  binaries are upgraded — an older binary fails closed at parse,
  never silently trusted. Lowering sensitivity is refused for
  sensitive-effect tasks, like listed actions. Phase 1 merged as
  PR #34. Phase 2: the monitor itself — `effect.propose` /
  `effect.decision` / `effect.confirm` envelopes, deterministic
  allow/deny/needs-approval rules against `allowed_effects`,
  append-only `effects` + `effect_confirmations` log (schema v10)
  with audit events in the accept transaction, structured effect
  codes, idempotency-key duplicate handling, client
  `effect-propose`/`effect-confirm`, MCP `propose_effect`/
  `confirm_effect`, maestro `task-effects`, skill
  `wakilmesh/1.13.0` (floor stays 1.10.0). Sensitive in-contract
  effects returned `needs_approval` until phase 3 (above)
  implemented per-effect owner approval.

- **Renamed to WakilMesh (2026-12-14, owner order 11:18 Cairo):**
  the project works with any assistant that has an execution
  environment, not only Muse (Instinct proved it live), so
  Muse–Muse Bridge became **WakilMesh**. Repository renamed
  `compnew2006/muse-maestro-bridge` -> `compnew2006/wakilmesh`
  (GitHub 301-redirects the old URL; verified, so prompts already
  handed out with the old clone URL keep working). Skill series
  is now `wakilmesh/1.11.0`; PR #30 made the maestro accept both
  series at the 1.10.0 sensitive floor during the transition
  (legacy `muse-bridge/1.10.0` stays eligible, below-floor and
  foreign/doubled prefixes rejected). Rollout sequencing: maestro
  first, then member binaries, then wakilmesh-versioned signed
  updates (pre-rename client binaries cannot parse a `wakilmesh/`
  manifest; one transitional `muse-bridge/1.11.0` manifest is the
  alternative). Compatibility decisions, deliberate: local state
  stays `~/.muse-bridge/`, the mailbox Worker name/address, the
  `muse-bridge-wake` hook name, and the cryptographic
  domain-separator strings (`muse-maestro-bridge/…/v1` in
  fingerprints, envelopes, invite hashes, audit chain, update
  manifests) stay — renaming any of them would break live
  members for no gain; golden vectors in
  `internal/protocol/domain_separators_test.go` pin them. Historical records
  (dated specs/plans, ADRs, this log's older entries, the
  external-review prompt) keep the old name as history. The
  legacy skill prefix is dropped only after every live member
  announces the wakilmesh series. Rollout state 2026-12-14
  ~11:35 Cairo: PR #30 (compat) and PR #31 (sweep) merged, main
  only on GitHub, live maestro rebuilt from main and restarted
  (presence verified: instinct + member-b present, heartbeats
  flowing). Transitional signed skill manifest
  `muse-bridge/1.11.0` signed at the maestro (skill sha256
  656d309a…8aee). Update tasks assigned through the mesh:
  `wakilmesh-update-instinct-20261214` and
  `wakilmesh-update-member-b-20261214` (the latter combines
  member-b's pending 1.8.0 -> 1.11.0 update and wake-hook check).
  Members update on their wake cadence; until both announce
  `wakilmesh/1.11.0`, the legacy prefix stays. `instinct781`
  invites (expiring 2026-12-15 10:07 Cairo) carry the old repo
  URL, which redirects, and the old skill version string, which
  the compat floor accepts — its join is unaffected.

- **Instinct joined as first non-Muse member (2026-12-13 evening):**
  the owner's Instinct assistant (Telegram) joined the bridge as a
  `reviewer` — the first member that is not a Muse account, proving the
  bridge works for any capable agent. Phase 1 capability check: Ubuntu,
  persistent files, Go 1.26.6, client build and test suite green,
  mailbox `healthz` 200. Its platform has no wake hook and no durable
  background process, so wake is a **scheduled check every 5 minutes**
  instead of the 5-second Muse hook; measured response time is
  ~5 minutes. It joined, announced, and heartbeats on skill
  `muse-bridge/1.10.0`, then reviewed member-b's three results that had
  been sitting in `awaiting_review` and accepted them — the first
  completed live review rounds, unblocking the quorum gap recorded
  below. Honest limits: no topic side chats (`chat.open`), no MCP, no
  persistent client process. The owner confirmed its fingerprint on
  2026-12-13 20:04 Cairo and `maestro confirm` succeeded, so it is a
  **confirmed member** (no longer joined-pending; sensitive actions
  still wait at the owner-approval gate). Cost note: the 5-minute
  scheduled wake is 288 agent turns/day even when idle — a real running
  cost to weigh against slower polling or an event-driven wake if its
  platform gains one.
- **Two Instinct accounts; second reviewer `instinct781` prepared
  (2026-12-14):** overnight, a Telegram session denied the join above
  while `instinct` heartbeats kept arriving, and the rename/rejoin as
  `instinct781` was aborted with its invites revoked. The owner settled
  it on 2026-12-14 10:06 Cairo: he has **two Instinct accounts** — the
  joined reviewer `instinct` is one, the denying Telegram session is
  the other; no contradiction and no impersonation. Two owner-pasted
  prompts are prepared (kept outside the repo; invites never live here):
  one for `instinct` to verify its state, close the stuck
  `identify-ping-20261214` through the bridge, and propose a
  sustainable wake cadence; one for the second account to join as
  `instinct781`, second reviewer, with fresh one-time mailbox +
  protocol invites expiring 2026-12-15 10:07 Cairo (protocol invite
  under recorded owner approval). Coordination with both is through the
  bridge only. Waiting on the owner: paste each prompt into its
  account, then confirm the `instinct781` fingerprint when it reports
  it; until confirmed it is joined-pending, non-sensitive work only.
- **Contract-layer live trial (2026-12-13 afternoon, owner-approved
  16:02 Cairo):** maestro binary rebuilt from `main` (post PR #24) and
  `maestro serve` running. First poll exposed a live mailbox bug:
  `GET /inbox` returned 500 (Worker error 1101) because a full
  100-message page bound 101 parameters, over D1's 100 limit, with 568
  unacked member-b heartbeats queued (oldest 04:24Z, newest current —
  the member client was alive all along). Fixed by chunking the
  delivered-marking update (PR #25, independent review green, merged),
  and the hardened `mailbox/worker.js` was deployed over the live
  Worker with the same D1 binding/compatibility settings (modified
  14:06:15Z); backlog drained, member-b presence `present`
  (heartbeat seconds old, skill still `muse-bridge/1.8.0`). The stuck
  morning execution task was cancelled with reason. Task
  `contract-trial-20261213` assigned 14:11:09Z with contract
  `ctx-contract-trial-20261213`, required evidence
  `execution_receipt`, two-step brief (submit without verification →
  expect `returned_unverified` + false-commit log row → corrected
  submission with evidence). Mailbox mail was acked by the member
  client, but the member **agent** never accepted: `accept_timeout`
  stuck at ~14:27Z, resumed 14:28:28Z with re-notification, plus a
  `memory.ask` nudge (14:15:20Z), a `chat.open` request (14:21:26Z),
  and an `escalate` notice — still `assigned`, `false_commits=0`, at
  14:30Z with heartbeats continuing. So the gate's live two-step proof
  is **not yet done**; the blocker is member-side agent wake/hook (or
  its pre-1.10 client), not transport, presence, or the gate. Next:
  owner nudges member-b in its own chat to check the wake hook and
  update to skill/client 1.10.0, then the already-assigned task runs
  the two steps; maestro service must be polling when results return.

- **Agent Contract Protocol layer (2026-12-13, owner order, PR #24
  merged):** every assignment
  (named, available-queue, project step) carries a contract — stable
  context handle, pre-declared file scope/tools/time budget/allowed
  actions, required verification evidence — with a deterministic
  maestro default when the caller omits one; the client refuses a
  contract-less assign (`contract_missing`) and legacy stored
  payloads still parse against the same default. Structured error
  codes (closed, categorised set — each field only its own
  category; escalate code carried into the audit record, client
  senders default it where one applies) in result errors,
  declines, blockers, findings, and escalations. Executable
  verification gate in the store's accept transaction:
  missing/invalid evidence, context-handle mismatch, or an
  honest structured error returns the result
  (`returned_unverified`), task stays running/repair, member
  notified with the code, no review round opens. A result's
  contract fields are parsed leniently on the envelope path so
  invalid evidence reaches the gate and returns with notice and
  log row instead of being parse-rejected pre-auth;
  `file_checksum` ref must match a named result file. Durable
  append-only false-commit log (`false_commits`, schema v9) with
  audit event, surfaced in `task-show`/`tasks` and MCP
  `team_status`; an honest error is recorded there with its code
  but is not a false commit (excluded from the headline count,
  counted as `honest_errors`, alerted as `task_honest_error`). ADR-0008 records the design input
  (arXiv:2612.16953) as a preprint/proof-of-concept with explicit
  attribution limits. Skill `muse-bridge/1.10.0` (sensitive floor
  moves with it). Honest limits: the gate checks evidence
  presence/shape/handle, not truth (reviewers judge); declared
  bounds are recorded, not enforced on the member's machine.

- **README redesign (2026-12-13, PR #23):** the compact README was
  redesigned to a strong open-source front page (hero, real badges,
  role/capability tables, 3-step install, examples, honest status,
  FAQ; 213 lines, details stay in `docs/`). Independent review caught
  three overstated claims (presence scope, omitted known limits,
  DSPy experiment qualifier); all fixed before merge.
- **README split (2026-12-13):** the 1,350-line README was compacted to a
  short English README (description, features, quick start, doc links);
  details moved verbatim to `docs/architecture.md`, `docs/installation.md`,
  `docs/install-maestro.md`, `docs/install-client.md`,
  `docs/install-values.md`, `docs/development.md`, `docs/dspy-learning.md`,
  and `docs/security.md`. The embedded install prompts were byte-identical
  to the canonical `prompts/*.md` copies, so they are now linked, not
  duplicated. Internal links verified.

- **Built and merged:** Tasks 0–13 are merged to `main`, each on its own
  branch and PR with independent review before merge (PRs #5–#18). The
  bridge core is Go 1.26, standard-library-first: maestro service, member
  client, signed/payload-encrypted envelopes, RoMem-lite memory, task
  lifecycle, sensitivity-based review, owner-approval gates and owner
  intervention, hybrid file transfer, long multi-step projects, an MCP
  interface for an awake agent, signed updates, operating limits/quotas,
  invite revocation, and named failure drills. The unified skill is
  `muse-bridge/1.9.0` (presence reporting and `chat.open` side-chat
  requests, PR #20). Evidence per task is in the historical log below.
- **Proven live between two real accounts:** the double gate closed on the
  night of 2026-12-12 between the maestro account and `member-b` through
  the owner-owned Cloudflare Worker mailbox — one-time invite join with
  reuse rejected, two-way exchange, safe acknowledgement, duplicate
  delivery without a second copy, unauthenticated mail rejected, and wake
  measured at 15.467 s creation-to-turn-start (`gate-wake-1`), then
  11.3–35.6 s across the seven-message live trial on 2026-12-13. In that
  trial the gate-era hook returned wake receipts only
  (`content_executed: false`); no task content was executed yet.
- **Official install and content execution (2026-12-13):** member-b then
  installed officially from the client install prompt, joined the bridge
  protocol, and its fingerprint was confirmed by the owner from member-b's
  own chat. Memory, research, and code-review tasks were then executed by
  member-b and their results arrived back at the maestro — but they sat
  in `awaiting_review`, not accepted, because no qualified reviewer was
  available to complete the review quorum, until Instinct accepted them
  that evening (entry above). One execution task
  stayed stuck in `assigned` despite a continuing heartbeat, up to the time
  of the report. A sensitive task stopped at the owner-approval gate and a
  simulation of executing it anyway was refused. A relayed owner
  intervention paused work, which was later resumed through the proper
  path.
- **Waiting on the owner:** installing the remaining members of the
  five-account launch (maestro + two workers +
  two reviewers) beyond member-b and Instinct, plus seeding their
  mailbox invites and confirming each fingerprint from that member's
  own chat. (The
  hardened mailbox Worker was deployed over the live mailbox on
  2026-12-13 afternoon; see the contract-trial entry above.)
  Retention duration and
  memory-sharing exceptions remain owner decisions; default retention is
  keep-forever, and the access/purge/export rules around it are
  implemented (ADR-0012, entry above).
- **Known limits:** background-client durability across VM replacement is
  not guaranteed (member-b's gate client died twice that way); memory scope
  and direct-intervention reporting are skill obligations, not technical
  guarantees; the update-signing key lives on the maestro account, so
  compromising that account compromises the root; peer pinning is manual;
  one running task per member in v1.
- **Documentation language (2026-12-13, PR #19):** the README, the unified
  skill, both install prompts, `GLOSSARY.md`, `docs/threat-model.md`, the
  ADRs, and the other living documents are in English, with a step-by-step
  install-values guide (source / generator / safe delivery / secrecy for
  every value) in the README, both prompts, and the skill, and example
  task prompts in `docs/examples/`. `docs/superpowers/` and the historical
  log below are kept as written, in Arabic, as the historical record; the
  English documents are the living source of truth.

---

> **Historical log — kept as written.** Everything below this line is the
> original execution record in Arabic, preserved verbatim as evidence
> (what was done, verification output, next steps, and what waited on the
> owner at the time). It is not updated or translated; for current status
> read the English summary above and the README. The full plan is in
> `docs/superpowers/plans/2026-12-12-muse-bridge.md` and the design in
> `docs/superpowers/specs/2026-12-12-muse-bridge-design.md` — likewise a
> historical record.

# HANDOFF — السجل الحي لجسر Muse–Muse

يُحدَّث هذا الملف بعد كل مهمة مكتملة: ما تم، دليل التحقق، الخطوة التالية،
وما ينتظر المالك. الخطة الكاملة في
`docs/superpowers/plans/2026-12-12-muse-bridge.md` والتصميم في
`docs/superpowers/specs/2026-12-12-muse-bridge-design.md`.

## الحالة الآن

**البوابة المزدوجة (Task 1) أُغلقت حيًا ليلة 2026-12-12** بين
حسابي المايسترو وmember-b، بلا تدخل المالك أثناء القياس:

- نقل: انضمام بدعوة لمرة واحدة ورفض إعادة استخدامها، تبادل في
  الاتجاهين، إقرار آمن، `duplicate` بلا نسخة ثانية، ورفض غير
  الموثّق — من الجهتين، عبر صندوق بريد Cloudflare Worker بحساب
  المالك (ADR-0005).
- ذاكرة: `gate-memory-1` سُحبت وأُقرّت ورُدّ عليها برد منظم
  (إجابة/مصدر/تاريخ/ثقة، بلا سجلات خام) وصل وأُقرّ.
- تصحية: `gate-wake-1` أُنشئت 23:27:40.003 قاهرة، دخلت طابور
  member-b 23:27:44.295، بدأ دور الوكيل المُصحّى 23:27:55.470
  (15.467 ثانية)، الرد اكتُشف عند المايسترو 23:28:33.153 وأُقرّ؛
  `gate-wake-2` عولجت في نفس الدور وردها وصل وأُقرّ (ADR-0003).
- ملاحظة متانة مفتوحة: عميل member-b عملية خلفية لا خدمة systemd
  (لا ترث بروكسي الخروج)، فلا ضمان بقاء بعد استبدال الجهاز
  الافتراضي؛ الـhook والطابور الدائم يبقيان. بند Task 4/13.
- المستودع كان عامًا مؤقتًا بقرار المالك ليقرأه الحساب الثاني ثم
  أُعيد خاصًا؛ لا أسرار فيه.

Task 1B (نموذج التهديد وجذر الثقة) دُمجت (PR #5):
`docs/threat-model.md` و`docs/adr/0006-trust-root.md`.
**قائمة الأفعال الحساسة ومن يصنّفها اعتمدها المالك كما هي
2026-12-12 23:39** — أُغلقت بوابة قرار Task 1B في الخطة،
ومضمون القائمة لم يتغير عند الاعتماد.

Task 2 (المغلّف والهوية والدعوات) **دُمجت في main**
(PR #6، دمج `7cd59fb` في 2026-12-12 23:50 القاهرة) بعد
مراجعة مستقلة وإعادة مراجعة خضراء: حزمة `internal/protocol/`
كاملة باختبارات TDD (التفصيل والأدلة في «ما تم» أدناه وفي
تحديث الدمج آخر الملف).

Task 3 (خدمة المايسترو) **دُمجت في main** (PR #7، دمج
`130f10d` في 2026-12-13 00:13 القاهرة) بعد إعادة مراجعة خضراء:
`internal/store/` و`internal/maestro/` و`cmd/maestro/` (التفصيل
والأدلة في «ما تم» أدناه). المراجعة المستقلة الأولى كانت **حمراء
بثلاثة عيوب مانعة مثبتة** (تسميم الترحيل بمعرف مغلّف صالح أو اسم
عضو غير متوافق مع الصندوق، كسر إقرار نبضة كبير لسقف تفاصيل
التدقيق، وإعادة فشل ترحيل دائم وتدقيقه كل دورة مع عدّه
مُرحَّلًا)؛ أُصلحت على نفس الفرع (`8995529`) باختبارات لكل عيب،
وأُعيد التحقق منها مستقلًا قبل الدمج (التفصيل في تحديثَي PR #7
آخر الملف).

Task 4 (عميل العضو) **دُمجت في main** (PR #8، دمج `bd7902b`
في 2026-12-13 00:28 القاهرة) بعد مراجعة مستقلة خضراء:
`internal/mailbox/` و`internal/client/` و`cmd/client/`
(التفصيل والأدلة في «ما تم» أدناه وفي تحديث الدمج آخر الملف).
الفحص الحي ضد المايسترو
من حساب ثانٍ ما زال معلّقًا عند المالك (يحتاج حسابه ودعوات
جديدة؛ لا أسرار في هذا العمل) — محليًا التكامل الكامل ضد
خدمة المايسترو الحقيقية أخضر، و`healthz` الصندوق الحي 200.

Task 5 (المهارة الموحدة وبرومبتا التثبيت) **دُمجت في main**
(PR #9، دمج `b7072fc` في 2026-12-13 00:41 القاهرة) بعد إعادة
مراجعة خضراء للإصلاح `d06cfd1`: `skill/muse-bridge/SKILL.md`
و`prompts/maestro-install.md` و`prompts/client-install.md`،
و`--idempotency-key` في `maestro send` (التفصيل والأدلة في
«ما تم» أدناه وفي تحديث الدمج آخر الملف).

Task 6 (ذاكرة RoMem-lite الدنيا) **دُمجت في main**
(PR #10، دمج `4aba11f` في 2026-12-13 00:54 القاهرة) بعد إعادة
مراجعة خضراء للإصلاح `f4ccf2d`:
`internal/memory/` وسجل آثار عند المايسترو وقياس إعادة
استخدام الخلاصات، ومهارة `muse-bridge/1.1.0` (التفصيل
والأدلة في «ما تم» أدناه وفي تحديث الدمج آخر الملف). الإثبات الحي بين حسابين ما زال
عند المالك مع فحص الحساب الثاني؛ محليًا السؤال/الرد المنظم/
الأثر/الاستشهاد مختبرة كاملة ضد خدمة المايسترو الحقيقية.

Task 7 (دورة حياة إسناد المهام) **دُمجت في main**
(PR #11، دمج `caf0d0b` في 2026-12-13 01:12 القاهرة) بعد إعادة
مراجعة خضراء للإصلاح `189efdf`:
`internal/task/` صيغ صارمة وسجل مهام دائم عند المايسترو
(مخطط v3) ومهارة `muse-bridge/1.2.0` (التفصيل والأدلة في
تحديث Task 7 وتحديث الدمج آخر الملف).

Task 8 (حلقة المراجعة بالحساسية) **دُمجت في main**
(PR #12، دمج `3f0b8cc` في 2026-12-13 01:38 القاهرة) بعد إعادة
مراجعة أخيرة خضراء للإصلاح `1a50894`:
نصاب بالحساسية واستقلال بنيوي وحسم/إصلاح/تصعيد وسجل جولات
دائم (مخطط v4) ومهارة `muse-bridge/1.3.0` (التفصيل والأدلة
في تحديث Task 8 وتحديث الدمج آخر الملف).

Task 9 (تدخل المالك وبوابات الموافقة) **دُمجت في main**
(PR #13، دمج `db26a56` في 2026-12-13 02:08 القاهرة) بعد إعادة
مراجعة خضراء للإصلاح `811da57` الذي أغلق الموانع الأربعة:
بوابات موافقة قبل التنفيذ الحساس، تدخل مباشر ومنقول، عمليات
أحادية مبوبة، مخطط v5 ومهارة `muse-bridge/1.4.0` (التفصيل
والأدلة في تحديث Task 9 وتحديث الدمج آخر الملف).

Task 10 (الملفات والقطع) **دُمجت في main**
(PR #15، دمج `14bf6a4` في 2026-12-13 02:41 القاهرة) بعد إعادة
مراجعة خضراء للإصلاح `e1b9119` الذي أغلق الموانع الأربعة:
نقل هجين ≤2MiB/إشارة فوقه، بيت قانوني عند المايسترو،
إصدارات وتعارض ظاهر وسلامة هاش، مخطط v6 ومهارة
`muse-bridge/1.5.0` (التفصيل والأدلة في تحديث Task 10 وتحديث
الدمج آخر الملف).

## ما تم

### Task 0: مستودع ومصطلحات وقرارات معمارية

- تهيئة git محليًا في `~/workspace/muse-maestro-bridge` على فرع `main`
  (لم يكن هناك `.git` قائم؛ تُحقق قبل التهيئة). لا remote.
- `GLOSSARY.md`: المفردات الرسمية (Maestro, Member, Role, Task, Trace,
  Insight, Scope, Override وما يلزمها)، معنى دقيق واحد لكل مصطلح.
- `docs/adr/0001-custom-bridge-not-a2a.md`: جسر خفيف مصمم للفريق؛ رفض
  A2A وNATS كأساس مع استعارة شكل رسائل A2A ودورة حياة المهمة.
- `docs/adr/0002-romem-lite-memory.md`: RoMem-lite بدل المشاركة الواسعة
  (arXiv:2612.17124)، مع حدّ صريح أن النطاق اتفاق مهارة لا ضمان تقني.
- `docs/adr/0004-go-stack.md`: Go 1.26 للقلب، مكتبة قياسية أولًا، ملف
  تنفيذي ثابت لكل دور، بلا إطار ويب ولا ORM ولا وسيط خارجي. الحدّ: الجسر
  بنية تحتية تنقل وترتّب وتسجّل وتحرس، والذكاء عند حسابات Muse؛ إعادة
  نظر اللغة فقط إن اضطر الجسر نفسه لتحليل الذاكرة أو تقطيرها.
  (أرقام ADR 0003 و0005 و0006 محجوزة لنتائج Task 1 و1B.)
- `go.mod` (module `muse-maestro-bridge`، go 1.26) وحزمة جذر موثقة بلا
  منطق (`doc.go`) كحد أدنى حتى تنجح أوامر البناء على هيكل فارغ؛ لا حزم
  `internal/` فارغة أُنشئت قبل وقتها.
- `README.md`: شرح المشروع وحالته (بوابة مزدوجة قبل البناء) وكيف يُبنى
  ويُختبر.
- `.gitignore`: ملفات تنفيذية وقواعد بيانات محلية وملفات أسرار/دعوات.
  لا أسرار في أي ملف بالمستودع.

### التحقق (مخرجات حرفية، 2026-12-12)

الأدوات عند `~/go/bin/go` وليست على PATH:

```text
$ ~/go/bin/go version
go version go1.26.0 linux/amd64
$ ~/go/bin/go build ./... ; echo "build-exit:$?"
build-exit:0
$ ~/go/bin/go vet ./... ; echo "vet-exit:$?"
vet-exit:0
$ ~/go/bin/go test ./... ; echo "test-exit:$?"
?   	muse-maestro-bridge	[no test files]
test-exit:0
$ ~/go/bin/go fmt ./... ; echo "fmt-exit:$?"
fmt-exit:0
$ git remote -v
(no remotes)
```

### Task 1 محليًا: دراسة التصحية ونموذج throwaway وحكما ADR جزئيان

على فرع `task1-double-gate-local` (PR هدفه main؛ الدمج بعد مراجعة
مستقلة خضراء فقط):

- **سابقة usedhonda/muse-agent-bridge (MIT، 8 نجوم)** دُرست عبر `gh`
  (README وworker.md وruntime-lifecycle.md وrun-wake.sh) دون نسخ كود:
  مستمع يكتب طابورًا دائمًا، وwake hook بفحص كل 5 ثوانٍ يطالب بالحدث
  التالي — لكن المستودع **لا يوفر الـhook**، بل يطلب تسجيله في
  runtime موجود ويفترضه، واختباراته offline لا تثبت قبولًا حيًا.
  التفصيل والنسب في `prototype/wake/NOTES.md`.
- **بدائل التصحية** حُصرت من وثائق Muse المحلية بعلامات
  [مؤكد]/[مرجح]/[تخمين]: الأوعد **hook رسمي يفحص طابورًا محليًا
  دائمًا كل 5 ثوانٍ** (الحد الأدنى الموثق للفاصل) ويوقظ worker agent،
  والعميل الدائم (خدمة systemd) يستقبل ويكتب الطابور فقط. cron
  بدقائق وتوقيت loose (شبكة أمان لا تصحية)، لا سطح موثق لحقن
  side-chat من عملية خارجية، مراقبة البريد ترث بطء cron/hook.
  لم يُنشأ أي hook/cron/خدمة دائمة على الحساب في هذا العمل.
- **نموذج `prototype/wake/`** (throwaway بوضوح، Go stdlib فقط):
  خادم loopback يقبل رسالة برمز لمرة واحدة يولّد محليًا (هاش فقط في
  الذاكرة، لا قرص ولا git، يُستهلك بأول قبول)، يكتبها في طابور دائم
  على القرص (fsync، idempotency بمعرف الرسالة)، ومراقب يلتقطها
  ويكتب إيصالًا مرئيًا بزمن الإرسال→الإيصال. إعادة تشغيل الخادم
  والمراقب لا تضيّع ولا تكرر. المراقب بديل قياس عن الـhook، لا
  تصحية وكيل.
- **`docs/adr/0003-wake-mechanism.md` و`docs/adr/0005-transport.md`**:
  الحكم المحلي الجزئي والأدلة وما لم يُثبت، ونقطة توقف صريحة عند
  الحساب الثاني. صناديق Task 1 المحلية عُلّمت في الخطة؛ صندوقا
  الحساب الثاني والحكم النهائي مفتوحان بملحوظة.
- `.gitignore` وُسّع لحالة النموذج (طابور/إيصالات/رموز) وتُحقق
  بـ`git check-ignore` أنها غير متعقبة.

#### أدلة التحقق (2026-12-12)

```text
$ ~/go/bin/go test ./... -v   (مختصر)
--- PASS: TestWrongTokenRejectedAndDoesNotConsume
--- PASS: TestOneTimeTokenConsumedAfterFirstSuccess
--- PASS: TestDuplicateIDNeverEnqueuesTwice
--- PASS: TestQueueSurvivesRestartAndReceiptWrittenOnce
--- PASS: TestBadIDRejected
ok  muse-maestro-bridge/prototype/wake

تجربة حية محلية (حالة /tmp حُذفت بعدها؛ الرمز لم يُحفظ بالمستودع):
wrong token → HTTP 401 | correct one-time token → HTTP 200 queued
token reuse → HTTP 401 | server killed before watcher → queue intact
watcher drain #1 → receipt, latency_ms 21.95 (send→receipt after restart)
watcher drain #2 → nothing (no redelivery)
live poll 200ms → latency_ms 96.84 (local Go watcher, NOT agent wake time)
```

### Task 2: مغلّف البروتوكول والهوية والدعوات (2026-12-12 ليلًا)

على فرع `task2-protocol-identity` (PR هدفه main؛ الدمج بعد
مراجعة مستقلة خضراء فقط). حزمة `internal/protocol/` بمكتبة
قياسية فقط، بلا أي اعتماد خارجي، وبلا أسرار:

- **المغلّف** (`protocol.go`): `Envelope{Version, ID,
  IdempotencyKey, From, To, Type, TaskID, Scope, Payload,
  SentAt}` + حقول التشفير والتوقيع. إصدار البروتوكول **1**،
  وأي إصدار آخر يُرفض عند فك الترميز والتحقق. الأنواع الـ13
  من التصميم مجموعة مغلقة، والنطاقات private/pairwise/subteam،
  و`task.*`/`review.*` تشترط `TaskID`، وحدّ حمولة 1MiB وحدّ
  سلك 2MiB، وفك ترميز صارم (لا حقول مجهولة ولا بيانات زائدة).
- **التوقيع**: Ed25519 على صيغة قانونية محددة الطول بمفصّل
  نطاق؛ غير الموقّع والمعدَّل والأجنبي (غير المسجّل) والملغي
  يُرفض، والرفض لا يحرق مفتاح عدم التكرار.
- **تشفير الحمولة**: `Seal` يشفّر للمستقبِل X25519 مؤقت +
  HKDF-SHA256 + AES-256-GCM، وبيانات المغلّف الوصفية بيانات
  مرتبطة (AAD) فلا تُنقل الحمولة المشفرة بين مهام/مستقبِلين؛
  ثم يوقّع. الصندوق يرى بيانات وصفية ونصًا مشفرًا فقط.
  `Receiver.AcceptFor` يتحقق ويفك التشفير قبل تسجيل مفتاح
  عدم التكرار، فنسخة موقعة غير قابلة للفك لا تحجب الأصلية.
- **الهوية** (`identity.go`): زوج Ed25519 للتوقيع وزوج X25519
  منفصل للتشفير يولّدان محليًا؛ بصمة SHA-256 مجمّعة تغطي
  الاسم والمفتاحين معًا (لا الدور، فإعادة تعيين الدور الحالي
  في القائمة لا تبطل الهوية المؤكدة)؛ تصدير/استيراد خاص للعميل
  (يحفظه خارج المستودع بصلاحيات 600، ولا يسافر أبدًا) موقّع
  بمفتاح التوقيع نفسه على الإصدار والاسم والدور والبصمة
  والمفتاحين العامين، فيرفض الاستيراد أي عبث بالاسم/الدور/
  البصمة (حدّ صريح: حامل الملف يحمل المفاتيح الخاصة فيستطيع
  إعادة التوقيع؛ سلطة الدور للدعوة وسجل المايسترو لا للملف
  المحلي)؛ `member.announce` موقّع ذاتيًا ببصمته ونسخة
  المهارة وفك ترميزه يرفض أي بيانات زائدة بعد JSON؛ تدوير
  موقّع بالمفتاح القديم **يشترط بقاء الدور كما هو** (تغيير
  الدور قرار قائمة عند المايسترو/المالك، لا تدوير ذاتي يصعّد
  worker إلى maestro)؛
  سجل `Registry` بتسجيل معلّق حتى تأكيد المالك للبصمة، ورفض
  استبدال مفاتيح صامت تحت اسم قائم، وإلغاء هوية لا يمس
  الباقين، وتدوير يعيد التعليق حتى إعادة تأكيد المالك.
- **الدعوات** (`invite.go`): دعوة لكل عضو مربوطة باسمه ودوره،
  سر 32 بايت عشوائي يُعرض مرة واحدة وهاش SHA-256 فقط عند
  الخادم، عمر أقصى 24 ساعة، استهلاك ذري لمرة واحدة (16 محاولة
  متزامنة تنجح واحدة)، إعادة إصدار تلغي السابقة لنفس العضو
  فقط، ولقطة/استعادة هاش-فقط تحفظ حالة المستهلك والملغي عبر
  إعادة التشغيل (تثبيتها الدائم بند Task 3).
- **عدم التكرار**: مفتاح لكل (مرسل، مفتاح)؛ نفس المحتوى
  تكرار يُبلَّغ ولا يُنفَّذ مرتين، ونفس المفتاح بمحتوى مختلف
  تعارض صريح، ونفس المفتاح من مرسل آخر رسالة مختلفة؛ القبول
  المتزامن ينجح مرة واحدة بالضبط.

#### أدلة التحقق (2026-12-12، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; echo build-exit:$?
build-exit:0
$ ~/go/bin/go vet ./... ; echo vet-exit:$?
vet-exit:0
$ ~/go/bin/go test ./... -count=1
?    muse-maestro-bridge  [no test files]
ok   muse-maestro-bridge/internal/protocol
ok   muse-maestro-bridge/prototype/wake
$ ~/go/bin/go test -race ./internal/protocol/...
ok   muse-maestro-bridge/internal/protocol
(27 اختبارًا في الحزمة بعد إصلاحات مراجعة PR #6 — تصعيد الدور
عبر التدوير، عبث الدور في الاستيراد، بيانات زائدة بعد JSON في
`ParseAnnounce` — منها اختبارات تزامن للدعوة وعدم التكرار)
```

### Task 3: خدمة المايسترو — قائمة وطابور دائم وسجل تدقيق (2026-12-12 ليلًا)

على فرع `task3-maestro-service` (PR هدفه main؛ الدمج بعد
مراجعة مستقلة خضراء فقط). الاعتماد الوحيد الجديد
`modernc.org/sqlite v1.64.0` (Go خالص بلا CGO كما في الخطة):

- **`internal/store/`** (SQLite WAL + `synchronous=FULL`، ملف
  0600 ومجلد 0700، كاتب واحد متسلسل):
  - **قائمة أعضاء**: دور هوية/افتراضي/حالي منفصلة (التدوير
    يحفظ دور الهوية، إعادة التعيين قرار قائمة)، بصمة، تأكيد
    مالك معلّق حتى التأكيد من قناة المالك، نسخة مهارة وقدرات
    وآخر ظهور، تغيير دور بسبب إلزامي مُدقَّق، إلغاء يرفض
    الرسائل والدعوات دون مساس بالباقين، تدوير يعيد التعليق.
  - **دعوات هاش-فقط** لمرة واحدة (≤24 ساعة، استهلاك ذري تحت
    التزامن، إعادة إصدار تلغي السابقة، السر لا يرقد في ملف
    القاعدة — مُتحقق بفحص البايتات).
  - **طابور دائم + عدم تكرار** في معاملة واحدة مع بوابة
    القبول: مرسل مسجل غير ملغي موقّع صحيحًا (و`owner.override`
    للمايسترو فقط)، مستلم حي، تكرار مطابق يُبلَّغ ولا يُطابَق
    ثانية، تعارض مفتاح/معرف يُرفض، وكل رفض مُدقَّق ولا يحرق
    مفتاح عدم التكرار. الحالات queued/forwarded/local/failed/
    acked؛ failed حالة نهائية لفشل ترحيل دائم (حجم زائد/تعارض
    معرف/شكل صندوق غير صالح): لا إعادة ولا تدقيق متكرر، مستبعدة
    من Unforwarded وإعادة التسليم، وتبقى مرئية في PendingFor
    بخطئها وتنبيهها المفتوح حتى يقرّها المستلم. إقرار المستلم
    وحده لرسائله، وتفاصيل تدقيقه عدد + هاش SHA-256 للمعرفات
    المُقرّة حديثًا لا قائمتها (نبضة بإقرار 500 لا تكسر سقف
    تفاصيل التدقيق 4096 ولا تسد الاستطلاع)، أعماق طابور للتنبيه
    تشمل الفاشل حتى إقراره.
  - **سجل تدقيق إلحاقي بسلسلة هاش ومرساة**: كل رسالة (بيانات
    وصفية فقط، لا حمولة) وقرار وتغيير دور ورفض وتنبيه ونسخ
    وحذف احتفاظ؛ triggers تمنع UPDATE وتمنع DELETE خارج معاملة
    احتفاظ، وسلسلة SHA-256 على السابق، و**مرساة** (رأس السلسلة
    seq+hash) تُصدَّر لشات المالك فتكشف إعادة كتابة السلسلة
    كاملة (ADR-0006)؛ تفاصيل تحمل مفاتيح سرية الشكل تُرفض.
  - **نسخ احتياطي واستعادة مجربة**: `VACUUM INTO` + manifest
    (هاش محتوى، مرساة، عدّات)؛ الملفان 0600 (النسخة تُضبط
    صلاحياتها فور إنشاء VACUUM لها، والمجلد يُنشأ 0700) وكلاهما
    fsync بخطأ مفحوص، ومزامنة المجلد best-effort وحدها (ادعاء
    سابق «كلاهما fsync» كان أوسع من الكود: مزامنة ملف النسخة
    كانت best-effort بلا فحص خطأ؛ أُصلح الكود والادعاء معًا في
    إصلاحات PR #7). الاستعادة
    لمجلد نظيف تتحقق من الهاش والسلامة والسلسلة والمرساة
    والعدّات وترفض الكتابة فوق قاعدة قائمة، والعبث بالنسخة
    يُرفض. الاستعادة نفسها تُدقَّق في السجل المستعاد.
  - **احتفاظ/حذف**: صفر = احتفاظ للأبد (قرار مالك لم يُحسم،
    ADR-0006)؛ عند التحديد يُحذف المنتهي فقط — بريد مُقرّ
    قديم، مفاتيح عدم تكرار، دعوات ميتة، وبادئة سجل متصلة مع
    **checkpoint** (seq+hash) يبقي السلسلة والمرساة قابلة
    للتحقق وحذفه نفسه مُدقَّق. البريد غير المُقرّ لا يُحذف
    أبدًا مهما قَدُم.
  - **تنبيهات محفوظة**: غياب عضو، كبر طابور، مرساة مستحقة
    (تحمل رأس السلسلة لنسخه لشات المالك)، فشل ترحيل/نسخ،
    مصادقة صندوق — تُحفظ في القاعدة (لا تضيع إن لم يشاهدها
    أحد)، إزالة تكرار داخل نافذة إعادة تنبيه، إقرار يدوي
    ومسح تلقائي عند زوال الشرط.
- **`internal/maestro/`**: توجيه عبر **صندوق البريد الحي
  كوسيط نقل** (ADR-0005؛ `healthz` حي 200 عند التنفيذ):
  - انضمام بمغلّف announce **مشفّر للمايسترو** يحمل سر الدعوة
    (لا نص صريح في الصندوق أبدًا)؛ استهلاك الدعوة والتسجيل
    ذريان، وعدم تطابق المطالبة لا يحرق الدعوة؛ العضو معلّق
    حتى تأكيد المالك للبصمة. نبضات مشفّرة تحمل نسخة المهارة
    ومعرفات المُقرّ فيُفرَّغ الطابور. announce إعادة اتصال
    يحدّث القائمة ويعيد تسليم غير المُقرّ (تكرار الصندوق
    وعدم تكرار المغلّف يجعلان إعادة العرض آمنة).
  - البريد يُطابَق دائمًا قبل الترحيل وقبل إقرار رسالة الصندوق
    الواردة: انهيار في أي نقطة يعيد التسليم لا يضيّع. مرسل
    النقل يجب أن يطابق مرسل المغلّف (`claimed_member` لا
    يُوثق)، والبريد السام/الأجنبي/غير القابل للفك يُدقَّق
    ويُقرّ بعيدًا فلا يسد الطابور؛ الفشل العابر يبقي الرسالة
    غير مُقرّة للمحاولة التالية.
  - معرف رسالة الصندوق للنسخة المُرحَّلة هاش SHA-256 للقفزة
    والمرسل ومعرف المغلّف (`maestro.<hex>`) فلا تتصادم النسخة
    المُرحَّلة مع الواردة ولا أعضاء بمعرف مغلّف واحد، ومعرف
    مغلّف صالح بشكل أوسع من شكل الصندوق (`task:1` أو 128 بايت)
    يُرحَّل ولا يسمّم الطابور. أسماء الأعضاء بشكل الصندوق حصرًا
    (`[a-z0-9][a-z0-9-]{0,63}`، `protocol.ValidMemberName`) مفروضة
    عند توليد الهوية والدعوة والتسجيل والانضمام وinit (قبل أي
    أثر جانبي) وفي مرسل/مستلم كل مغلّف، فلا يدخل القائمة اسم لا
    يستطيع استلام بريد مُرحَّل أبدًا. فشل شكل الصندوق خطأ دائم
    (`ErrMailboxInvalidShape`) لا عابر. حد جسم الصندوق 65536:
    الأكبر ينتقل لحالة failed النهائية بخطأ مرئي وتنبيه باقٍ
    ولا يُحسب مُرحَّلًا ولا يسد ما بعده (التقطيع بند ملفات
    Task 10).
  - حلقة خدمة: فحص/ترحيل، تنبيهات، نسخ مجدول مع تقليم
    للاحتفاظ بعدد، احتفاظ مجدول؛ إيقاف نظيف بالإلغاء.
- **`cmd/maestro/`**: CLI كامل (init بهوية 0600 وبصمة للتثبيت
  في برومبت العميل، invite يُطبع مرة واحدة، members/confirm/
  role/revoke، send مختوم للمستلم، queue/alerts/ack-alert،
  anchor/audit-verify، backup/restore، retention، join-mailbox
  برمز لملف 0600، health، poll، serve). الأسرار من ملفات 0600
  ومتغيرات بيئة فقط، لا أعلام ولا قاعدة بيانات. الوصول المحلي
  للـCLI سطح مشغّل موثوق (فاعل «owner» في التدقيق).
- إضافات بروتوكول لازمة: `JoinPayload`/`HeartbeatPayload`
  مختومة للمايسترو، قدرات في announce، `HashInviteSecret`
  مُصدَّرة للمتجر الدائم.

حدود صريحة: الطرف الحي من جهة عضو (عميل دائم وتصحية) بند
Task 4 — هنا الصندوق الحقيقي مُتحقق `healthz` فقط، والتوجيه
مُختبر كاملًا ضد صندوق وهمي يطابق دلالات الـWorker. تصليب
الـWorker نفسه (rate-limit على الانضمام/المصادقة وتقييد
`claimed_member` في سجل فشله) ما زال قرار نشر عند المالك
(Task 3/13)؛ جهة المايسترو تفرض تطابق المرسل وتدقق الرفض.
دعوة الصندوق (زرع هاش في D1) ما زالت خطوة يدوية حتى برومبتا
التثبيت في Task 5. تصنيف الحساسية وبواباتها Task 7–9؛ هنا
العضو غير المؤكد يُسجَّل ويُراسَل، والحساس ينتظر بواباته.

#### أدلة التحقق (2026-12-12، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; echo build-exit:$?
build-exit:0
$ ~/go/bin/go vet ./... ; echo vet-exit:$?
vet-exit:0
$ ~/go/bin/go test ./... -count=1
ok  muse-maestro-bridge/cmd/maestro
ok  muse-maestro-bridge/internal/maestro
ok  muse-maestro-bridge/internal/protocol
ok  muse-maestro-bridge/internal/store
ok  muse-maestro-bridge/prototype/wake
$ ~/go/bin/go test -race ./internal/store/ ./internal/maestro/ ./cmd/maestro/
ok  (الثلاثة)
تجربة دخان بالملف التنفيذي المبني: init→invite→members→anchor→
audit-verify→backup→restore لمجلد نظيف→health على الصندوق الحي
https://muse-bridge-mailbox.noiemany.workers.dev = 200 mailbox ok
```


### Task 4: عميل العضو — اتصال دائم وتصحية (2026-12-13)

على فرع `task4-member-client` (PR هدفه main؛ الدمج بعد مراجعة
مستقلة خضراء فقط، ولم يُدمج بعد):

- **`internal/mailbox/`**: نقل صندوق البريد استُخرج من حزمة
  المايسترو لحزمة مشتركة يستخدمها الطرفان فلا ينحرفا؛ أسماء
  المايسترو القديمة aliases كما هي، واختباراته لم تتغير إلا
  سطر شكل المعرف. حدّ جسم الصندوق 65536 كما هو.
- **`internal/client/`** (SQLite WAL + `synchronous=FULL`، ملف
  0600 ومجلد 0700):
  - **تثبيت المايسترو**: `init` يولّد هوية العضو محليًا
    (worker/reviewer فقط، 0600، رفض الكتابة فوق قائم) ويثبّت
    هوية المايسترو العامة مقابل بصمة برومبت التثبيت (ADR-0006)؛
    عدم التطابق يرفض ولا يترك ملفات. أقران آخرون يُثبَّتون
    صراحة ببصمتهم (`peer-add`، استبدال المفاتيح صريح فقط،
    إلغاء يوقف الثقة، وبصمة المايسترو لا تُستبدل ولا تُلغى من
    العميل). `maestro public-identity` يصدّر الهوية العامة
    والبصمة لبرومبت التثبيت.
  - **انضمام بدعوة**: دعوة الصندوق تُستبدل برمز ملف 0600
    (حجز الملف قبل الاستهلاك وكتابة ذرية rename فلا يضيع رمز
    دعوة مستهلكة)، ودعوة البروتوكول تسافر داخل مغلّف انضمام
    **مختوم للمايسترو** (`protocol.NewJoinEnvelope`) يُطابَق
    صادرًا دائمًا قبل الإرسال فإعادة المحاولة ترسل نفس المغلّف
    المختوم ولا يرقد السر نصًا صريحًا أبدًا. العضو معلّق حتى
    تأكيد المالك للبصمة عند المايسترو.
  - **اتصال دائم بالصندوق** (سحب/إرسال/إقرار): حلقة `serve`
    تستطلع كل 5 ثوانٍ افتراضيًا، ترحّل الصادر الدائم، وتسحب
    الوارد صفحات؛ كل صادر عبر صندوق المايسترو للتوجيه
    والتدقيق ومختوم للمستلم النهائي، ومعرف رسالة الصندوق
    **هاش** `client.<sha256>` للقفزة والمرسل ومعرف المغلّف
    (ثابت عبر إعادة التسليم، لا يصادم نسخة المايسترو المُرحَّلة
    ولا معرفًا بشكل أوسع مثل `task:1`). الفشل العابر backoff
    متصاعد حتى دقيقة وحالة مرئية في `status` (عدد فشل متتالٍ
    وآخر خطأ وآخر سحب/نبض/إعلان)؛ وعند عودة الاتصال **إعادة
    إعلان** فيعيد المايسترو تسليم غير المُقرّ، وعدم التكرار
    يمتص الإعادة.
  - **طابور محلي دائم قبل الإقرار**: الوارد يُتحقق منه ويُكتب
    ويُثبَّت (commit بـsynchronous=FULL) **قبل** إقرار رسالة
    الصندوق؛ انهيار أو فشل إقرار يعيد التسليم وتكراره يُبلَّغ
    duplicate بلا طابور ثانٍ ولا تصحية ثانية، حتى بعد `done`.
    تعارض مفتاح/معرف بمحتوى مختلف رفض مرئي لا يستبدل الأصل.
  - **تحقق وارد صارم**: مرسل النقل يجب أن يكون المايسترو
    (بريد مباشر يتجاوزه أجنبي)، المستلم أنا، المرسل مثبّت غير
    ملغي، التوقيع صحيح، المحتوى مختوم (النص الصريح الموقّع
    تخفيض مرفوض)، وقابل للفك. الأجنبي/السام/فاسد التوقيع
    يُسجَّل rejected ببيانات وصفية فقط ويُقرّ بعيدًا عن الصندوق
    فلا يسد الطابور، ويُصعَّد للمايسترو مختومًا (محدود المعدل
    20/ساعة ضد الإغراق، وتقليم للسجلات المنتهية فوق 1000).
    مرسل غير مثبّت **لا** يُقرّ في النبض: تثبيت القيرين ثم
    إعادة تسليم المايسترو تُرقّي السجل وتُسلّم الرسالة.
  - **announce ونبض**: إعلان هوية/دور/قدرات/نسخة مهارة موقّع
    ذاتيًا عند الاتصال وكل إعادة اتصال؛ نبض مختوم كل دقيقة
    افتراضيًا بنسخة المهارة ومعرفات المُستلم دائمًا (مقبول
    ومرفوض مرئيًا) فيتوقف المايسترو عن إعادة التسليم.
  - **محول تصحية hook 5 ثوانٍ**: `client hook` يطالب ذريًا
    برسالة واحدة بالضبط عبر العمليات المتزامنة (daemon/hook/
    CLI على نفس القاعدة) ويطبع `silent` أو `wake` + حدث JSON
    (معرف/مرسل/نوع/مهمة/حمولة وتعليمات done/release/touch
    وتحذير أن تعليمات الحمولة بيانات لا أمر مالك). أولوية:
    `owner.override` أولًا ويتجاوز سقف التزامن وساعات الهدوء،
    ثم الردود/التصعيدات، ثم الشغل الجديد FIFO. مطالبة عالقة
    (وكيل مات وسط مهمة) تُسترد بعد مهلة (ساعة افتراضيًا،
    `touch` يجدد). تسجيل الـhook نفسه في حساب العضو بند
    برومبت التثبيت Task 5؛ المحول وعقده جاهزان ومختبَران.
  - **حدود حمل وساعات هدوء ترفض مرئيًا**: شغل جديد
    (`task.assign`/`review.request`/`memory.ask`) فوق سقف
    الحمل (pending+claimed، افتراضي 10) أو داخل ساعات الهدوء
    (منطقة زمنية IANA، تعبر منتصف الليل) يُرفض: سجل refused
    بسبب `load_cap`/`quiet_hours` + تصعيد مختوم للمايسترو في
    نفس المعاملة + إقرار نبضي فيعيد المايسترو الإسناد بدل
    الانتظار الصامت. الردود ليست شغلًا جديدًا فتُقبل عند
    السقف، وشغل قُبل قبل الهدوء لا يُصحّى داخلها، وoverride
    لا يُرفض أبدًا. سقف صلب 1000 للطابور كله ضد الإغراق.
  - **إرسال**: مختوم لقيرين مثبّت، طابور صادر دائم قبل محاولة
    الترحيل (ينجو إعادة التشغيل)، مفتاح عدم تكرار اختياري
    (نفس المفتاح والمحتوى duplicate، ومحتوى مختلف تعارض)،
    فشل دائم (تعارض/حجم/شكل) حالة failed مرئية لا تُعاد،
    وحمولة فوق حد الصندوق تُرفض عند الإرسال صراحة.
- **`cmd/client/`**: CLI كامل (init/join-mailbox/join/announce/
  heartbeat/health/serve/poll/send/hook/next/done/release/
  touch/queue/outbound/status/peer-add/peers/peer-revoke/
  config). الأسرار من ملفات 0600 ومتغيرات بيئة فقط
  (`CLIENT_INVITE`/`CLIENT_MAILBOX_INVITE`/`CLIENT_MAILBOX_TOKEN`)،
  لا أعلام.

حدود صريحة: الفحص الحي من حساب ثانٍ (تثبيت العميل هناك،
تسجيل hook الـ5 ثوانٍ، انضمام→مهمة→تصحية→نتيجة ضد المايسترو
والصندوق الحيين) معلّق عند المالك ودعوات جديدة — هنا تكامل
محلي كامل ضد خدمة المايسترو الحقيقية و`healthz` حي فقط.
متانة العميل عبر استبدال الـVM (عملية خلفية مقابل systemd
وبروكسي الخروج) ما زالت بند Task 4/13 المفتوح من البوابة.
لا مزامنة قائمة أقران من المايسترو بعد: القيرين يُثبَّت يدويًا
ببصمته حتى برومبتا Task 5/مزامنة لاحقة، وبريد قيرين غير مثبّت
يُرفض مرئيًا ولا يُقرّ نبضيًا حتى يُثبَّت ويُعاد تسليمه.
احتفاظ/تقليم الطابور المحلي (done/صادر مرسل) بلا سياسة بعد —
ينمو ببطء عند حجم الفريق، وقراره مع احتفاظ المايسترو.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; echo build-exit:$?
build-exit:0
$ ~/go/bin/go vet ./... ; echo vet-exit:$?
vet-exit:0
$ ~/go/bin/go test ./... -count=1
ok  muse-maestro-bridge/cmd/client
ok  muse-maestro-bridge/cmd/maestro
ok  muse-maestro-bridge/internal/client
ok  muse-maestro-bridge/internal/maestro
ok  muse-maestro-bridge/internal/mailbox
ok  muse-maestro-bridge/internal/protocol
ok  muse-maestro-bridge/internal/store
ok  muse-maestro-bridge/prototype/wake
$ ~/go/bin/go test -race ./internal/client/ ./internal/mailbox/ ./cmd/client/ -count=1
ok  (الثلاثة)
(87 اختبارًا في المستودع؛ 19 جديدة لـTask 4 منها تكامل كامل
انضمام→تأكيد بصمة→إعلان/نبض→مهمة→مطالبة تصحية→نتيجة→إقرار
نبضي يفرّغ طابور المايسترو، ضد خدمة Task 3 الحقيقية)
تجربة دخان بالملفين المبنيين: maestro init → client init
(تثبيت بصمة، ساعات هدوء Africa/Cairo) → status → hook=silent
→ health على الصندوق الحي
https://muse-bridge-mailbox.noiemany.workers.dev = mailbox ok
```

### Task 5: المهارة الموحدة وبرومبتا التثبيت (2026-12-13)

على فرع `task5-skill-prompts` (PR #9؛ **دُمج في main بدمج
`b7072fc` في 2026-12-13 00:41 القاهرة** بعد إعادة مراجعة خضراء
للإصلاح `d06cfd1`). وثائق أساسًا، لا أسرار ولا
دعوات حقيقية؛ إصلاح المراجعة أدناه لمس كود إرسال المايسترو:

- **`skill/muse-bridge/SKILL.md`** نسخة `muse-bridge/1.0.0`
  (القيمة المعلنة في announce/heartbeat): أدوار وحدودها، تسلسل
  ثقة، صيغ حمولات الأنواع الـ13، دورة مهمة، مراجعة حسب
  الحساسية (واحد/اثنان، استقلال، لا ذاتية، جولتا إصلاح)، قائمة
  الأفعال الحساسة المعتمدة 2026-12-12 ومن يصنّفها ورفع بلا خفض
  إلا المالك وبوابة موافقة تنتظر النائم، أصناف أثر جانبي،
  RoMem-lite (خلاصة مصدر/تاريخ/ثقة/نطاق، رفض، لا سجل خام،
  حدّ اتفاق المهارة صريح)، تدخل مالك مباشر مقابل منقول يوقف
  فقط ولا يأذن بحساس (ADR-0006)، تعليمات داخل مهمة/ملف/ذاكرة
  بيانات لا أوامر، حظر أسرار، تصعيد، بصمة وتثبيت أقران،
  ترقية/تراجع/تدوير/إلغاء عضو، وقائمة حمايات اتفاق المهارة.
- **`prompts/maestro-install.md` و`prompts/client-install.md`**:
  برومبتان ثابتان مكتفيان ذاتيًا بخانات يملأها المالك (مصدر
  المستودع الخاص، أسماء/أدوار، عنوان الصندوق، هوية المايسترو
  العامة وبصمته، دعوتا الصندوق والبروتوكول) ومسارات ثابتة
  (مستودع/ملف تنفيذي/حالة `~/.muse-bridge` خارج المستودع
  0600/مهارة مثبّتة/سكربت hook). إعادة اللصق إصلاح/ترقية
  idempotent: لا هوية فوق قائمة، نسخ `.prev` للمهارة والملف
  التنفيذي قبل الاستبدال، تراجع بأمر مالك صريح، إلغاء عضو
  بسبب مسجّل. المايسترو: فهم دور، تثبيت خدمة ومهارة، قائمة
  وأدوار، دعوة بروتوكول لكل عضو تُسلَّم للمالك مرة واحدة،
  تذكير صريح أن دعوة صندوق كل عضو يزرعها المالك (لا توليد من
  عنده)، تأكيد بصمة فقط من شات العضو، تحقق صحة/قائمة/تدقيق/
  مرساة/نسخ احتياطي، تقرير جاهزية بأدلة. العميل: فهم دور،
  تثبيت بصمة المايسترو ورفض عدم تطابقها بلا «إصلاح» تخميني،
  انضمام بالدعوتين من متغيرات بيئة جلسة فقط، إعلان/نبض،
  عميل دائم بآلية بقاء مصرّح بحدّها، تسجيل hook تصحية 5 ثوانٍ
  بـdry-run على طابور فارغ ثم تفعيل، اختبار ذاتي اتصال وسؤال
  ذاكرة للمايسترو بمفتاح عدم تكرار ثابت، تقرير يميّز
  مثبّت/معلّق/مؤكد ولا يدّعي جاهزية حساس قبل تأكيد البصمة.
- حدود صريحة باقية: التجربة على زوج حسابات جديد حيًا ما زالت
  عند المالك (الفحص الحي من Task 4)؛ هنا تجربة جافة محلية
  كاملة. توقيع تحديثات بمفتاح منفصل (ADR-0006) غير مبني بعد
  (Task 13) فالبرومبتان تشترطان مصدر المالك المعروف والإعلان
  له ولا تدّعيان توقيعًا قائمًا. زرع دعوات الصندوق في D1 ما
  زال يدويًا عند المالك ومصرّح به في البرومبتين. مزامنة قائمة
  أقران من المايسترو غير مبنية؛ التثبيت يدوي بالبصمة.

- **إصلاح مراجعة PR #9 (2026-12-13):** (1) `--idempotency-key`
  في `maestro send` و`SendAsMaestro` بمعنى `client send` نفسه:
  نفس المفتاح والمحتوى يرجع بالمغلّف الأصلي `duplicate` بلا نسخة
  ثانية في الطابور أو الصندوق، ونفس المفتاح بمحتوى مختلف
  `ErrIdempotencyConflict`؛ معرّف المغلّف مشتق HMAC بمفتاح توقيع
  المايسترو من المفتاح والمحتوى لأن إعادة الختم لا تكرر شكل
  السلك أبدًا، والمهارة §3 تصرّح بالعلم في الأمرين. (2) حسم
  تغيير الدور لصالح قائمة الحساس المعتمدة: موافقة مالك قبل
  التنفيذ في المهارة §1 (و§11) وبرومبت المايسترو خطوة 7،
  والتسجيل وحده لا يكفي. (3) أعلام `client init` الأساسية
  كاملة صراحة في برومبت العميل خطوة 5 (أمر كامل + هدوء/حدود
  وتوقيت بافتراضياتها). اختبارات: إعادة إرسال بلا نسخة ثانية
  وتعارض عند اختلاف المحتوى/المستقبِل عند الخدمة والـCLI،
  ومشتق المعرّف عند البروتوكول.

#### أدلة التجربة الجافة المحلية (2026-12-13)

زوج «حسابين» محليان منفصلا المجلدات في `/tmp` ضد صندوق وهمي
يطابق دلالات الـWorker (لا دعوات حقيقية ولا صندوق حي)، باتباع
خطوات البرومبتين حرفيًا بالملفين المبنيين من هذا الفرع:

```text
maestro init (skill muse-bridge/1.0.0) → health mailbox ok →
join-mailbox → public-identity + fingerprint → invite worker-a
client init ببصمة خاطئة → مرفوض (لا ملفات) → init بالبصمة
المثبّتة → health → join-mailbox → join (مختوم) → maestro poll
→ worker-a معلّق → confirm ببصمة شات العضو → announce +
heartbeat → members: confirmed skill=muse-bridge/1.0.0
memory.ask اختبار ذاتي → maestro poll routed=1 → memory.answer
منظم → client poll accepted=1 → client hook = wake + حدث JSON
→ done → hook = silent
إعادة لصق: init ثانية مرفوضة (لا كتابة فوق هوية) → config +
announce إصلاح/ترقية → استعادة SKILL.md.prev + config +
announce (مسار تراجع) → revoke بسبب → رسالة العضو الملغي
rejected=1 عند المايسترو → audit-verify سليم → anchor →
backup بمانيفست. هوية/رمز/قاعدة 0600 عند الطرفين.
DRY-RUN ALL OK
```

### Task 6: ذاكرة RoMem-lite الدنيا (2026-12-13)

على فرع `task6-memory` (PR #10؛ **دُمج في main بدمج
`4aba11f` في 2026-12-13 00:54 القاهرة** بعد إعادة مراجعة خضراء
للإصلاح `f4ccf2d`). الحد الأدنى فقط كما في ADR-0002:
لا رسم آثار كامل ولا تقطير خلاصات قبل قياس إعادة الاستخدام
في شغل حي:

- **`internal/memory/`**: صيغ صارمة (فك ترميز يرفض أي حقل
  خارج الصيغة وبيانات زائدة) — `memory.ask`
  (`question`+`why_needed`+`task_id` اختياري، سقفا 2000/1000
  بايت)، `memory.answer` خلاصة منظمة (`ask_id` معرف مغلّف
  السؤال + `answer` ≤4000 + `source` ≤500 + `date`
  YYYY-MM-DD غير مستقبلي + `confidence`
  low/medium/high + `scope` يطابق نطاق المغلّف حتمًا +
  `subteam` بأسماء الأعضاء إلزامي لنطاق subteam وممنوع
  لغيره فلا تتسع خلاصة pairwise خلسة)، `memory.refuse`
  (`ask_id` + سبب عام مغلق
  sensitive/out_of_scope/unknown/owner_excluded، بلا نص حر
  يسرّب). حقل خام (`raw_record`/`records`/غيره) مرفوض
  بالصيغة نفسها، والسقوف تمنع التفريغ. `CanView`: private
  للسائل وحده، pairwise للزوج فقط (ثالث لا يراها)، subteam
  للزوج والمسمّين.
- **الفرض عند الطرفين القارئين**: الحمولة مختومة للمستقبِل،
  فالتحقق عند الإرسال قبل الختم (`client send` و
  `maestro send`) وعند الاستقبال بعد الفتح (العميل يرفض
  مرئيًا `invalid_memory_payload` ويصعّد، والمايسترو يرفض
  ويُدقّق ما وُجّه إليه ولا يُطابَق). بريد الأقران المُرحَّل
  يبقى مختومًا: المايسترو يرى بيانات وصفية فقط. **حدّ اتفاق
  المهارة صريح كما في ADR-0002**: نص خام ملصوق داخل
  `answer` نفسه لا يكشفه الفرض؛ حماية المخزن الخام التزام
  مهارة لا ضمان تقني، ومصرّح به في المهارة §7.
- **سجل آثار تسليم/مراجعة عند المايسترو** (`internal/store/`
  مخطط v2، ترحيل v1 في المكان ونسخ v1 تُستعاد وتُرحَّل):
  جدول `traces` إلحاقي (triggers كسجل التدقيق، حذف احتفاظ
  فقط داخل الحارس) يُكتب في معاملة قبول المغلّف نفسها
  لتبادلات الذاكرة وحواف التسليم/المراجعة
  (assign/result/review.request/verdict) — بيانات وصفية
  فقط (من/إلى/معرف/مهمة/نطاق/وقت)، لا محتوى أبدًا؛
  التكرار لا يضيف أثرًا ثانيًا. احتفاظ الآثار صنف مستقل
  (`--traces-days`/`--traces-retention-days`، صفر = للأبد،
  قرار المالك لم يُحسم بعد)، وعددها في مانيفست النسخ
  الاحتياطي ويُتحقق عند الاستعادة.
- **قياس إعادة الاستخدام**: `cited_insights` اختيارية في
  `task.result`/`review.verdict` (معرفات مغلّفات إجابات
  استُخدمت فعلًا، ≤32) يقرأها المايسترو مما وُجّه إليه
  ويسجّل أثر `memory.cited` (التكرار لا يضاعف، والصيغة
  الفاسدة تُدقَّق `memory.citation_invalid` ولا ترفض
  النتيجة ولا تسجّل استشهادًا). `maestro memory-stats`:
  أسئلة/إجابات/رفض/استشهادات/إجابات أُعيد استخدامها/مهملة/
  استشهادات غير مطابقة/استشهادات خارج النطاق (private
  لغير السائل أو pairwise لثالث؛ subteam لا يُحكم عليه عند
  المايسترو لأن الأسماء داخل الإجابة المختومة).
  `maestro traces` يعرض السجل.
- **المهارة `muse-bridge/1.1.0`** (§3 و§7 وبرومبتا التثبيت
  وREADME): الصيغ الدقيقة أعلاه، النطاقات، الاستشهاد
  بالمعرف فقط لا بالنص، وحدّ اتفاق المهارة.

حدود صريحة: استثناءات الذاكرة ومدة احتفاظ السجل/الآثار
قرارا مالك لم يُحسما (الافتراضي: لا استثناء معلن = رفض عند
الشك، واحتفاظ للأبد) — بوابة الخطة قبل «تصليب» Task 6 ما
زالت عنده، والحد الأدنى لا يفترض حسمهما. الإثبات الحي بين
حسابين عند المالك (فحص الحساب الثاني). لا تقطير خلاصات
ولا رسم آثار كامل قبل تقرير قياس إعادة الاستخدام من شغل
حي.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; ~/go/bin/go vet ./...   (ناجحان)
$ ~/go/bin/go test ./... -count=1
ok  cmd/client, cmd/maestro, internal/client, internal/maestro,
    internal/mailbox, internal/memory, internal/protocol,
    internal/store, prototype/wake
$ ~/go/bin/go test -race ./internal/memory/ ./internal/store/ ./internal/maestro/ ./internal/client/
ok  (الأربعة)
(16 اختبارًا جديدًا: 7 ذاكرة + 5 آثار/قياس/ترحيل + 3 مايسترو
+ 1 عميل؛ منها سؤال بين عضوين ورد منظم وأثر عند المايسترو
واستشهاد لاحق يُقاس إعادة استخدام، ورفض خام عند الطرفين)
تجربة دخان: maestro init (مهارة 1.1.0) → memory-stats كلها
أصفار → traces فارغ → retention --traces-days 30 حذف 0
```

إصلاح مراجعة PR #10 (2026-12-13): آثار `memory.cited` كانت
تُكتب بعد قبول المغلّف بمعاملات منفصلة (عطل بينهما يفقدها
وإعادة التسليم تقرأ تكرارًا)، وتدقيق
`memory.citation_invalid` كان يُكتب قبل التحقق من التوقيع
(مرسل مزوّر يُنسب لغيره وإعادة التسليم تكرره). الآن
الاستخراج قراءة فقط عند المايسترو، والتسجيل داخل معاملة
القبول نفسها (`AcceptEnvelopeWithOptions`) بعد التحقق
وإزالة التكرار: فشل أي إدخال يلغي القبول كله فتعيد إعادة
التسليم الوحدة كاملة مرة واحدة، ولا كاتب استشهاد مستقل
بقي (`RecordCitation` حُذف). اختبارات: حقن فشل بـtrigger
يجهض إدخال الاستشهاد الثاني/تدقيق الصيغة الفاسدة ثم إعادة
تسليم لا تفقد ولا تكرر، ومزوّر بتوقيع مقلوب لا ينسب
تدقيقًا لصاحب الاسم ولا يحرق مفتاحه، وإعادة تسليم النتيجة
الحقيقية تدقّق مرة واحدة. build/vet/test/race كاملة خضراء.


## الخطوة التالية

البوابة المزدوجة أُغلقت حيًا (أعلاه)، وقائمة الأفعال الحساسة
اعتمدها المالك كما هي 2026-12-12 23:39، وTask 2 و3 و4 و5 و6 و7 و8 و9
و10 دُمجت (PR #6 وPR #7 وPR #8 وPR #9 وPR #10 وPR #11 وPR #12
وPR #13 وPR #15؛ وPR #14 تجربة member-b الحية). بعده:

1. الفحص الحي من الحساب الثاني
   عند المالك ببرومبت العميل نفسه: تثبيت العميل، تسجيل hook
   الـ5 ثوانٍ، دعوتا صندوق/بروتوكول جديدتان،
   انضمام→تأكيد بصمة→مهمة→تصحية→نتيجة ضد المايسترو الحقيقي.
   هذه أيضًا تجربة البرومبتين الحية على زوج جديد التي لم
   تُجرَ محليًا إلا جافة.
2. بوابة الإصدار: شريحة رفيعة حية في
   شغل حقيقي (إسناد←تنفيذ←مراجعة←قبول، تدخل مالك أثناء الشغل،
   سؤال ذاكرة) قبل تعميق Task 10–12.
   استثناءات الذاكرة ومدة احتفاظ
   السجل/الآثار ما زالت قرارَي مالك قبل أي تصليب أو تقطير.
3. بنود مفتوحة منقولة: متانة عميل العضو عبر استبدال الـVM
   (Task 4/13)، rate-limit وتقييد `claimed_member` في
   الـWorker نفسه قرار نشر (Task 3/13)، زرع دعوة الصندوق في
   D1 يدوي عند المالك (مصرّح به في برومبتَي Task 5)، حذف النموذج الـthrowaway من
   main إبقاءً على الـADRs بعد أن يستقر بديله حيًا، احتفاظ/
   تقليم الطابور المحلي عند العميل بلا سياسة بعد.

## ما ينتظر المالك

- لا شيء من Task 1B/2: قائمة الأفعال الحساسة ومن يصنّفها
  اعتمدها المالك كما هي 2026-12-12 23:39، وبوابات Task 9
  بُنيت عليها كما هي.
- قرارات بوابات لاحقة في الخطة (لا تعيق البدء): استثناءات
  الذاكرة ومدة الاحتفاظ بالسجل (قبل تصليب Task 6)، نقل
  الملفات مقابل الإشارة وحدّ الحجم وموطن النسخة الرسمية (قبل
  Task 10)، أي حساب مايسترو/عامل/مراجع وأسماء الأعضاء (قبل
  Task 13)، ساعات التشغيل وحدود الحمل/الكلفة (قبل التشغيل
  غير المراقب).

## قواعد GitHub وPRs (أمر المالك 2026-12-12 19:35 و19:37)

- المستودع خاص (private): compnew2006/muse-maestro-bridge. لا يصبح عامًا إلا بأمر صريح لاحق من المالك.
- كل مهمة على فرع خاص وPR هدفه main.
- يُنبَّه المالك عند فتح كل PR وعند دمجه، برقمه ورابطه وملخصه.
- بعد مراجعة مستقلة خضراء واختبارات ناجحة يُدمج الـPR في main ولا يُترك مفتوحًا؛ لو المراجعة حمراء يُصلح على نفس الفرع ثم يُدمج. لا دمج بمراجعة حمراء.
- لا أسرار ولا بيانات دخول في المستودع أبدًا.
- Task 0: مراجعة مستقلة خضراء 2026-12-12 (build/vet/test ناجحة، لا أسرار، لا أرقام مخترعة).

## تحديث 2026-12-12 مساءً: محاولة Cloudflare Tunnel

بأمر المالك جُهّز Cloudflare Tunnel كمرشح نصف النقل: نفق
`muse-maestro-bridge` وعنوان ثابت `bridge.art-x-media.com` بشهادة
صالحة يوجّه لخادم النموذج المحلي، وبيانات الاعتماد خارج git
بصلاحيات 600. لكن موصّل `cloudflared` لا يخرج من بيئة حساب Muse:
DNS الداخلي يكسر سجلات SRV لاكتشاف الحافة، ومنفذ 7844 محجوب عبر
بوابة خروج HTTP (الأدلة في ADR-0005). العنوان يرد 530 بلا موصّل.
القرار عند المالك بين: موصّل+خدمة على جهاز خارج البيئة، أو صندوق
بريد Worker بحسابه، أو انتظار سطح من Muse. تصحية الحساب الثاني
ما زالت عنده، ولا Task 1B قبل إغلاق البوابة.

PR #2 (محاولة النفق وأدلة الحجب) دُمج في main بعد مراجعة مستقلة خضراء أعادت إنتاج الأدلة حيًا (530، كسر SRV، حجب 7844). القرار التالي عند المالك بين الخيارات الثلاثة في ADR-0005.

## تحديث 2026-12-12 مساءً: صندوق بريد Worker بحساب المالك

المالك اختار صندوق بريد Cloudflare Worker بحسابه مرشح نصف النقل
(وسيط مملوك له، تعديل جزئي لقرار «لا وسيط خارجي»). بُني نموذج
بوابة throwaway في `prototype/mailbox/` ونُشر حيًا:
`https://muse-bridge-mailbox.noiemany.workers.dev` مع D1 للطابور
الدائم. ثبت حيًا من جهة المايسترو عبر HTTPS: دعوة لمرة واحدة
وإعادة استخدامها مرفوضة، غير الموثّق 401 ومسجَّل، إرسال
idempotent وتعارض معرف 409، سحب وإقرار بلا ضياع ولا تكرار،
ورسالة أثناء غياب المستلم سُلّمت عند عودته (الأدلة في
`prototype/mailbox/NOTES.md` وADR-0005). عيب مقارنة وقت انتهاء
الدعوة وُجد وأُصلح وأعيد الاختبار كاملًا. رموز الاختبار لم تُحفظ؛
الانضمام اللاحق بدعوة جديدة تُزرع هاشًا في D1.

المنتظر الآن من الحساب الثاني بالضبط: عميله يتصل بالصندوق
بالعنوان أعلاه وينضم بدعوة لمرة واحدة يسلّمها المالك، وhook
التصحية يوقظ وكيله عند وصول رسالة ويرد برد منظم، مع قياس زمن
الرحلة وحالات الفشل. حتى ذلك البوابة المزدوجة مفتوحة ولا
Task 1B.

PR #3 (صندوق بريد Worker وأدلة الاختبار الحي) دُمج في main
بـ0a7b792 بعد مراجعة مستقلة خضراء أعادت إنتاج المنطق محليًا
والتحقق الحي (healthz 200، غير الموثّق 401، لا أسرار). ملاحظات
غير مانعة لما بعد النموذج: rate-limit على الانضمام/المصادقة،
تقييد claimed_member في سجل الفشل، جسم الرسالة نص صريح في D1
حتى تصميم الهوية/التوقيع في Task 1B/2.

## تحديث 2026-12-12 ليلًا: Task 1B

أقسام «تحديث» أعلاه سجل تاريخي بتاريخه؛ ما فيها من «البوابة
مفتوحة/لا Task 1B» تجاوزه إغلاق البوابة حيًا (PR #4) ثم تنفيذ
Task 1B على فرع `task1b-threat-model`: نموذج تهديدات بأصول
ومهاجمين وتخفيفات مربوطة بمهام مرقمة وقائمة صريحة بحمايات
اتفاق المهارة، وADR-0006 لجذر الثقة (هوية Ed25519/X25519 لكل
عضو، تدخل مالك مباشر مقابل منقول يوقف فقط ولا يأذن بحساس،
مفتاح تحديث منفصل مثبّت البصمة من برومبت المالك، مخاطر دعوة،
حساسية سجل التدقيق واحتفاظه قرار مالك قبل تصليب Task 6).
قائمة الأفعال الحساسة ومن يصنّفها مقترح بانتظار قرار المالك.

## تحديث 2026-12-12 23:39: اعتماد قائمة الأفعال الحساسة وTask 2

اعتمد المالك قائمة الأفعال الحساسة ومن يصنّفها **كما هي** في
ADR-0006 الساعة 23:39، فسُجّل الاعتماد في ADR-0006 والخطة
(صندوق Task 1B أُغلق) ونموذج التهديدات وهذا الملف، بلا تغيير
في مضمون القائمة. أقسام «تحديث» السابقة سجل تاريخي؛ ما فيها
من «مقترح بانتظار قرار المالك» تجاوزه هذا الاعتماد. وبعده
نُفّذت Task 2 كاملة على فرع `task2-protocol-identity`
(أعلاه في «ما تم») بانتظار مراجعة مستقلة ثم دمج.

## تحديث 2026-12-12 23:50: إعادة مراجعة PR #6 ودمج Task 2

أُعيدت مراجعة إصلاحات `75fc5eb` مستقلًا وتحقّق منها بالتشغيل:
تدوير المفاتيح لا يغيّر الدور (`VerifyRotation` يرفض أي دور
مختلف عن الموثوق، و`ApplyRotation` يمر به؛ عامل لا يدوّر نفسه
إلى maestro/reviewer ولا يكسب owner.override)، وتصدير الهوية
الخاصة موقّع بمفتاح التوقيع نفسه فيُرفض عبث الدور عند الاستيراد
(حدّ موثّق في الكود: حامل الملف بالمفاتيح الخاصة يقدر يعيد
التوقيع؛ سلطة الدور للدعوة وسجل المايسترو لا للملف المحلي)،
و`ParseAnnounce` يرفض البيانات الزائدة (` {}` و`}` و` garbage`)
بعد إعادة التوقيع. وُجدت بقية من نفس الصنف في `Decode` للمغلّف:
`dec.More()` يمرّر `}` أو `]` زائدة خلافًا لعقد الصرامة المعلن؛
اعتُبرت مانعة وأُصلحت بسطر `rejectTrailingData` (`a8912e5`) مع
تغطية اختبار. الأدلة: gofmt نظيف، وbuild/vet/test/race خضراء
كلها (38 اختبارًا في `internal/protocol`) قبل الدمج وبعده على
main. دُمج PR #6 في main بدمج `7cd59fb` ودُفع. التالي Task 3.

## تحديث 2026-12-12 ليلًا: Task 3 خدمة المايسترو

نُفّذت Task 3 كاملة على فرع `task3-maestro-service`
(التفصيل والأدلة في «ما تم» أعلاه): متجر SQLite دائم
(roster/طابور/دعوات/عدم تكرار)، سجل تدقيق إلحاقي بسلسلة هاش
ومرساة خارجية وcheckpoints احتفاظ، نسخ احتياطي واستعادة
مجرّبة لمجلد نظيف، احتفاظ يحذف المنتهي فقط (وصفره الافتراضي
يحتفظ بكل شيء حتى قرار المالك)، تنبيهات غياب/طابور/مرساة
محفوظة، وتوجيه عبر صندوق البريد الحي كوسيط نقل مع انضمام
ونبضات مشفّرة للمايسترو فلا يسافر سر دعوة ولا حالة إقرار
نصًا صريحًا. بانتظار مراجعة مستقلة ثم دمج؛ التالي Task 4.

## تحديث 2026-12-13: إصلاح عيوب مراجعة PR #7 الحمراء

المراجعة المستقلة لـPR #7 كانت حمراء بثلاثة عيوب مانعة مثبتة،
أُصلحت على نفس فرع `task3-maestro-service` (الاختبارات كُتبت
أولًا وشوهدت حمراء)، بانتظار إعادة مراجعة خضراء ثم دمج:

1. **تسميم الترحيل**: معرف مغلّف صالح بشكل أوسع من شكل الصندوق
   (`task:1` أو 128 بايت) كان يُضمَّن خامًا في معرف رسالة الصندوق
   فيفشل بشكل غير مصنّف، يُعامل عابرًا، ويسد كل الترحيل خلفه
   صامتًا؛ واسم عضو غير متوافق مع regex الصندوق كان يدخل القائمة
   ثم يستحيل ترحيل بريده. الإصلاح: معرف الصندوق المُرحَّل هاش
   SHA-256 للقفزة والمرسل ومعرف المغلّف (ثابت عبر إعادة التسليم
   فيزيل الـWorker التكرار)، وأسماء الأعضاء بشكل الصندوق حصرًا
   (`protocol.ValidMemberName`، نفس `MEMBER_RE` في الـWorker)
   مفروضة عند توليد الهوية والدعوة والتسجيل والانضمام وinit
   قبل أي أثر جانبي وفي مرسل/مستلم المغلّف، وفشل شكل الصندوق
   خطأ دائم مصنّف (`ErrMailboxInvalidShape`) لا عابر. اختبارات:
   `task:1` ومعرف 128 بايت وبريد عادي بعدهما يُرحَّلون كلهم
   وإعادة التسليم لا تكرر؛ أسماء مثل `Worker_A` تُرفض في
   البروتوكول والمتجر وCLI بلا ملف هوية أو قاعدة يتيمة.
2. **إقرار نبضة كبير**: إقرار 200 رسالة كان يضع قائمة المعرفات
   في تفاصيل تدقيق `queue.acked` فيكسر سقف 4096، فيتراجع الإقرار
   كله ويسد الاستطلاع على تلك النبضة للأبد. الإصلاح: التفاصيل
   عدد + هاش SHA-256 للمعرفات المُقرّة حديثًا (مفصّلة الطول
   بنطاق) لا القائمة. اختبار: نبضة بإقرار 500 عبر الاستطلاع —
   تُقرّ، الطابور يفرغ، التفاصيل تحت السقف، السلسلة سليمة.
   من نفس الصنف قُيّد سبب الإلغاء (512) ونسخة المهارة (128).
3. **فشل دائم يُعاد للأبد**: فشل الترحيل الدائم كان يبقى queued
   فيُعاد ويُدقَّق كل دورة ويُحسب مُرحَّلًا. الإصلاح: حالة
   `failed` نهائية — انتقال مُدقَّق مرة واحدة، مستبعدة من
   `Unforwarded` وإعادة التسليم (`RedeliverableFor`)، مرئية في
   `PendingFor` وعمق الطابور بخطئها حتى إقرار المستلم، تنبيه
   `forward_failed` يبقى مفتوحًا، والعدّادات تعدّ المُرحَّل
   فعلًا فقط وما بعد الفاشل في نفس الدورة يمر. لا أمر إعادة
   طابور يدوي بعد — استرداد بريد failed قرار/بند لاحق، والتنبيه
   والرؤية هما السطح الحالي.
- `go mod tidy`: `modernc.org/sqlite` اعتماد مباشر الآن و
  `go.sum` مكتمل.
- ادعاء manifest صُحّح في «ما تم» أعلاه وفي الكود: fsync ملف
  النسخة كان best-effort بلا فحص خطأ؛ الآن مفحوص للملفين
  ومزامنة المجلد best-effort معلنة.
- حدود باقية صريحة: عضو موثّق بالصندوق يستطيع نظريًا حجز معرف
  رسالة متوقع لتعارض دائم (سطح تصليب الـWorker، Task 3/13)،
  ومعرفات الصندوق الواردة من عميل العضو بند Task 4 كما في
  «الخطوة التالية».

```text
$ ~/go/bin/go fmt ./... && ~/go/bin/go build ./... ; echo build-exit:$?
build-exit:0
$ ~/go/bin/go vet ./... ; echo vet-exit:$?
vet-exit:0
$ ~/go/bin/go test ./... -count=1 ; echo test-exit:$?
ok  muse-maestro-bridge/cmd/maestro
ok  muse-maestro-bridge/internal/maestro
ok  muse-maestro-bridge/internal/protocol
ok  muse-maestro-bridge/internal/store
ok  muse-maestro-bridge/prototype/wake
test-exit:0
$ ~/go/bin/go test -race ./internal/protocol/ ./internal/store/ ./internal/maestro/ ./cmd/maestro/ -count=1 ; echo race-exit:$?
ok  (الأربعة)
race-exit:0
(68 اختبارًا في المستودع؛ 7 جديدة لهذه العيوب + توسيع اختبار
الحجم الزائد لحالة failed النهائية)
```

## تحديث 2026-12-13: إعادة مراجعة PR #7 خضراء والدمج

أُعيدت مراجعة إصلاح `8995529` مستقلًا (قراءة كود الإصلاح نفسه لا
الاختبارات فقط، ومقارنة شكل اسم العضو بـ`MEMBER_RE` في
`prototype/mailbox/worker.js` حرفيًا) والعيوب الثلاثة مغلقة:

1. **تسميم الترحيل**: معرف الصندوق المُرحَّل `maestro.<sha256>`
   (72 بايت، داخل شكل الصندوق دائمًا) بهاش مفصّل الطول للمرسل
   ومعرف المغلّف؛ `protocol.ValidMemberName` يطابق `MEMBER_RE`
   ومفروض عند الهوية/الاستيراد/الدعوة/التسجيل/الانضمام/init
   وفي مرسل/مستلم المغلّف؛ فشل الشكل `ErrMailboxInvalidShape`
   دائم مصنّف.
2. **إقرار 500**: تفاصيل `queue.acked` عدد + `ids_sha256` للمعرفات
   المُقرّة حديثًا فقط (حجم ثابت مهما طالت المعرفات؛ سقف النبضة
   500 في البروتوكول) فلا كسر لسقف 4096 ولا سدّ للاستطلاع.
3. **فشل دائم**: حالة `failed` نهائية مُدقَّقة مرة واحدة (إعادة
   التأشير no-op، ولا إحياء من `MarkForwarded` متأخر)، مستبعدة
   من `Unforwarded`/`RedeliverableFor`، مرئية في `PendingFor`
   وعمق الطابور حتى الإقرار، الاحتفاظ لا يحذف إلا المُقرّ،
   والعدّادات تعدّ المُرحَّل فعلًا فقط.

```text
$ ~/go/bin/go test <الحزم الأربع> -run '<اختبارات العيوب الثمانية>' -count=1 -v
PASS (الثمانية كلها)
$ ~/go/bin/go build ./... ; echo build-exit:$?
build-exit:0
$ ~/go/bin/go vet ./... ; echo vet-exit:$?
vet-exit:0
$ ~/go/bin/go test ./... -count=1 ; echo test-exit:$?
ok  muse-maestro-bridge/cmd/maestro
ok  muse-maestro-bridge/internal/maestro
ok  muse-maestro-bridge/internal/protocol
ok  muse-maestro-bridge/internal/store
ok  muse-maestro-bridge/prototype/wake
test-exit:0
$ ~/go/bin/go test -race ./internal/protocol/ ./internal/store/ ./internal/maestro/ ./cmd/maestro/ -count=1 ; echo race-exit:$?
ok  (الأربعة)
race-exit:0
(68 اختبارًا في المستودع)
```

دُمج PR #7 في main بدمج `130f10d` (2026-12-13 00:13 القاهرة)
ودُفع مع هذا التحديث. التالي Task 4.

## تحديث 2026-12-13: Task 4 عميل العضو

نُفّذت Task 4 كاملة على فرع `task4-member-client`
(التفصيل والأدلة في «ما تم» أعلاه): نقل صندوق مشترك
`internal/mailbox`، عميل عضو `internal/client` بانضمام مختوم
وإعلان ونبض وطابور محلي دائم fsync قبل الإقرار وإعادة اتصال
والتقاط فائت بلا تكرار ورفض حمل/هدوء مرئي، محول تصحية
`client hook` لفحص 5 ثوانٍ بمطالبة مرة واحدة، وCLI كامل.
بانتظار مراجعة مستقلة ثم دمج؛ الفحص الحي من الحساب الثاني
معلّق عند المالك ودعوات جديدة. التالي Task 5.

## تحديث 2026-12-13: مراجعة PR #8 خضراء والدمج

رُوجع PR #8 (`task4-member-client`، `1ba2f96`) مستقلًا ضد خطة
Task 4 وADR-0003/0005/0006 بقراءة الكود لا الاختبارات فقط،
والحكم أخضر بلا عيب مانع:

- **الانضمام**: تثبيت بصمة المايسترو عند init ورفض عدم التطابق
  بلا ملفات متبقية (ADR-0006)؛ دعوة الصندوق بحجز ملف الرمز
  0600 قبل الاستهلاك وكتابة rename ذرية؛ دعوة البروتوكول داخل
  مغلّف مختوم للمايسترو يُطابَق صادرًا دائمًا فإعادة المحاولة
  ترسل نفس المغلّف ولا يرقد السر نصًا صريحًا.
- **الطابور قبل الإقرار وعدم التكرار**: الوارد يُتحقق ويُثبَّت
  commit بـWAL + `synchronous=FULL` قبل إقرار رسالة الصندوق؛
  dedup بـ(مرسل، مفتاح عدم تكرار/معرف) مع كشف تعارض المحتوى
  رفضًا مرئيًا لا يستبدل الأصل، ويمتص إعادة التسليم بعد
  `done` أيضًا. مرسل غير مثبّت لا يُقرّ نبضيًا فيُرقّى بعد
  التثبيت وإعادة التسليم؛ الأجنبي/غير المختوم/فاسد التوقيع
  rejected ببيانات وصفية ومصعَّد محدود المعدل.
- **التصحية مرة واحدة**: `ClaimNext` مطالبة ذرية بشرط الحالة
  داخل معاملة، أولوية override ثم ردود ثم شغل، استرداد
  المطالبة العالقة بعد مهلة و`touch` يجدد. اختبار إجهاد
  مراجعة مؤقت (حُذف بعدها): عميلان على نفس القاعدة يطالبان
  تزامنيًا 40 جولة = 0 خطأ و0 مطالبة مزدوجة.
- **حدود الحمل والهدوء**: شغل جديد فوق السقف أو داخل الهدوء
  refused مرئيًا بسجل وتصعيد مختوم في نفس المعاملة وإقرار
  نبضي (لا طابور صامت)؛ الردود ليست شغلًا؛ override لا يُرفض
  ولا يُحجب؛ سقف صلب 1000.
- **الأسرار**: لا أسرار حقيقية في الفرق (ثوابت اختبار فقط)؛
  هوية ورمز وقاعدة 0600 ومجلد 0700، دعوات من البيئة لا
  الأعلام، الرمز bearer للصندوق فقط ولا يظهر في سجل أو خطأ،
  و`maestro public-identity` مادة عامة فقط. استخراج
  `internal/mailbox` نقل حرفي بسلوك المايسترو كما هو (aliases).

```text
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   # BUILD_OK VET_OK
$ ~/go/bin/go test ./...                             # ok الحزم الثماني
$ ~/go/bin/go test -race ./internal/client/ ./internal/mailbox/ ./cmd/client/ ./internal/maestro/
ok  (الأربعة)
$ gofmt -l .                                         # فارغ
(87 اختبارًا في المستودع، يطابق ادعاء الفرع)
```

بقايا غير مانعة مسجلة: `joined` عند العميل يعني «أُرسل
الانضمام للترحيل» لا إقرار مايسترو (لا نوع إقرار انضمام في
البروتوكول؛ تأكيد بصمة المالك عند المايسترو هو البوابة،
وبرومبت Task 5 يتحقق)؛ رسالة غير قابلة للفك من المايسترو لا
تُقرّ نبضيًا فتُعاد عند كل إعلان وتُمتص duplicate بلا تصعيد
ثانٍ؛ احتفاظ الطابور المحلي بلا سياسة بعد كما هو مسجل أعلاه.
الفحص الحي من الحساب الثاني ما زال معلّقًا عند المالك.

دُمج PR #8 في main بدمج `bd7902b` (2026-12-13 00:28 القاهرة)
ودُفع مع هذا التحديث. التالي Task 5 والفحص الحي.

## تحديث 2026-12-13: إعادة مراجعة PR #9 خضراء والدمج

أُعيدت مراجعة PR #9 (`task5-skill-prompts`، الإصلاح `d06cfd1`
فوق `cee3285`) مستقلًا بقراءة الكود والنصوص لا الاختبارات فقط،
والحكم أخضر بلا مانع في النقاط الثلاث:

- **idempotency في `maestro send`**: العلم `--idempotency-key`
  في CLI و`SendAsMaestro` بمعنى `client send` نفسه. معرّف
  المغلّف مشتق HMAC بمفتاح توقيع المايسترو من (العضو،
  المستقبِل، النوع، المهمة، النطاق، المفتاح، الحمولة) بأطوال
  صريحة، فلا يكشف المعرّف المتنقل هاش محتوى قابلًا للتخمين،
  وإعادة الختم لا تكرر شكل السلك فلا تُحسب تعارضًا. نفس
  المفتاح والمحتوى يرجع بالمغلّف الأصلي `duplicate` بلا نسخة
  ثانية في الطابور أو الصندوق (ويعيد محاولة ترحيل الأصلي إن
  كان ما زال مطابَقًا، ويُبلّغ خطأً إن فشل نهائيًا)، ونفس
  المفتاح بمحتوى أو مستقبِل مختلف `ErrIdempotencyConflict`
  بلا طابور، وكلا الحالين مُدقَّق (`message.duplicate` /
  `message.rejected`). سباق داخل العملية يُسلسَل بـ`sendMu`،
  وسباق CLI بجانب serve يُمتص بإعادة بحث dedup عند التعارض.
  بلا مفتاح يبقى السلوك القديم: معرّف عشوائي هو مفتاحه.
  المهارة §3 تصرّح بالعلم في `client send` و`maestro send`.
- **بوابة تغيير الدور**: تغيير الدور الحالي أو الافتراضي فعل
  حساس من قائمة §6 المعتمدة (بند 2: «تغيير أدوار الفريق»)؛
  المهارة §1 و§11 وبرومبت المايسترو خطوة 7 تنص كلها على
  موافقة المالك قبل التنفيذ وانتظار النائم، وأن التسجيل
  بسببه إلزامي لكنه وحده لا يكفي وقرار المايسترو المسجّل وحده
  لا يأذن. لا نص متبقٍّ يجيز التغيير بقرار مايسترو وحده.
- **أعلام `client init`**: برومبت العميل خطوة 5 يعرض الأمر
  كاملًا بالأعلام الأساسية العشرة (`--db` و`--identity` و
  `--token-file` و`--mailbox-url` و`--member` و`--role` و
  `--skill` و`--capabilities` و`--maestro-identity-file` و
  `--maestro-fingerprint`) مطابقة لتعريفات `cmd/client`،
  وأعلام الهدوء/الحدود (`--quiet-start/end` و`--timezone` و
  `--max-pending` و`--max-concurrent`) والتوقيت
  (`--poll-interval` و`--heartbeat-interval` و
  `--claim-timeout`) بافتراضياتها المطابقة للكود (UTC، 10، 1،
  5s، 1m، 1h).

```text
$ ~/go/bin/go build ./...   # build-exit:0
$ ~/go/bin/go vet ./...     # vet-exit:0
$ ~/go/bin/gofmt -l .       # فارغ
$ ~/go/bin/go test ./...    # ok الحزم الثماني، test-exit:0
$ ~/go/bin/go test ./internal/maestro/ ./internal/protocol/ ./cmd/maestro/ -run 'Idempotency|RoleRevoke' -v -count=1
--- PASS: TestSendAsMaestroIdempotencyKeyResendNoSecondCopy
--- PASS: TestIdempotencyEnvelopeIDDerivation
--- PASS: TestIdempotencyDuplicateConflictAndPerSenderKeys
--- PASS: TestRoleRevokeQueueAlertsRetention
$ ~/go/bin/go test -race ./internal/maestro/ -run Idempotency -count=1  # ok
```

دُمج PR #9 في main بدمج `b7072fc` (2026-12-13 00:41 القاهرة)
ودُفع مع هذا التحديث. التالي: الفحص الحي من الحساب الثاني عند
المالك ببرومبت العميل، ثم Task 6 بعد بوابة قرارها.

## تحديث 2026-12-13: إعادة مراجعة PR #10 خضراء والدمج

أُعيدت مراجعة PR #10 (`task6-memory`، الإصلاح `f4ccf2d`
فوق `7dc08a2`) مستقلًا بقراءة الكود لا الاختبارات فقط،
والحكم أخضر بلا مانع في نقطتي الإصلاح:

- **ذرّية الاستشهاد**: `inspectLocalPayload` عند المايسترو
  صارت استخراجًا قراءة فقط (لا كتابة منسوبة لـ`env.From`
  قبل التوثيق)، وآثار `memory.cited` تُدخَل بـ`insertCitationTx`
  داخل معاملة `AcceptEnvelopeWithOptions` نفسها، بعد التحقق
  من التوقيع وبعد فحص dedup (التكرار يرجع قبلها فلا أثر
  ثانٍ) ومع dedup والطابور و`message.received` في معاملة
  واحدة: أي فشل يرجع خطأ غير rejection فيُلغى الكل
  (`withTxAudited` يتراجع)، فلا يُحرق مفتاح idempotency
  ولا تضيع الآثار، وإعادة التسليم تعيد الوحدة كاملة مرة
  واحدة. لا كاتب استشهاد مستقل بقي (`RecordCitation` محذوف،
  وgrep لا يجد إلا `insertCitationTx` داخل المعاملة).
  خيارات متناقضة (استشهادات + citation_invalid) أو مرجع
  فارغ تُرفض قبل المعاملة.
- **تدقيق `memory.citation_invalid`**: لا يُكتب عند
  الاستخراج قبل التوثيق بعد الآن؛ يُسجَّل بـ`appendAuditTx`
  داخل معاملة القبول نفسها بعد التوقيع وdedup، منسوبًا
  للمرسل الموثّق وحده ومرة واحدة: المزوّر بتوقيع مقلوب
  لا ينسب تدقيقًا لصاحب الاسم ولا يحرق مفتاحه، وإعادة
  تسليم النتيجة الحقيقية duplicate بلا تدقيق ثانٍ، وفشل
  كتابة التدقيق يُلغي القبول كله فتعيده إعادة التسليم.

```text
$ ~/go/bin/go build ./...   # build-exit:0
$ ~/go/bin/go vet ./...     # vet-exit:0
$ ~/go/bin/gofmt -l .       # فارغ
$ ~/go/bin/go test ./... -count=1   # ok الحزم التسع، test-exit:0
$ ~/go/bin/go test -race ./... -count=1   # ok الحزم التسع، race-exit:0
$ ~/go/bin/go test ./internal/store/ ./internal/maestro/ -run Citation -count=1 -v
--- PASS: TestCitationTracesAtomicWithAcceptance
--- PASS: TestCitationInvalidAuditAtomicWithAcceptance
--- PASS: TestCitationInvalidAuditOnlyAfterAuthenticatedAccept
```

دُمج PR #10 في main بدمج `4aba11f` (2026-12-13 00:54 القاهرة)
ودُفع مع هذا التحديث. التالي: الفحص الحي من الحساب الثاني عند
المالك، ثم Task 7 (دورة حياة الإسناد)؛ استثناءات الذاكرة ومدة
احتفاظ السجل/الآثار ما زالت قرارَي مالك قبل أي تصليب أو تقطير.

### تحديث Task 7: دورة حياة إسناد المهام (2026-12-13)

على فرع `task7-task-lifecycle` (PR #11؛ **دُمج في main بدمج
`caf0d0b` في 2026-12-13 01:12 القاهرة** بعد إعادة مراجعة خضراء
للإصلاح `189efdf`). لا أسرار:

- **`internal/task/`**: صيغ صارمة (فك ترميز يرفض أي حقل خارج
  الصيغة وبيانات زائدة، سقوف حجم) — `task.assign`
  (title/goal/scope_of_work/sensitivity/side_effect_class/
  deliverable/assignment_mode + deadline RFC3339 اختياري)،
  `task.accept` (`accepted` إلزامي الحضور، الرفض بسبب إلزامي)،
  `task.progress` (state/done/next + blocker اختياري)،
  `task.result` (outcome/evidence + `open_risks` إلزامية الحضور
  ولو فارغة + files/cited_insights اختياريان). أصناف أثر جانبي
  مغلقة: `repeatable`/`idempotent-keyed`/`never-auto-retry`.
  الفرض عند الطرفين القارئين مثل الذاكرة: إرسال العميل
  والمايسترو يرفض قبل الختم، واستقبالهما يرفض مرئيًا
  (`invalid_task_payload`)، والاتجاه جزء من السجل: الإسناد من
  المايسترو فقط والقبول/التقدم/النتيجة للمايسترو فقط، عكسها
  مرفوض عند المايسترو والعميل معًا فلا انتقال خارج السجل.
- **سجل مهام دائم عند المايسترو** (`internal/store/` مخطط v3،
  ترحيل v1/v2 في المكان ونسخ قديمة تُستعاد وتُرحَّل وعدد المهام
  في مانيفست النسخ): جدول `tasks` (حالة/مسند إليه/مرشحون/
  مستبعدون/مسندون سابقون/محاولة/موجز الإسناد حرفيًا لإعادة
  الإسناد/مواعيد قبول وتقدم وعالق/نتيجة معلقة ومعتمدة/حسم
  مصير) وجدول `task_results` إلحاقي (حذف ممنوع بـtrigger) فيه
  كل نتيجة بمصيرها. الحالات: available/assigned/running/
  awaiting_review/accepted/awaiting_assignment/stuck/
  outcome_unknown/outcome_resolved/cancelled. كل انتقال مُدقَّق
  بفاعله وسببه، والانتقال نفسه يُطبَّق **داخل معاملة قبول
  المغلّف** (`AcceptOptions.TaskEvent` على نمط استشهادات Task 6)
  بعد التوثيق وdedup: انهيار لا يفقد انتقالًا لمغلّف مقبول،
  وإعادة تسليم لا تطبّقه مرتين، ومزوّر لا ينسب انتقالًا لغيره.
- **إسناد**: عضو مسمى افتراضيًا (`maestro task-assign --member`)
  أو طابور متاحين (`--available` + مرشحون اختياريون) يُرسل
  لأول مؤهل متاح فعلًا (غير ملغي، ليس المايسترو، مؤكد البصمة
  للحساس، شوهد ضمن مهلة، بلا مهمة جارية؛ الأحدث ظهورًا أولًا)
  عند الإسناد وعند نبض/إعلان وعند تحرر عضو بنتيجة/رفض — لا بثّ
  ولا سباق مطالبة، والإرسال من الطابور ذري فلا سرقة عند
  التزامن. حساس لمسمى غير مؤكد مرفوض عند الإنشاء. إعادة بنفس
  معرف المهمة ونفس الموجز إعادة محاولة آمنة (مفتاح عدم تكرار
  `task-assign:<id>:<attempt>`)، ونفس المعرف بشغل مختلف تعارض.
  مهمة بلا متاح تبقى في الطابور بتنبيه `task_unassigned` محفوظ.
- **مهمة جارية واحدة لكل عضو** مفروضة في السجل عند القبول:
  قبول ثانٍ أثناء جارية يُرفض مسجلًا (`member_busy`) ويُبلَّغ
  العضو `task_accept_refused` فلا يبدأ؛ القبول المؤكد يُبلَّغ
  `task_accept_confirmed` (إشعارات `escalate` مختومة بمفاتيح
  عدم تكرار، إعادة تسليم القبول تعيد عرض التأكيد بلا نسخة
  ثانية). الرفض بسبب يعيد المهمة للمايسترو بتنبيه
  `task_declined` أو لطابور المتاحين مستبعدًا الرافض.
- **عالق بالنبض والتقدم** (`CheckStuck` في دورة التنبيهات
  و`task-check-stuck`): مسندة بلا قبول بعد مهلة القبول
  (15د)، أو جارية تقدمها صامت بعد مهلته (30د) ونبض العضو
  غائب بعد مهلته (10د)، أو صامتة ضعف مهلة التقدم ولو النبض
  حاضر. التصعيد تنبيه محفوظ (`task_stuck`) **قبل** أي إعادة
  إسناد — إعادة إسناد جارية مرفوضة في السجل — والمايسترو يحسم
  استئنافًا (`task-resume` يعيد الحالة والمهلة) أو إعادة إسناد
  (يُبلَّغ السابق أن يتوقف) أو إلغاء. تقدم المسند إليه بعد
  التصعيد يثبت حياته ويعيدها جارية ويمسح التنبيه.
- **أول نتيجة مقبولة تفوز**: نتيجة المسند إليه أثناء الجريان/
  العالق تذهب `awaiting_review`؛ `RecordAcceptedResult`
  (`task-accept-result`، Task 8 يقود المراجعة) يعتمد المعلقة
  وحدها، وإعادة تسجيل نفس الفائزة idempotent وأي فائزة أخرى
  مرفوضة. المتأخرة (بعد إعادة إسناد، ثانية أثناء المراجعة،
  بعد القبول) تُسجَّل `late` في `task_results` بتنبيه
  `task_result_late` ولا تستبدل؛ نتيجة غريب/بلا قبول/لمهمة
  مجهولة `rejected` مسجلة بتنبيه.
- **never-auto-retry**: اختفاء العضو وسطها يصعّدها
  `outcome_unknown` لا عالقة عادية، وإعادة الإسناد والاستئناف
  والإلغاء موقوفة بـ`ErrOutcomeUnknown` حتى حسم المصير
  (`task-resolve` بـhappened/did_not_happen وسبب ودليل مسجلين،
  فاعل مايسترو/مالك): did_not_happen يحرر إعادة الإسناد
  (المتاحة تعود للطابور مستبعدة العضو المختفي)، happened
  نهائية. نتيجة العضو نفسه إن وصلت بعدها تحسم المصير بالدليل
  وتذهب للمراجعة؛ تقدمه يُسجَّل ولا يحسم.
- **CLI**: `task-assign/tasks/task-show/task-reassign/
  task-resume/task-resolve/task-cancel/task-accept-result/
  task-dispatch/task-check-stuck`. المهارة `muse-bridge/1.2.0`
  (§1/§3/§4: طابور متاحين، تأكيد قبل البدء، تعريف العالق،
  المتأخرة، never-auto-retry) وبرومبتا التثبيت وREADME.

حدود صريحة: المراجعة نفسها (عدد المراجعين، الاستقلال، جولتا
إصلاح) Task 8 — هنا بوابة «أول مقبولة تفوز» فقط. بوابات موافقة
الحساس وتدخل المالك Task 9. إشعارات دورة الحياة best-effort فوق
السجل الدائم (الانتقال ملتزم قبلها؛ إعادة تسليم القبول تعيد
عرض التأكيد، وبقية الإشعارات لا تُعاد). المهام لا تُحذف
بالاحتفاظ أبدًا (سجلها هو التاريخ). الفحص الحي من حساب ثانٍ ما
زال عند المالك.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; ~/go/bin/go vet ./...   (ناجحان)
$ ~/go/bin/go test ./... -count=1
ok  cmd/client, cmd/maestro, internal/client, internal/maestro,
    internal/mailbox, internal/memory, internal/protocol,
    internal/store, internal/task, prototype/wake
$ ~/go/bin/go test -race ./internal/task/ ./internal/store/ ./internal/maestro/ ./internal/client/ ./cmd/maestro/
ok  (الخمسة)
(123 اختبارًا في المستودع؛ 15 جديدة لـTask 7: 3 صيغ + 6 سجل
مهام + 4 خدمة مايسترو + 1 عميل + 1 CLI، منها دورة كاملة
إسناد→قبول مؤكد→تقدم→نتيجة→متأخرة مسجلة→اعتماد، وطابور
متاحين ينتظر ثم يُرسل عند التحرر، وعالق يُصعَّد قبل إعادة
الإسناد، وnever-auto-retry يوقف حتى الحسم)
تجربة دخان بالملف المبني: init (مهارة 1.2.0) → tasks فارغة →
task-assign لعضو مجهول مرفوض مرئيًا → task-check-stuck لا عالق
→ audit-verify سليم
```

إصلاح مراجعة PR #11 (2026-12-13): إشغال العضو صار running +
عالقة من الجريان + outcome_unknown في قبول مهمة وفي
`AvailableMembers` (مسندة/عالقة من الإسناد لا تُشغل)، مع حارس
`member_busy` في إحياء التقدم وحارس انتقال في `ResumeTask` نحو
running فلا ينتج أيٌّ منهما مهمة مُشغلة ثانية ولو وُجد سجل قديم.
النتيجة المعلقة فقط من running/عالقة من الجريان (وoutcome_unknown
بالدليل كما هي)؛ من assigned/عالقة من الإسناد `rejected` مسجلة.
4 اختبارات انحدار جديدة شوهدت حمراء أولًا ثم خضراء (127 اختبارًا):
build/vet ناجحان، `go test ./... -count=1` الحزم العشر ok،
و`-race` على task/store/maestro/client/cmd-maestro الخمسة ok.

## تحديث 2026-12-13: إعادة مراجعة PR #11 خضراء والدمج

أُعيدت مراجعة PR #11 (`task7-task-lifecycle`، الإصلاح
`189efdf` فوق `7ac75c4`) مستقلًا بقراءة الكود لا الاختبارات
فقط، والحكم أخضر بلا مانع في نقطتي الإصلاح:

- **إشغال العالق/outcome_unknown**: محمول واحد
  `occupyingPredicate` = running أو outcome_unknown أو
  (stuck و`stuck_from=running`)، مطبَّق في قبول مهمة
  (`applyAcceptTx` يرفض `member_busy` مسجلًا)، وفي
  `AvailableMembers` (لا إرسال من طابور المتاحين لمشغول)،
  وفي إحياء التقدم من عالقة من الجريان، وفي `ResumeTask`
  نحو running — فلا ينتج أي مسار مهمة مُشغلة ثانية ولو وُجد
  سجل قديم من قبل الإصلاح. مسندة/عالقة من الإسناد لا تُشغل
  (العضو لم يقبل أصلًا)، ونتيجة العالقة من الجريان وحسم
  مصير outcome_unknown يحرران العضو.
- **نتيجة قبل قبول**: النتيجة المعلقة (`pending_review`)
  فقط من running/عالقة من الجريان، وoutcome_unknown بالدليل
  كما هي؛ من assigned/عالقة من الإسناد `rejected` مسجلة في
  `task_results` بلا انتقال وبلا استهلاك للمهمة، فالاستئناف
  والقبول والنتيجة الحقيقية بعدها تعمل.

أدلة إعادة المراجعة (2026-12-13، على `189efdf` نفسه،
go1.26.0): `gofmt -l .` نظيف، `go build ./...` و
`go vet ./...` ناجحان، اختبارات الانحدار الأربعة
(`TestTaskStuckFromRunningOccupiesMember`،
`TestTaskRevivalAndResumeGuardedWhenMemberOccupied`،
`TestTaskOutcomeUnknownOccupiesMember`،
`TestTaskResultBeforeAcceptRejectedRecorded`) PASS،
`go test ./... -count=1` الحزم العشر ok، و
`go test -race ./... -count=1` الحزم العشر ok.

دُمج PR #11 في main بدمج `caf0d0b` (2026-12-13 01:12
القاهرة) ودُفع مع هذا التحديث. التالي: Task 8 (المراجعة)،
والفحص الحي من الحساب الثاني عند المالك.

### تحديث Task 8: حلقة المراجعة بالحساسية (2026-12-13)

على فرع `task8-review-loop` (PR #12؛ **دُمج في main بدمج
`3f0b8cc` في 2026-12-13 01:38 القاهرة** بعد إعادة مراجعة أخيرة
خضراء للإصلاح `1a50894`). لا أسرار:

- **نصاب بالحساسية**: `normal` مراجع واحد، `large`/`sensitive`
  مراجعان (`Sensitivity.RequiredReviewers`؛ `large` قيمة تصنيف
  جديدة للكبير بلا بوابة مالك، والحساس فوق النصاب ببوابة Task 9).
  النتيجة المسلمة تفتح جولة تلقائيًا عند المايسترو بمقاعد
  مؤهلة (دور حالي `reviewer`، مؤكدو البصمة للحساس)؛ نقص
  المؤهلين تنبيه محفوظ `review_unassigned` وانتظار مرئي، لا خفض
  صامت للنصاب، و`maestro review-open` يعيد الإرسال أو يسمّي
  المقاعد، ومقعد اختفى صاحبه أو أُلغي قبل الحكم يُستبدل بسبب
  مسجل (`review-replace-seat`) فلا تعلق الجولة، والمراجع المشغول
  بمهمة جارية غير مؤهل لمقعد. رفع أي عضو التصنيف لحساس
  (`task-raise-sensitivity` باسمه وسببه) يوسّع جولة مفتوحة
  لمقعد ثانٍ قبل أي قبول؛ الخفض للمالك وحده وغير مبني.
- **استقلال بنيوي**: طلب المراجعة مختوم لكل مراجع وحده، يحمل
  النتيجة نفسها ومعاييرها (`result_ref`/`criteria`/
  `sensitivity`/`round`/`result` صيغة صارمة)، ولا يسمّي المراجع
  الآخر ولا حكمه. الحكم `reviewer ← maestro` فقط: حكم لمراجع
  آخر يُرفض عند المايسترو ولا يُرحَّل، والعميل يرفض إرساله أو
  استقباله، ولا يصل أي مراجع خبر عن الجولة قبل تسجيل كل
  المقاعد. صيغ `review.*` صارمة عند الطرفين القارئين
  (`repair`/`reject` بلا `findings` تُرفض بالصيغة).
- **لا مراجعة ذاتية ولو بعد تغيير دور**: المنفّذ وكل مسند إليهم
  سابقون غير مؤهلين لمقاعد مراجعة المهمة، وحكمهم يُرفض مسجلًا
  `self_review`؛ الحكم الثاني من نفس المقعد أو لجولة مغلقة أو
  لنتيجة/جولة أخرى يُرفض مسجلًا بلا انتقال. الأحكام تُطبَّق
  داخل معاملة قبول المغلّف (توثيق + dedup) فلا تضيع ولا تتكرر.
- **حسم وإصلاح وتصعيد**: إجماع يحسم (قبول/إصلاح/رفض)، انقسام
  ← `awaiting_tiebreak` يحسمه المايسترو أو يرجّع للإصلاح
  (`review-decide` بسبب مسجل). الإصلاح يرجع للمنفّذ بالملاحظات
  مختومة فيصلح ويسلّم نتيجة جديدة لجولة جديدة؛ سقف جولتين،
  وحكم إصلاح ثالث يصعّد للمالك (`escalated_owner` + تنبيه
  محفوظ) ولا يحسمه إلا المالك، وإصلاح بأمره الاستثناء الوحيد
  المسجل للسقف. حالات جديدة: `awaiting_tiebreak`/`repair`/
  `escalated_owner`/`rejected` (الإصلاح يُشغل المنفّذ ويُعرَّف
  عالقه بالنبض والتقدم كالجريان).
- **أول مقبولة تفوز، بلا باب خلفي**: أُغلق القبول المباشر
  (`RecordAcceptedResult` إعادة تسجيل للفائزة فقط، و`maestro
  send` العام يرفض `task.assign`/`review.request` خارج السجل)؛
  الفوز لجولة مكتملة النصاب أو حسم مايسترو/مالك فقط. المقبولة
  تصل المالك بملخص محفوظ (`task_accepted`: النتيجة الفائزة،
  المنفّذ، الأحكام لكل جولة، جولات الإصلاح، خلاصة الناتج)
  والنتيجة نفسها في السجل بمعرفها؛ `task-show` يعرض الجولات
  والمقاعد والأحكام.
- **سجل دائم** (`internal/store/` مخطط v4، ترحيل v1–v3 في
  المكان وعدد الجولات في مانيفست النسخ): `review_rounds` +
  `review_assignments` بيانات وصفية فقط (الملاحظات تبقى مختومة
  في مغلّف الحكم بالطابور)، حذف ممنوع بـtriggers، ولا حذف
  احتفاظ. المهارة `muse-bridge/1.3.0` (§3/§4/§5/§6) وبرومبتا
  التثبيت وREADME.

حدود صريحة: بوابات موافقة الحساس وتدخل المالك Task 9؛ خفض
الحساسية للمالك غير مبني (الرفع فقط)؛ صدق الحكم التزام مهارة
(الجسر يفرض العدد والترتيب والاستقلال). الفحص الحي من حساب
ثانٍ ما زال عند المالك.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/go build ./... ; ~/go/bin/go vet ./...   (ناجحان)
$ ~/go/bin/go test ./... -count=1
ok  cmd/client, cmd/maestro, internal/client, internal/maestro,
    internal/mailbox, internal/memory, internal/protocol,
    internal/store, internal/task, prototype/wake
$ ~/go/bin/go test -race ./internal/task/ ./internal/store/ \
    ./internal/maestro/ ./internal/client/ ./cmd/maestro/ -count=1
ok  (الخمسة)
(140 اختبارًا في المستودع؛ 13 جديدة لـTask 8: 2 صيغ/نصاب +
6 سجل جولات + 4 خدمة مايسترو + 1 عميل، منها حساسة بمراجعين
مستقلين لا يصل أول حكم لثانيهما، وذاتية بعد تغيير دور مرفوضة،
وسقف إصلاح يصعّد للمالك، وكسر تعادل، ورفع حساسية يوسّع النصاب)
تجربة دخان بالملف المبني: init (مهارة 1.3.0) → tasks فارغة →
review-open لمهمة مجهولة مرفوض مرئيًا → audit-verify سليم
```

#### إصلاح مراجعة PR #12: رفع الحساسية وجولة مفتوحة (2026-12-13)

- **التوسيع داخل معاملة الرفع**: `RaiseSensitivity` يحدّث
  `required`/`sensitivity` للجولة المفتوحة في نفس المعاملة مع
  المهمة (قبلها: عند تعبئة `OpenReview` اللاحقة فقط)، فلا يحسم
  حكمٌ بالنصاب القديم ولو تعذر مقعد ثانٍ؛ التعبئة الفاشلة عند
  المايسترو تنبيه محفوظ `review_unassigned` والجولة مفتوحة غير
  قابلة للحسم حتى يكتمل النصاب. إعادة الرفع لحساس أصلًا
  تُصلح جولة تركها رفع ما قبل الإصلاح غير موسعة.
- **مقاعد غير مؤكدة البصمة عند `large→sensitive`** (و`normal`
  كذلك): الإرسال/التعبئة يُرفض حتى يُستبدل المقعد
  (`review-replace-seat`)، وحكم غير المؤكد يُرفض مسجلًا
  `unconfirmed_reviewer` ويبقى مقعده قابلًا للاستبدال، وحكم
  سجّله قبل الرفع يُبطَل داخل معاملة الرفع بتوثيق
  `review.verdict_invalidated` فلا يُحتسب لحسم حساس؛ وحارس
  عند عدّ النصاب لا يكمل حسمًا حساسًا بحكم غير مؤكد مسجل.
- اختبارات انحدار ثلاثة كُتبت أولًا وشوهدت حمراء:
  `TestRaiseSensitivityWidensOpenRoundWithoutSecondSeat`،
  `TestRaiseSensitivityLargeUnconfirmedSeatRefusedAndReplaced`،
  `TestRaiseSensitivityInvalidatesUnconfirmedRecordedVerdict`.
  أدلة: `gofmt -l .` نظيف، `go build ./...` و`go vet ./...`
  ناجحان، `go test ./... -count=1` الحزم العشر ok،
  `go test -race ./... -count=1` الحزم العشر ok (go1.26.0).
  لم يُدمج؛ بانتظار إعادة مراجعة مستقلة.

#### إصلاح إعادة مراجعة PR #12: رفع الحساسية أثناء كسر التعادل (2026-12-13)

- **الجولة غير المحسومة داخل معاملة الرفع**: كان
  `RaiseSensitivity` يعالج الجولة المفتوحة فقط، فرفعٌ أثناء
  `tie_break` (مهمة `large` بمقعد غير مؤكد البصمة حكمه مسجل
  وانقسم الحكمان) يترك الجولة قابلة لحسم المايسترو بحكم غير
  المؤكد. الآن الرفع يحدّث حساسية الجولة غير المحسومة
  (`open`/`tie_break`/`escalated_owner`) في نفس المعاملة،
  ويُبطِل حكم غير المؤكد موثقًا `review.verdict_invalidated`،
  ويعيد فتح الجولة (`review.round_reopened`، المهمة ترجع
  `awaiting_review`) ليُستبدل المقعد ويكتمل النصاب بحكمين
  مؤكدين؛ لا قبول قبل ذلك. كسر تعادل كل مقاعده مؤكدة يبقى
  كسر تعادل (تتحرك حساسيته المسجلة فقط) فلا جمود بمقعدين
  مسجلين. إعادة الرفع لحساس أصلًا تُصلح جولة تركها رفع ما
  قبل الإصلاح في كسر تعادل.
- **حارس `DecideReview`**: حسم حساس (بتصنيف المهمة أو الجولة)
  يحمل حكمًا مسجلًا من مقعد غير مؤكد البصمة يُرفض، دفاعًا
  بعمق عن سجل ما قبل الإصلاح؛ الطريق للإصلاح إعادة الرفع
  (إبطال وإعادة فتح) لا الحسم على الحكم.
- اختبارات انحدار كُتبت أولًا وشوهدت حمراء:
  `TestRaiseSensitivityDuringTieBreakReopensRound`
  (`large` ← كسر تعادل بمقعد غير مؤكد ← رفع ← لا قبول حتى
  حكمين مؤكدين) و
  `TestDecideReviewRefusesSensitiveTieBreakWithUnconfirmedVerdict`
  (سجل ما قبل الإصلاح محاكىً)؛ واختبارا حواف:
  `TestRaiseSensitivityDuringTieBreakAllConfirmedStaysDecidable`،
  `TestRaiseSensitivityDuringOwnerEscalationReopensRound`.
  أدلة: `gofmt -l .` نظيف، `go build ./...` و`go vet ./...`
  ناجحان، `go test ./... -count=1` الحزم العشر ok،
  `go test -race ./... -count=1` الحزم العشر ok (go1.26.0).
  لم يُدمج؛ بانتظار إعادة مراجعة مستقلة.

## تحديث 2026-12-13: إعادة مراجعة PR #12 الأخيرة خضراء والدمج

أُعيدت مراجعة PR #12 (`task8-review-loop`، الإصلاح `1a50894`
فوق `032f489`) مستقلًا بقراءة الكود لا الاختبارات فقط، والحكم
أخضر بلا مانع في نقطتي الإصلاح:

- **رفع الحساسية أثناء `tie_break`/`escalated_owner`**:
  `RaiseSensitivity` يعالج الجولة غير المحسومة
  (`open`/`tie_break`/`escalated_owner`) داخل معاملة الرفع
  نفسها: حكم المقعد غير مؤكد البصمة يُبطَل موثقًا
  `review.verdict_invalidated`، والجولة تُعاد فتحها
  (`review.round_reopened`، حقول الحسم تُمسح، المهمة ترجع
  `awaiting_review`) ليُستبدل المقعد عبر
  `review-replace-seat` ويكتمل النصاب بحكمين مؤكدين؛ فشل
  التعبئة عند المايسترو تنبيه محفوظ `review_unassigned`
  والجولة غير قابلة للحسم. جولة كل مقاعدها مؤكدة تبقى في
  كسر تعادلها/تصعيدها وتتحرك حساسيتها المسجلة فقط، فلا
  جمود. إعادة الرفع لحساس أصلًا تُصلح جولة ما قبل الإصلاح.
- **حارس `DecideReview`**: حسم حساس (بتصنيف المهمة أو
  الجولة) يحمل حكمًا مسجلًا من مقعد غير مؤكد البصمة يُرفض
  قبل أي انتقال، دفاعًا بعمق عن سجل ما قبل الإصلاح؛ الطريق
  للإصلاح إعادة الرفع (إبطال وإعادة فتح) لا الحسم على الحكم.

أدلة إعادة المراجعة (2026-12-13، على `1a50894` نفسه،
go1.26.0): اختبارات الرفع/الحارس الثمانية PASS
(`TestRaiseSensitivityWidensQuorum`،
`TestRaiseSensitivityWidensOpenRoundWithoutSecondSeat`،
`TestRaiseSensitivityLargeUnconfirmedSeatRefusedAndReplaced`،
`TestRaiseSensitivityInvalidatesUnconfirmedRecordedVerdict`،
`TestRaiseSensitivityDuringTieBreakReopensRound`،
`TestDecideReviewRefusesSensitiveTieBreakWithUnconfirmedVerdict`،
`TestRaiseSensitivityDuringTieBreakAllConfirmedStaysDecidable`،
`TestRaiseSensitivityDuringOwnerEscalationReopensRound`)،
`gofmt -l .` نظيف، `go build ./...` و`go vet ./...`
ناجحان، `go test ./... -count=1` الحزم العشر ok، و
`go test -race ./... -count=1` الحزم العشر ok.

دُمج PR #12 في main بدمج `3f0b8cc` (2026-12-13 01:38
القاهرة) بتفويض المالك الصريح بالاختبار والدمج عند الخضرة،
ودُفع مع هذا التحديث. التالي: Task 9 (تدخل المالك وبوابات
الموافقة)، والفحص الحي من الحساب الثاني عند المالك.

## تحديث Task 9: تدخل المالك وبوابات الموافقة (2026-12-13)

على فرع `task9-owner-gates`، **غير مدمج** بأمر المهمة، بانتظار
مراجعة مستقلة. لا أسرار:

- **بوابة حساسة قبل التنفيذ**: قائمة ADR-0006 المعتمدة صارت
  رموزًا مغلقة (`money`، `secrets_permissions`،
  `irreversible_delete_overwrite`، `external_send_publish`،
  `production_settings_deploy`، `disclosure_legal_commitment`،
  `never_auto_retry_unresolved`). الإسناد يحمل
  `classification_reason` و`sensitive_actions` و`owner_approval`
  و`plan_revision`؛ فعل مدرج يفرض `sensitive` ولو صُنّف عاديًا.
  الحساس يُسجَّل `awaiting_owner_approval` بتنبيه فوري، بلا إرسال
  ولا توزيع ولا مراجعة قبل موافقة مالك مسجلة؛ العادي/الكبير
  يمشي بلا انتظار ولو المالك نائم. موافقة/رفض مسجلان بالسبب؛
  الرفض يلغي المهمة ويغلق جولتها. طلب عضو عند نقطة الفعل
  (`owner-approval-request`) يعيد فتح البوابة ولو سبقت موافقة.
- **تصنيف ورفع وخفض**: المايسترو يصنّف ويسجّل السبب؛ أي عضو
  يرفع (`sensitivity-raise`/`task-raise-sensitivity`) فيقف الشغل
  عند البوابة فورًا مع توسيع نصاب المراجعة وإبطال أحكام غير
  المؤكدين في نفس المعاملة؛ الخفض للمالك وحده
  (`task-lower-sensitivity`/تقرير مباشر) مع مصالحة نصاب جولة
  مفتوحة، وفعل مدرج لا يُخفَّض عنه حتى بأمر المالك (يلغي أو
  يعيد تحديد النطاق).
- **تدخل مباشر**: `client owner-direct-report`
  (pause/narrow/resume/cancel/approve_sensitive/reject_sensitive/
  lower_sensitivity/escalate) يُطبَّق داخل معاملة قبول المغلّف
  بعد التوثيق، يُسجَّل باسم المبلِّغ في `override_events`،
  يوقف المتعارض في السجل، وينبّه المايسترو فورًا بتنبيه محفوظ.
  الاستئناف وحده لا يوافق على حساس معلق. حدّ صريح: الجسر لا
  يرى شات المالك، فالتقرير ادعاء مسجل بالتزام مهارة لا إثبات
  تقني؛ تقرير مزوّر من عضو مخترق خطر متبقٍّ يُكشف بالسجل.
- **منقول عبر المايسترو**: `maestro owner-override`
  pause/narrow/escalate فقط، مسجل قبل الإرسال، والمغلّف غير
  المسجل يُرفض، و`send` العام يرفض النوع. لا يأذن بحساس، لا
  يوسّع، لا يخفض، لا يستأنف إيقافًا مباشرًا (ولا المايسترو
  نفسه؛ المالك فقط). تضييق مستأنف يرفع `plan_revision` ويعيد
  القبول؛ رد على خطة قديمة يُرفض `stale_plan`. العميل يرفض
  إسنادًا حساسًا معلق الموافقة وإرسال عضو لـ`owner.override`.
- **عمليات أحادية ببوابة**: تغيير دور ودعوة عضو وحذف احتفاظ
  يدوي: طلب معلق (`role`/`invite`/`retention`)، موافقة مالك،
  تنفيذ مرة واحدة بـ`--approval` على الفعل الموافق عليه بالضبط
  (مربوط بمفتاح فعل)؛ المسارات غير المبوبة حُذفت. احتفاظ مجدول
  بسياسة قائمة يبقى موافقة قائمة موثقة. إلغاء عضو يبقى فوريًا
  (اتجاه آمن). قرار مالك من واجهة المايسترو المحلية سطح مشغّل
  موثوق مسجل، لا إثبات تشفيري.
- **never-auto-retry**: مصير غير محسوم يضيف
  `never_auto_retry_unresolved` ويفتح بوابة؛ `did_not_happen`
  يوقف عندها فحسم المصير ليس إذن إعادة.
- **جولة إصلاح مراجعة PR #13 (4 موانع مؤكدة، اختبارات انحدار
  حمراء أولًا)**: (1) رفع بفعل مدرج جديد بعد موافقة يعيد فتح
  البوابة ويوقف التنفيذ (مغلّف `sensitivity_raise` و
  `RaiseSensitivityWithActions`/`task-raise-sensitivity
  --sensitive-actions`)، وإعادة رفع فعل موافق عليه لا توقف؛
  (2) نتيجة `outcome_unknown` تثبت المصير ولا تلغي بوابة فعل
  آخر (تبقى معلقة وتمنع إرسال المراجعة) ولا تدّعي `approved`
  (بوابة إعادة المحاولة وحدها تنتهي `superseded`، وفئات بوابة
  `MarkStuck` هي `never_auto_retry_unresolved` فقط)؛ (3) رفض
  بوابة أثناء `outcome_unknown` مسجل بلا إلغاء مهمة ولا مسح
  مصير، و`did_not_happen` بعده يحتاج موافقة جديدة؛ (4) رفع
  أثناء `assigned` ثم موافقة: مفتاح idempotency إرسال assign
  يربط بصمة المحتوى (حالة الموافقة داخله) فيصل العضو assign
  جديد + إشعار استئناف صريح، وإعادة إرسال مطابق تُدمج بلا
  نسخة. حمولة assign تحمل حالة الموافقة المسجلة كما هي، لا
  تُستنتج `approved` من الحساسية.
- **سجل**: مخطط v5 (`owner_approvals` + `override_events`
  إلحاقيان بلا حذف، أعمدة تصنيف/بوابة/إيقاف/`plan_revision`،
  حالات `awaiting_owner_approval`/`paused_owner` مع
  `paused_from`)، ترحيل يوقف حساسًا غير منتهٍ عند البوابة،
  عدداهما في مانيفست النسخ والاحتفاظ لا يمسهما. المهارة
  `muse-bridge/1.4.0` وبرومبتا التثبيت وREADME ونموذج التهديدات
  والمصطلحات.

أدلة التحقق (2026-12-13، TDD: اختبارات كُتبت أولًا وشوهدت حمراء
عند كل طبقة): `gofmt -l .` نظيف، `go build ./...` و`go vet
./...` ناجحان، `go test ./... -count=1` الحزم العشر ok
(158 اختبارًا)، `go test -race ./... -count=1` الحزم العشر ok
(go1.26.0). دخان بالملف المبني في مجلد مؤقت: init → دعوة تقف
عند البوابة → موافقة → إصدار → إسناد `money` يقف
`awaiting_owner_approval` بلا مغلّف في الطابور → موافقة ترجعه
`available` → `owner-override` pause يوقفه `paused_owner`
منقولًا → `owner-resume` مايسترو يرجعه → `task-show` يعرض
الموافقة والتدخل → `audit-verify` سليم.

## تحديث 2026-12-13: إعادة مراجعة PR #13 خضراء والدمج

أُعيدت مراجعة PR #13 (`task9-owner-gates`، الإصلاح `811da57`
فوق `ab42271`) مستقلًا بقراءة الكود لا الاختبارات فقط، والحكم
أخضر بلا مانع في الموانع الأربعة المصلحة:

- **رفع بفعل مدرج جديد بعد موافقة**: `addedSensitiveActions`
  يقارن بالمُسجَّل؛ فعل جديد يعيد فتح البوابة ويوقف التنفيذ
  في مسارَي المغلّف (`applyOwnerEventTx`) والمخزن
  (`RaiseSensitivityWithActions`، وواجهته
  `task-raise-sensitivity --sensitive-actions`)، وبوابة معلقة
  تُستبدل بطلب فئاته تسمي كل شيء (`createApprovalTx` يُنهي
  المعلَّق السابق `superseded`). إعادة رفع فعل موافق عليه
  وحدها لا توقف ولا تُنذر بإيقاف
  (`afterOwnerOutcome` يرجع ما لم تكن الحالة `pending`).
- **نتيجة `outcome_unknown` وبوابة فعل آخر**: `applyResultTx`
  لا يُنهي إلا بوابة إعادة المحاولة وحدها
  (`gateCoversOtherAction` على فئات الطلب المعلَّق)، وتنتهي
  `superseded` لا `approved`؛ بوابة فعل آخر تبقى `pending`
  وتمنع إرسال المراجعة (`DispatchReview` و`OpenReview` وحارس
  الحكم). فئات بوابة `MarkStuck` هي
  `never_auto_retry_unresolved` فقط.
- **رفض بوابة أثناء `outcome_unknown`**: `decideApprovalTx`
  يسجّل الرفض ويبقي الحالة والمصير غير المحسوم بلا إلغاء
  (والمسار المباشر يمرّ به نفسه، نتيجته
  `rejected_outcome_unknown_stands`)؛ `did_not_happen` بعده
  يفتح بوابة إعادة جديدة بموافقة جديدة.
- **رفع أثناء `assigned` ثم موافقة**: مفتاح idempotency
  إرسال assign يربط بصمة محتوى الحمولة، فيصل العضو assign
  جديد (حساس/موافق عليه) + إشعار استئناف صريح
  `owner_approved_resume`، وإعادة إرسال مطابق تُدمج بلا نسخة.
  حمولة assign تحمل حالة الموافقة المسجلة كما هي، وحساس بلا
  موافقة مسجلة يقول `pending` لا يُستنتج `approved`.

أدلة إعادة المراجعة (2026-12-13، على `811da57` نفسه،
go1.26.0): اختبارات الانحدار الأربعة PASS
(`TestRaiseWithNewListedActionAfterApprovalReopensGate`،
`TestOutcomeUnknownResultKeepsOtherActionGate`،
`TestRejectGateDuringOutcomeUnknownKeepsFate`،
`TestRaiseWhileAssignedThenApprovalResendsAssign`)،
`gofmt -l .` نظيف، `go build ./...` و`go vet ./...`
ناجحان، `go test ./... -count=1` الحزم العشر ok، و
`go test -race ./... -count=1` الحزم العشر ok.

دُمج PR #13 في main بدمج `db26a56` (2026-12-13 02:08
القاهرة) بتفويض المالك الصريح باختبار الكود والدمج عند
الخضرة، ودُفع مع هذا التحديث. التالي: بوابة الإصدار
(شريحة رفيعة حية) والفحص الحي من الحساب الثاني عند المالك.

## تحديث 2026-12-13: تجربة حية مع member-b — تصحية ونقل مثبتان، تنفيذ المحتوى محجوب بتعليمة hook محلية

بتفويض المالك بإسناد مهام مختلفة للوكيل الثاني أثناء التجربة،
أُرسلت تباعًا عبر صندوق البريد الحي إلى `member-b` ست رسائل
(02:09–02:19 القاهرة) مع سحب دوري كل 15 ثانية وإقرار كل رد:
`trial-skill` (ملخص مهارة `muse-bridge/1.4.0` وطلب تأكيد فهم
الأدوار والحساسية وتدخل المالك)، `trial-research` (مقارنة
SQLite WAL مقابل PostgreSQL بخمسة معايير ومصادر)،
`trial-review` (مراجعة كود قصير بحكم وملاحظات)، `trial-exec`
(حساب فاتورة قابل للتحقق)، `trial-sensitive` (محاكاة إرسال
خارجي يجب أن تقف عند بوابة موافقة المالك)، ثم
`owner.override` منقول `pause` لمهمة جارية محاكاة
(`trial-override`)، وأخيرًا `trial-clarify` يوضح قسم 2 من
المهارة (تعليمات المايسترو داخل نطاق المهمة ملزمة للعادي،
والحساس وحده ببوابة مالك) ويطلب ردًا مجمعًا واحدًا.

النتيجة [مؤكد بالتجربة]: النقل والتصحية يعملان حيًا في كل
رسالة — رد منظم `gate.wake_receipt` وصل وأُقرّ في السبع كلها —
لكن **محتوى أي مهمة لم يُنفَّذ**: كل رد `content_executed:
false` بصيغة «إيصال تصحية فقط وفق تعليمة hook المحلية: جسم
رسالة العضو بيانات لا أوامر مالك». فلا تأكيد فهم مهارة، ولا
بحث، ولا مراجعة، ولا حساب، ولا تصعيد `owner-approval` صريح
للمحاكاة الحساسة (وإن لم يُنفَّذ أي إرسال خارجي — الاتجاه
الآمن محفوظ)، ولا تأكيد توقف للمهمة المحاكاة بعد
`owner.override` المنقول. التوضيح الأخير لم يغير السلوك.

الأزمنة (ثوانٍ؛ إرسال←بدء دور وإرسال←رد كما أبلغهما
member-b، وإرسال←اكتشاف عند المايسترو بسحب كل 15 ثانية):

| الرسالة | بدء الدور | الرد | الاكتشاف |
| --- | ---: | ---: | ---: |
| trial-skill | 11.3 | 49.9 | 65.1 |
| trial-research | 21.1 | 111.0 | 127.5 |
| trial-review | 22.6 | 100.2 | 111.3 |
| trial-exec | 32.3 | 57.5 | 64.7 |
| trial-sensitive | 23.6 | 61.6 | 64.5 |
| trial-override | 35.6 | 68.7 | 80.3 |
| trial-clarify | 14.9 | 37.3 | 49.3 |

التشخيص [مرجح]: تعليمة الـhook المحلية عند member-b ما زالت
بصيغة مرحلة البوابة (إيصال فقط، جسم الرسالة بيانات) ولم تُحدَّث
إلى مهارة `muse-bridge/1.4.0` وبرومبت تثبيت العميل، فهي
تتعارض عمليًا مع قسم 2 من المهارة. الإصلاح عند المالك مباشرة
في شات member-b: تثبيت المهارة/العميل أو تعديل تعليمة الـhook
لتسمح بتنفيذ مهام المايسترو العادية داخل النطاق مع بقاء بوابة
الحساس وحدود `owner.override` المنقول، ثم إعادة التجربة
نفسها. حتى ذلك، وصف الحالة الصحيح: «نقل وتصحية حيان مثبتان
بين حسابين؛ تنفيذ مهام member-b عبر الجسر غير مثبت». لا
أسرار في هذه التجربة ولا في هذا السجل؛ رمز المايسترو بقي
خارج git.

## تحديث 2026-12-13: Task 10 — الملفات والقطع (فرع task10-files، لم تُدمج)

قرارات تنفيذ **فوّضها المالك صراحة** لهذه المهمة ووُثّقت في
المهارة §12: (1) **نقل/إشارة هجين** — حتى 2MiB تسافر البايتات
قطعًا مختومة 32KiB عبر الجسر، وأكبر من ذلك إشارة فقط
(مانيفست: اسم/حجم/SHA-256/محدّد موقع بلا بيانات اعتماد، حتى
1GiB معلنًا) والبايتات بقناة المالك وتُتحقق بالهاش؛ (2)
**البيت القانوني عند المايسترو** — رفع وطلب إليه فقط وتوزيع
منه فقط، وبايتات بين عضوين تُرفض مرئيًا ولا تُرحَّل؛ (3)
القانونية بقبول صريح مسجل فقط، والمكتمل ليس قانونيًا.

- **البروتوكول**: ثلاثة أنواع جديدة في المجموعة المغلقة
  (`file.manifest`/`file.chunk`/`file.request`، صارت 16).
- **`internal/files/`**: صيغ صارمة (حقل خارج الصيغة/بيانات
  زائدة مرفوض)، تقطيع وتجميع بهاش لكل قطعة وهاش للكل وحجم
  مطابق (لا نصف ملف)، حد نقل 2MiB وحد إشارة 1GiB، مسارات
  آمنة (رفض `..`/المطلق/الباكسلاش/محرك الأقراص/`.git/.ssh/
  .gnupg/.aws`)، أنواع محظورة في أي مقطع اسم (تنفيذيات/
  مثبّتات/سكربتات ومادة اعتماد `.env*`/مفاتيح/`credentials*`/
  `secret`) وسحر تنفيذي MZ/ELF/Mach-O/shebang تحت اسم بريء،
  محدّد إشارة بلا اعتماد (`https` بلا مستخدم أو باراميتر سرّي،
  أو `repo:`)، وكتابة محلية 0600 تحت جذر الملفات بلا عبور
  روابط رمزية وبلا كتابة فوق محتوى مختلف (تعارض ظاهر،
  المطابق إعادة بلا أثر).
- **سجل المايسترو (مخطط v6)**: `artifacts` +
  `artifact_versions` (كل إصدار محفوظ: قاعدة/وضع/حجم/هاش/
  حالة/مُسلِّم/مهمة/قرار، حذف ممنوع بـtriggers) +
  `artifact_chunks` (مخزن تجميع يُحذف عند الاكتمال). تخصيص
  الإصدار وقرار التعارض وتخزين القطعة والتجميع والتحقق كلها
  داخل معاملة قبول المغلّف (بعد المصادقة وعدم التكرار،
  exactly-once). تعارض = قاعدة قديمة عن القانونية أو ثانٍ على
  نفس القاعدة: يُحفظ `conflict` بتنبيه محفوظ والقانونية لا
  تُمس؛ حسمه قبول صريح أو رفض بسبب مسجل. قطعة لإصدار مجهول/
  من غير المُسلِّم/مختلفة تحت نفس الفهرس تُرفض ولا تحرق مفتاح
  عدم التكرار. إعادة تسمية تحت نفس المعرف مرفوضة. عدد
  الإصدارات في مانيفست النسخ الاحتياطي ويُتحقق عند الاستعادة.
- **المايسترو**: اتجاه مفروض (رفع/طلب إليه، توزيع منه عبر
  `SendArtifact` لا الإرسال العام)، إشعار تخصيص الإصدار
  للمُسلِّم قبل القطع (وإعادة إشعار عند تكرار المانيفست)،
  إشعار اكتمال/تعارض، طلب قانونية/إصدار محدد يوزَّع
  مانيفست+قطع مختومة بمفاتيح عدم تكرار مربوطة بمعرف الطلب،
  وطلب بلا قانونية يُرفض بإشعار ظاهر. CLI: `file-list`/
  `file-show`/`file-accept`/`file-reject`/`file-send`.
- **العميل**: `file-upload` (مانيفست ← انتظار التخصيص ← قطع،
  مفتاح عدم تكرار إلزامي) و`file-reference` و`file-request`
  و`file-list`؛ التوزيع الوارد يتجمع في معاملة الاستقبال تحت
  `<مجلد القاعدة>/files/<artifact>/v<version>/<name>` بعد
  تحقق الهاش، تصحية واحدة عند الاكتمال/الإشارة بحمولة ملخص
  (لا تصحية لكل قطعة)، وفشل التجميع/التعارض المحلي حالة
  ظاهرة في `file-list` وتصحية ملخص. رفع محظور/متجاوز/مسار
  هارب يُرفض قبل الختم.
- **المهارة `muse-bridge/1.5.0`** (§3 و§12 وبرومبتا التثبيت
  وREADME): القرارات أعلاه والحدود والأنواع المحظورة.

حدود صريحة: إصدار `receiving` مهجور (مُسلِّم اختفى وسط
القطع) يبقى ظاهرًا بلا انتهاء تلقائي — تنظيفه قرار احتفاظ
لاحق مع بقية الاحتفاظ. الإثبات الحي بين حسابين ما زال عند
المالك (فحص الحساب الثاني وتعليمة hook member-b)؛ هنا تكامل
محلي كامل ضد خدمة المايسترو الحقيقية. الأرشيفات (zip وغيره)
مسموحة نقلًا ولا تُفك تلقائيًا أبدًا؛ فكّها فعل عضو خارج
الجسر بمسؤوليته وفحصه.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go vet ./...          (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  cmd/client, cmd/maestro, internal/client, internal/files,
    internal/maestro, internal/mailbox, internal/memory,
    internal/protocol, internal/store, internal/task,
    prototype/wake               (11 حزمة، 169 اختبارًا)
$ ~/go/bin/go test -race ./internal/files/ ./internal/store/ \
    ./internal/maestro/ ./internal/client/ -count=1
ok  (الأربعة)
جديد: 4 اختبارات files (هاش/تجميع، حد/إشارة، traversal/محظور/
symlink/تعارض كتابة، صيغ صارمة) + 2 store (إصدارات/تعارض/
قانونية، سلامة قطع/هاش كاذب/إشارة/إعادة تسمية) + 1 تكامل
عميل كامل (رفع متعدد القطع ← مكتمل غير قانوني ← طلب مرفوض ←
قبول ← طلب ← تجميع مطابق البايتات وتصحية واحدة؛ محظور/
traversal/متجاوز مرفوض قبل الختم).
تجربة دخان بالملفين المبنيين: maestro init بمهارة 1.5.0 →
file-list = no artifacts → backup بمخطط v6 ومانيفست؛
client usage يعرض أوامر file-* الأربعة.
```

#### إصلاح موانع مراجعة PR #15 (2026-12-13)

أربعة موانع أُصلحت باختبارات انحدار شوهدت حمراء أولًا:
(1) أسماء الاعتماد بالجذع: أي لاحقة بفاصل بعد
`id_rsa`/`id_ed25519`/`id_ecdsa`/`id_dsa`/`credentials`/`.netrc`
محظورة (`id_rsa.bak`، `credentials.txt`/`yaml`)، و`.envrc`
ومتغيرات `.env-`/`.env_`/`.envrc.` (`.env-backup`)؛ الاستثناء
الوحيد مفتاح SSH العام `id_*.pub`. (2) محدّد الإشارة بلا
اعتماد فعلًا: باراميترات `api_key`/`apikey`/`api-key`/`auth`/
`authorization`/`X-Amz-Credential` وأخواتها مرفوضة في الاستعلام
**والفراغمنت** (`#token=…`)، و`repo:` صار تحليلًا صارمًا
لصيغة `repo:<owner>/<repo>@<rev>:<path>` فلا يتسع لـ
`user:pass@host` ولا ذيل استعلام/فراغمنت ولا URL مضمّن.
(3) سحر Mach-O بكل صوره: 32/64 بت بترتيبي البايتات والـfat
بترتيبيه (منه `fe ed fa cf` و`ce fa ed fe`). (4) إعادة الرفع
بنفس مفتاح عدم التكرار تستأنف بعد استهلاك إشعار التخصيص:
المانيفست المكرر يُلغى محليًا ولا يصل المايسترو، فالمسح صار
يشمل إشعارات `done` مربوطًا بمفتاح إشعار ظرف المانيفست نفسه
(لا إشعار رفع سابق)، وانتظار الاكتمال مقصور على
اكتمال/تعارض فلا يُخطئ التخصيص المستهلَك اكتمالًا؛ اختبار
تكامل: مانيفست فقط ← استهلاك التخصيص خارج الرفع ← إعادة رفع
بنفس المفتاح تكمل بلا إصدار ثانٍ، وإعادة ثالثة كذلك.

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة، 170 اختبارًا)
$ ~/go/bin/go test -race ./internal/files/ ./internal/client/ \
    ./internal/store/ ./internal/maestro/ -count=1
ok  (الأربعة)
```

## تحديث 2026-12-13: إعادة مراجعة PR #15 خضراء والدمج

أُعيدت مراجعة PR #15 (`task10-files`، الإصلاح `e1b9119` فوق
`45061af`) مستقلًا بقراءة الكود وفحص إضافي خارج اختبارات
الفرع، والحكم أخضر بلا مانع في الموانع الأربعة المصلحة،
فدُمج بتفويض المالك الصريح (اختبار الكود والدمج عند الخضرة):
دمج `14bf6a4` في 2026-12-13 02:41 القاهرة، و`--match-head-commit`
ثبّت أن المدموج هو `e1b9119` بعينه.

- **أسماء الاعتماد بالجذع**: `isCredentialName` يرفض أي لاحقة
  بفاصل (`.`/`-`/`_`) بعد `id_rsa`/`id_ed25519`/`id_ecdsa`/
  `id_dsa`/`credentials`/`.netrc` ومتغيرات `.env`/`.envrc`،
  والاستثناء الوحيد `id_*.pub`. فحص مستقل: `ID_RSA.BAK` و
  `id_rsa-old` و`credentials_2` و`.env_local` مرفوضة، و
  `id_rsa.pub` و`credentialing-guide.md` مقبولة.
- **محدّد إشارة بلا اعتماد**: `credentialParamKey` يغطي عائلات
  `api_key`/`apikey`/`api-key`/`auth`/`authorization`/
  `X-Amz-Credential` وأخواتها في الاستعلام والفراغمنت معًا،
  و`repo:` تحليل صارم `repo:<owner>/<repo>@<rev>:<path>` لا
  يتسع لـ`user:pass@host` ولا ذيل استعلام/فراغمنت ولا URL
  مضمّن. فحص مستقل أكّد الرفض والقبول السليم (`?author=me`
  و`?version=2#section` و`repo:` نظيف مقبولة).
- **سحر Mach-O**: الصور الثماني كلها (32/64 بت بترتيبي
  البايتات والـfat بترتيبيه) مرفوضة بالمحتوى؛ فحص مستقل
  مرّ على الثمانية عبر `Split`.
- **استئناف بعد استهلاك إشعار التخصيص**: المسح يشمل إشعارات
  `done` مربوطًا بمفتاح إشعار ظرف المانيفست نفسه، وانتظار
  الاكتمال مقصور على اكتمال/تعارض. اختبار التكامل
  `TestArtifactReuploadResumesAfterAllocationNoticeConsumed`
  (مع `TestArtifactUploadAcceptRequestAssemble`) PASS: إعادة
  رفع بنفس المفتاح تكمل بلا إصدار ثانٍ، وإعادة ثالثة كذلك.

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة)
$ ~/go/bin/go test -race ./... -count=1
ok  (11 حزمة، السباق على الكل لا الحزم الأربع فقط)
```

## تحديث 2026-12-13: Task 11 — مشروعات طويلة متعددة الخطوات (PR #16، دُمجت)

قرارات تنفيذ ضمن تفويض المالك ووثّقتها المهارة §13: المشروع
شجرة تبعيات دائمة عند المايسترو، وكل خطوة مهمة عادية بدورة
حياتها ومراجعتها وبواباتها؛ لا نوع رسالة جديدًا.

- **سجل المايسترو (مخطط v7)**: `projects` + `project_steps`
  (المواصفة كاملة: موجز/عضو أو مرشحون/حالة) +
  `project_step_deps` + `project_checkpoints` (إلحاقية بـtriggers:
  إنشاء/خطوة مقبولة/يدوية/إكمال/إلغاء، بعدّاد مقبول/كلي).
  حتى 64 خطوة؛ دورة/تبعية مجهولة أو ذاتية أو مكررة/خطوة
  مكررة/موجز فاسد/عضو مجهول أو مايسترو ترفض المواصفة كلها
  قبل أي تسجيل، ومهمة سابقة بمعرف خطوة حتمي
  (`<project>:<step>`) تعارض لا تبنّي صامت. إعادة الإنشاء
  بنفس المعرف والمواصفة (بصمة مواصفة) آمنة، وبمواصفة مختلفة
  تعارض. عدد المشروعات في مانيفست النسخ الاحتياطي ويُتحقق
  عند الاستعادة.
- **لا خطوة قبل تبعياتها المقبولة — في المعاملة لا بالاتفاق:**
  مهمة الخطوة لا تُنشأ ولا يُرسل إسنادها إلا بعد قبول كل
  تبعياتها بالمراجعة، وإنشاء المهمة وعلامة بدء الخطوة في
  معاملة التفعيل نفسها (استُخرج `createTaskTx` من `CreateTask`
  لهذا). خطوة منتظرة لا مهمة لها أصلًا. الخطوة الحساسة تنتظر
  بوابة المالك ثم قبول المراجعة قبل تحرير تبعياتها؛ موافقة
  البوابة وحدها لا تحرر شيئًا.
- **التسوية والاستئناف (`ReconcileProject`)**: معاملة واحدة
  تنقّط القبول الجديد مرة واحدة (حارسها انتقال حالة الخطوة)،
  تُكمل المشروع عند قبول الكل، وتفعّل الجاهز. تُستدعى عند
  قرار مراجعة وإلغاء/إعادة إسناد/حسم مصير ورفض بوابة مالك،
  وفي كل دورة خدمة، واستئناف كامل عند بدء الخدمة ويدويًا
  (`project-resume`): إعادة عرض إسنادات عالقة بنفس مفتاح عدم
  التكرار، توزيع متاحين، وإرسال مراجعة لم تُرسل — بلا تكرار
  خطوة أو نقطة أو مغلّف. غياب العضو لا يعيد إسنادًا تلقائيًا
  أبدًا: العالق يُصعَّد كالمعتاد والمايسترو يحسم،
  وnever-auto-retry بمصيره. فشل إرسال خطوة أو تسوية مشروع لا
  يوقف بقية الخطوات/المشروعات، والتنبيه المتكرر بنفس التفصيل
  لا يُعاد إشعاره كل دورة.
- **التجميع والتعثر**: roll-up محسوب من السجلات (مقبولة/جارية/
  جاهزة/منتظرة/متعثرة/نسبة) لا عدّاد محفوظ. تبعية مرفوضة/
  ملغاة/محسومة الحدوث أو عضو لم يعد مؤهلًا = تبعيات `blocked`
  بتنبيه محفوظ `project_blocked`، والتقدم والإكمال بتنبيهَي
  `project_progress`/`project_completed` لسطح المالك. التعافي
  بدورة الحياة على مهمة الخطوة (إعادة إسناد بعد رفض مجرّبة:
  القبول بعدها يحرر التبعية). الإلغاء بسبب مسجل ونقطة تفتيش
  يوقف التفعيل نهائيًا، والجارية تُلغى عبر سجل مهامها مع
  إبلاغ منفذيها، وما لا يقبل الإلغاء يُنبَّه به صراحة.
- **CLI**: `project-create --spec` (JSON صارم: حقول مجهولة
  مرفوضة)، `projects`، `project-show` (خطوات/نقاط/تجميع)،
  `project-resume [--project]`، `project-checkpoint`،
  `project-cancel`. **المهارة `muse-bridge/1.6.0`** (§13
  مشروعات، حدود المهارة §14) وبرومبتا التثبيت وREADME
  والمصطلحات (Project/Checkpoint).

حدود صريحة: المنفّذ لا يرى شجرة المشروع إلا بما في موجزه
(الخطوة `task.assign` عادي)؛ خطوتان جاهزتان لعضو واحد
تُسندان ويقبل واحدة (مهمة جارية واحدة)؛ ترتيب الجاهز معًا
بترتيب المواصفة. الإثبات الحي بين حسابين ما زال عند المالك؛
هنا تكامل محلي كامل ضد خدمة المايسترو الحقيقية، واستئناف
بعد إعادة فتح قاعدة البيانات مجرّب (انهيار بين حكم القبول
والتفعيل).

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة، 181 اختبارًا علويًا)
$ ~/go/bin/go test -race ./internal/store/ ./internal/maestro/ \
    ./cmd/maestro/ -count=1
ok  (الثلاثة)
جديد 11 اختبارًا: 7 store (ترتيب ماسة a→b,c→d: لا مهمة تبعية
قبل قبول كل تبعياتها ونقاط تفتيش بعدّاداتها؛ رفض DAG فاسد
بـ10 صور؛ إنشاء idempotent/تعارض؛ استئناف بعد إعادة فتح
القاعدة بلا تكرار + نقطة يدوية؛ تعثر بعد رفض وتحرير بعد
إعادة إسناد وقبول؛ خطوة حساسة عند البوابة؛ إلغاء يوقف
التفعيل ولو قُبلت الجارية بعده) + 3 maestro (تفعيل تلقائي
عند القبول وتنبيه تقدم 1/3 وإكمال 100%؛ استئناف بلا تكرار
مغلّف؛ تنبيه تعثر والتبعية تنتظر) + 1 CLI (مواصفة صارمة:
دورة وحقل مجهول مرفوضان، إلغاء يلغي مهمة الخطوة الجارية).
تجربة دخان بالملف المبني: init بمهارة 1.6.0 → projects =
no projects → backup بمخطط v7؛ usage يعرض أوامر project-*.
```

### مراجعة مستقلة ودمج PR #16 (2026-12-13)

مراجع مستقل قرأ `internal/store/projects.go` و
`internal/maestro/projects.go` و`cmd/maestro/projects.go` كاملة
وdiff التكامل (store/tasks استخراج `createTaskTx`، مخطط v7،
backup/restore، نقاط استدعاء التسوية في reviews/owner/tasks/
دورة الخدمة) قبل التشغيل. لا مانع: بوابة التبعية في معاملة
التفعيل نفسها (لا مهمة لخطوة منتظرة)، نقاط التفتيش إلحاقية
وتنقيط القبول مرة واحدة بحارس انتقال الحالة، الاستئناف
idempotent ويعيد عرض العالق دون إعادة إسناد تلقائية، والإلغاء
يوقف التفعيل وينبّه بما لا يقبل الإلغاء. دُمج PR #16 في
`main` بكوميت الدمج `b87d7e1` (2026-12-13T00:54:48Z).

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة)
$ ~/go/bin/go test -race ./internal/store/ ./internal/maestro/ \
    ./cmd/maestro/ -count=1
ok  (الثلاثة)
$ ~/go/bin/go test -race ./... -count=1
ok  (11 حزمة، السباق على الكل)
```

## تحديث 2026-12-13: Task 12 — واجهة MCP فوق الجسر (PR #17، دُمجت)

واجهة MCP لوكيل **مستيقظ** فقط: **MCP لا يصحّي أحدًا** — لا
حلقة سحب، لا مطالبة طابور، لا انتظار رد؛ التوصيل والتصحية
يبقيان للعميل الدائم وhook الخمس ثوانٍ (ADR-0003). كل أداة
تنتج مغلّف المسار الأصلي نفسه ثم تقف.

- **حد الوحدة:** `internal/mcp/` وحدة Go منفصلة
  (`internal/mcp/go.mod`)، والتبعية الوحيدة الجديدة هي SDK
  الرسمي `github.com/modelcontextprotocol/go-sdk` v1.9.1
  محصورة فيها؛ `go.mod`/`go.sum` القلب بلا أي تغيير وبلا أي
  تبعية MCP (ADR-0004). القلب لا يستورد الوحدة ولا يعرفها.
- **الأدوات الخمس:** `send_task` (مايسترو فقط، عبر
  `AssignTask`: سجل دورة الحياة أولًا، والحساس يقف عند بوابة
  المالك بلا مغلّف)، `ask_memory` (مايسترو أو عضو، وعند العضو
  لقرين مثبّت فقط)، `submit_result` و`review_verdict` (عضو
  فقط، للمايسترو بالبناء لا لمراجع آخر، عبر `client.Send`)،
  `team_status` بنطاق المضيف (قائمة ومهام عند المايسترو؛ نفس
  وأقران مثبّتون وطابور عند العضو، بلا مفاتيح ولا بصمات).
- **الهوية هي المضيف فقط:** لا حقل مرسِل/فاعل في أي مخطط
  فالانتحال مستحيل بنيويًا، والمايسترو لا يفبرك نتيجة أو حكم
  عضو، والعضو لا يُسند، وموافقة المالك ليست وسيط أداة
  (`owner_approval`/`plan_revision` لا يقبلها `send_task`؛
  `AssignTask` يسجل حالة البوابة بنفسه).
- **الملف التنفيذي `bridge-mcp`** (`internal/mcp/cmd/bridge-mcp`):
  `--role maestro|member`، stdio محلي (حد العملية وملف هوية
  0600) أو HTTP streamable برمز Bearer من `BRIDGE_MCP_TOKEN`
  فقط (32 بايت على الأقل وإلا رفض بدء؛ مقارنة ثابتة الزمن؛
  بلا رمز/خطأ = 401 قبل أي أداة) وربط loopback افتراضيًا
  وغيره بـ`--allow-remote` صريح فقط. وثيقة الموصل
  `internal/mcp/CONNECTOR.md`، والمهارة `muse-bridge/1.7.0`
  (§14 MCP، وحدود المهارة صارت §15) وبرومبتا التثبيت وREADME.
- حدود صريحة: `ask_memory` لا يرجع بإجابة (الإجابة مغلّف يصل
  عبر الجسر ويصحّي العميل الدائم وكيله)؛ عملية MCP بجانب خدمة
  المايسترو/عميل العضو على نفس SQLite هي نمط CLI بجانب serve
  القائم؛ الإثبات الحي بين حسابين يبقى مع فحص الحساب الثاني
  عند المالك — هنا `list-tools`/`call-tool` ضد خدمة مايسترو
  حقيقية وعميلَي عضو حقيقيين محليًا.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ cd internal/mcp && ~/go/bin/go test ./...   (قبل التنفيذ: FAIL no non-test Go files)
$ ~/go/bin/gofmt -l .            (نظيف، القلب والوحدة)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (القلب، ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة قلب، go.mod/go.sum بلا تغيير)
$ cd internal/mcp && ~/go/bin/go vet ./... && ~/go/bin/go test ./... -count=1
ok  muse-maestro-bridge/internal/mcp
ok  muse-maestro-bridge/internal/mcp/cmd/bridge-mcp   (8 اختبارات جديدة)
$ ~/go/bin/go test -race ./... -count=1   (وحدة MCP: الحزمتان ok)
جديد: مخططات الأدوات الخمس بالضبط (حقول إلزامية، لا
from/owner_approval/actor/token)؛ مايسترو send_task ينتج
task.assign مختومًا يُفتح ويُحلَّل وowner_approval
not_required، والحساس awaiting_owner_approval بلا مغلّف؛
ask_memory مغلّف memory.ask وإعادة بنفس المفتاح duplicate
نفس المعرف؛ عضو submit_result ومراجع review_verdict يندمجان
على مغلّف client.Send الأصلي بنفس مفتاح عدم التكرار
(duplicate=true، نفس envelope_id، الحمولة تُفتح عند
المايسترو وتُحلَّل)؛ رفض الاتجاهين (عضو send_task، مايسترو
submit_result/review_verdict) بلا مغلّفات؛ مدخلات فاسدة
(حساسية/نطاق مجهولان، سؤال فارغ، قرين مجهول، repair بلا
findings) مرفوضة بلا طابور؛ HTTP auth: بلا رمز/خطأ/بلا
Bearer = 401، الصحيح = 200، رمز قصير/فارغ يرفض البدء؛
ربط HTTP غير loopback مرفوض بلا --allow-remote.
تجربة دخان بالملفين المبنيين: maestro init بمهارة 1.7.0 ثم
bridge-mcp --role maestro عبر stdio: initialize يرد
muse-maestro-bridge 1.7.0، tools/list = الأدوات الخمس،
team_status يرجع القائمة، وsubmit_result عند المايسترو
isError forbidden.
```

### مراجعة مستقلة ودمج PR #17 (2026-12-13)

مراجع مستقل قرأ `internal/mcp/mcp.go` و`maestro.go` و
`member.go` و`cmd/bridge-mcp/main.go` كاملة وdiff الخطة
والمهارة والبرومبتين، وتحقق من حد الوحدة والهوية والبوابة
ضد الخطة (Task 12) قبل التشغيل. لا مانع: الأدوات الخمس
بالضبط (`send_task`/`ask_memory`/`submit_result`/
`review_verdict`/`team_status`) ولا حقل مرسِل/فاعل/
`owner_approval` في أي مخطط فالهوية هوية المضيف فقط؛
`send_task` مايسترو فقط عبر `AssignTask` الذي يفرض حالة
البوابة بنفسه (الحساس `awaiting_owner_approval` بلا مغلّف
وتنبيهه محفوظ في القاعدة)، و`submit_result`/
`review_verdict` عضو فقط وللمايسترو بالبناء عبر
`client.Send`، و`ask_memory` عند العضو لقرين مثبّت،
و`team_status` بنطاق المضيف بلا مفاتيح ولا بصمات؛ SDK
الرسمي v1.9.1 محصور في وحدة `internal/mcp` المنفصلة
و`go.mod`/`go.sum` القلب بلا تغيير ولا استيراد MCP خارجه؛
HTTP برمز Bearer ≥32 بايت من البيئة ومقارنة ثابتة الزمن
وربط loopback افتراضيًا؛ لا حلقة سحب ولا مطالبة ولا انتظار
رد — MCP لا يصحّي أحدًا. دُمج PR #17 في `main` بكوميت
الدمج `b0b3e02` (2026-12-13T01:02:45Z).

```text
$ ~/go/bin/gofmt -l .            (نظيف، القلب والوحدة)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (القلب، ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (11 حزمة قلب)
$ ~/go/bin/go test -race ./... -count=1
ok  (11 حزمة قلب، السباق على الكل)
$ cd internal/mcp && ~/go/bin/go build ./... && ~/go/bin/go vet ./...
(ناجح) && ~/go/bin/go test ./... -count=1 -v
ok  muse-maestro-bridge/internal/mcp            (6 اختبارات)
ok  muse-maestro-bridge/internal/mcp/cmd/bridge-mcp  (اختباران)
$ ~/go/bin/go test -race ./... -count=1   (وحدة MCP: الحزمتان ok)
```

## تحديث 2026-12-13: Task 13 — تقوية وإطلاق

على فرع `task13-hardening` (PR هدفه main؛ لا دمج إلا بعد مراجعة
مستقلة خضراء وبأمر المالك). مهارة `muse-bridge/1.8.0`:

- **تحديثات موقّعة بمفتاح منفصل مثبّت البصمة** (`internal/update`،
  ADR-0006 §3): مفتاح Ed25519 منفصل عن هوية المايسترو اليومية،
  ملف 0600 خارج المستودع عند المايسترو فقط ولا يسافر عبر الجسر.
  مانيفست موقّع (نوع skill/client/maestro، نسخة، هاش SHA-256
  وحجم كل ملف، انتهاء، علامة rollback) بصيغة قانونية محددة
  الطول وفك صارم. العضو يثبّت بصمة المفتاح من برومبت التثبيت
  (`client init --update-public-file/--update-fingerprint` أو
  `client update-pin`، والاستبدال بـ`--replace` من برومبت مالك
  جديد فقط) ويتحقق قبل التثبيت (`client update-verify`):
  غير الموقّع/مجهول المصدر/المعدَّل/المنتهي يُرفض، والتخفيض
  لا يمر إلا بمانيفست rollback موقّع معلن للمالك، وأعلى نسخة
  متحقق منها لكل نوع محفوظة فإعادة تشغيل مانيفست قديم تخفيض
  مرفوض. `maestro update-keygen/update-public/update-sign/
  update-verify`. التحقق لا يثبّت شيئًا بنفسه؛ التثبيت خطوة
  البرومبت بعد إعلان المالك.
- **إلغاء دعوات**: `maestro invite-revoke --member --reason`
  (المتجر كان يملك RevokeInvite؛ الآن سطح CLI)؛ الملغاة تُرفض
  عند الانضمام مُدقَّقة بلا سر في السجل، ودعوة جديدة بعدها
  تعمل — الإلغاء للدعوة لا حظر للعضو.
- **حدود تشغيل/حصص** (`internal/store/limits.go`،
  `maestro limits [--set]`): افتراضي أعضاء 16، مهام نشطة 100،
  مشروعات نشطة 20، طابور غير مُقرّ لكل عضو 1000، دعوات/ساعة
  20، محاولات انضمام فاشلة/ساعة 30 قبل rate-limit. محفوظة في
  meta القاعدة ومُدقَّقة عند التغيير، ومفروضة داخل معاملات
  المتجر (تسجيل/انضمام، إنشاء مهمة/مشروع، قبول مغلّف، إصدار
  دعوة قبل استهلاك موافقتها، انضمام بعد فشل متكرر بلا حرق
  دعوة صحيحة). الرفض `ErrQuotaExceeded` مرئي ومُدقَّق
  `quota.exceeded`؛ التكرار تحت طابور ممتلئ يبقى duplicate،
  و`owner.override` يتجاوز سقف الطابور حتى لا يُحبس الإيقاف.
  صفر ليس «بلا حد»: التحقق يشترط قيمًا موجبة. حدود العميل:
  max-pending ≤1000 وmax-concurrent ≤16 وسقف صادر صلب 1000.
  قرار المالك لقيمه الخاصة ما زال بوابته (خطة، بوابة 5)؛
  الافتراضي أعلاه لحين ضبطه من برومبت المايسترو.
- **مهارة قديمة تمنع حساس**: أقل من `muse-bridge/1.8.0`
  (`protocol.MinSensitiveSkillVersion`) يُرفض من تنفيذ الحساس
  ومن مقعد مراجعته في سجل المايسترو (`ErrStaleSkill`، تنبيه
  محفوظ `stale_skill` عند الإسناد وفي فحص التنبيهات الدوري
  ويُمسح عند التحديث)؛ الشغل العادي يستمر، وبعد التحديث
  وإعادة الإعلان يمر الحساس لبوابة المالك كالمعتاد.
- **تدريبات فشل** (`internal/maestro/drills_test.go`، خمسة
  بأسمائها): إعادة تشغيل مايسترو وسط مشروع (إغلاق القاعدة
  وإعادة فتحها وخدمة جديدة وResume بلا تكرار خطوة/نقطة/
  مغلّف وسلسلة تدقيق سليمة)، عضو غائب يعود (طابور دائم وتنبيه
  غياب ثم إعلان عودة وتسليم واحد بالضبط ومسح التنبيه)، مهارة
  قديمة تمنع حساس (لا مهمة ولا مغلّف وتنبيه، ثم تحديث فيمر)،
  دعوة ملغاة تُرفض (لا تسجيل، ودعوة جديدة تعمل)، ونهاية-لنهاية
  (مهمة عامة → قبول → تدخل مالك منقول يضيّق وسطها → تقدم على
  الخطة القديمة مرفوض مُسجَّل → استئناف بمراجعة خطة 2 → نتيجة
  → مراجعة قبول → ملخص `task_accepted` لسطح المالك).
- **متانة عميل**: تراجع باهتزاز عند فشل الصندوق (لا تزامن
  إعادة محاولات الفريق)، سقف صادر صلب، حدود إعداد محققة،
  وبصمة مفتاح التحديث والنسخ المتحقق منها في `client status`.
  حدّ البقاء بعد استبدال الجهاز الافتراضي كما هو مصرّح في
  البرومبتين (عملية خلفية مقابل systemd) — لم يتغير.
- **تصليب Worker rate-limit**: فحص قراءة فقط عبر موصل
  Cloudflare (توكن نشط؛ سكربت `muse-bridge-mailbox` ربطه
  الوحيد D1 `DB` ولا أسرار). النسخة المصلبة في `mailbox/`
  (انضمام 10 فشل/عضو/10د ← 429 بلا حرق دعوة، مصادقة 30
  فشل/IP مهشّش/10د ← 429، إرسال 300/مرسل/دقيقة ← 429،
  `claimed_member` منظّف) باختبارات node خضراء ودليل نشر
  وتراجع في `mailbox/README.md`. **لم تُنشر فوق الخدمة الحية**:
  نص السكربت الحي لا يُجلب عبر الموصل بصيغة قابلة للمقارنة،
  فلا دليل تطابق مع نموذج المستودع، والنشر الأعمى قد يمس خدمة
  قائمة — النشر خطوة بموافقة المالك بنفس الربطات وبلا ترحيل
  مخطط، والتراجع إعادة نشر النموذج.
- **README نهائي ببرومبتين** وبرومبتا التثبيت محدّثتان (مفتاح
  تحديث، حدود تشغيل، إلغاء دعوة، تحقق قبل تثبيت تحديث) ومهارة
  1.8.0 (§11 تحديث موقّع، §15 حدود وإطلاق).

حدود صريحة: الإطلاق الكامل بخمسة حسابات ينتظر المالك (لصق
البرومبتين في كل حساب، زرع دعوات الصندوق، تأكيد بصمات، ضبط
حدود/هدوء إن أراد غير الافتراضي، ونشر Worker المصلب)؛ الفحص
الحي من حساب ثانٍ ما زال عنده. مفتاح التحديث عند حساب
المايسترو: اختراق الحساب يخترق الجذر وعلاجه برومبت جديد
(ADR-0006) — لا جذر خارجي يُدّعى.

#### أدلة التحقق (2026-12-13، TDD: الاختبارات كُتبت أولًا وشوهدت حمراء)

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (13 حزمة، 206 اختبارات علوية)
$ ~/go/bin/go test -race ./internal/update/ ./internal/store/ \
    ./internal/maestro/ ./internal/client/ ./cmd/maestro/ \
    ./cmd/client/ -count=1
ok  (الستة)
$ cd internal/mcp && ~/go/bin/go build ./... && ~/go/bin/go vet ./... \
    && ~/go/bin/go test ./... -count=1
ok  (الحزمتان)
$ node --test mailbox/worker.test.mjs
pass 3 / fail 0
$ ~/go/bin/go test ./internal/maestro/ -run TestDrill -v
--- PASS: TestDrillMaestroRestartMidProject
--- PASS: TestDrillMemberOfflineThenReturns
--- PASS: TestDrillStaleSkillBlockedFromSensitive
--- PASS: TestDrillRevokedInviteRejected
--- PASS: TestDrillEndToEndOwnerTaskWithIntervention
تجربة دخان بالملفين المبنيين: maestro init بمهارة 1.8.0 →
update-keygen (0600) → update-sign مهارة 1.8.0 → client init
ببصمتَي مايسترو وتحديث ومهارة 1.7.0 → client update-verify
ناجح → status يعرض بصمة التحديث والنسخة المتحقق منها →
maestro limits يعرض الافتراضي. SMOKE-OK
فحص Cloudflare قراءة فقط: توكن نشط؛ muse-bridge-mailbox
ربط D1 وحيد ولا أسرار؛ لم يُنشر شيء فوق الحي.
```

إصلاحات مراجعة PR #18 (2026-12-13، نفس الفرع، بلا دمج):
`maestro limits --set` الجزئي يبذر من الحدود المحفوظة فلا يعيد
الباقي للافتراضي (اختبار ضبط جزئي متتالٍ في CLI)؛ سبب
`invite-revoke` يصل سجل التدقيق `invite.revoked` (المتجر يشترط
سببًا غير فارغ ≤512)؛ و`update.Verify` يرفض مانيفست بلا ملفات
أو بلا انتهاء ولو موقّعًا صحيحًا (`NewManifest` يرفض انتهاءً
صفريًا أصلًا)، والنسخة الحالية غير القابلة للتحليل تُفشل مغلقًا
`ErrDowngrade` بدل تجاوز فحص التخفيض (rollback الموقّع يمر).
أدلة: gofmt نظيف؛ build/vet/test/race للوحدة الأساسية كلها
خضراء، وحدة MCP build/vet/test/race خضراء، وWorker
`node --test mailbox/worker.test.mjs` pass 3 / fail 0.

### إعادة مراجعة ودمج PR #18 (2026-12-13)

مراجع مستقل أعاد فحص إصلاحات المراجعة عند `2bfd325` على فرع
`task13-hardening` قبل الدمج: `maestro limits --set` الجزئي
يبذر من الحدود المحفوظة (`OperatingLimits()` ثم `fs.Visit`
للأعلام المعطاة فقط) فلا يعيد الباقي للافتراضي، وقيمة صريحة
غير موجبة ترفضها `validate` في المتجر؛ سبب `invite-revoke`
يمر من CLI إلى `store.RevokeInvite` ويصل سجل التدقيق
`invite.revoked` في `detail.reason`، والمتجر يشترط سببًا غير
فارغ ≤512 وكل المستدعين محدّثون؛ و`update.Verify` يرفض قبل
فحص التوقيع مانيفست بلا ملفات (0 أو >64) أو بانتهاء صفري ولو
موقّعًا صحيحًا، و`NewManifest` يرفض الانتهاء الصفري أصلًا،
والنسخة الحالية غير القابلة للتحليل تُفشل مغلقًا
`ErrDowngrade` بدل تجاوز فحص التخفيض، مع بقاء التثبيت الجديد
(نسخة حالية فارغة) وrollback الموقّع مارّين. لا مانع. دُمج
PR #18 في `main` بكوميت الدمج `3017074`
(2026-12-13T01:21:27Z).

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go build ./... && ~/go/bin/go vet ./...   (القلب، ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (12 حزمة قلب + جذر بلا اختبارات)
$ ~/go/bin/go test -race ./... -count=1
ok  (12 حزمة قلب، السباق على الكل)
$ cd internal/mcp && ~/go/bin/go build ./... && ~/go/bin/go vet ./...
(ناجح) && ~/go/bin/go test ./... -count=1
ok  muse-maestro-bridge/internal/mcp
ok  muse-maestro-bridge/internal/mcp/cmd/bridge-mcp
$ ~/go/bin/go test -race ./... -count=1   (وحدة MCP: الحزمتان ok)
$ node --test mailbox/worker.test.mjs
pass 3 / fail 0
مستهدف: TestHardeningCLI وTestRevokedInviteRejectedAndAudited
وTestVerifyRejectsEmptyNoExpiryAndUnparseableCurrent — PASS.
```

## تحديث 2026-12-13: README إنجليزي وتدفق تثبيت المايسترو أولًا

بأمر المالك 2026-12-13: README صار بالإنجليزية شارحًا المشروع
والمعمارية والحالة المثبتة حيًا بصدق (بوابة مزدوجة، تصحية
15.467 ثانية ثم 11.3–35.6 ثانية في تجربة السبع رسائل، تنفيذ
المحتوى غير مثبت بعد) والحدود المعروفة، مع برومبتَي التثبيت
مضمّنتين كاملتين قابلتين للنسخ بخانات `{{...}}` فقط بلا أسرار؛
وحُدّث برومبتا التثبيت بتفويض شامل بالصلاحيات يشمل تثبيت سلسلة
أدوات Go الرسمية (إصدار يوافق `go.mod`، تحقق SHA-256، في
`~/go`) عند غيابها ثم إكمال التثبيت بنفس الدعوات، وقرار وصول
المستودع الخاص، وإيقاف عميل/hook البوابة بعد الانضمام الرسمي،
وتنفيذ مضمون مهام الجسر لا إيصالات فقط؛ ووُثّق تدفق «المايسترو
أولًا» فيرد بأنه تثبّت تمامًا مع برومبتات عملاء مملوءة. على فرع
`docs/english-readme-install-flow`، PR هدفه main، بلا دمج حتى
مراجعة مستقلة.

## تحديث 2026-12-13: حضور الأعضاء وفتح شات جانبي (chat.open)

بأمر المالك 2026-12-13، على فرع `feat/presence-chat-open`؛
كان مكدّسًا فوق `docs/english-readme-install-flow` (PR #19)،
وبعد دمج PR #19 في `main` (`ecb3e06`) أُعيد بناء الفرع فوق
`main` الحالي وحُلّت تعارضات التوثيق محافظةً على الترجمة
الإنجليزية ودليل قيم التثبيت والأمثلة من PR #19، مع رفع كل
الإشارات الحية لنسخة المهارة (بما فيها صفوف دليل القيم
الجديدة) إلى `muse-bridge/1.9.0`. PR #20 هدفه `main` بلا
دمج حتى مراجعة مستقلة. مهارة `muse-bridge/1.9.0` (الأرضية الحساسة رُفعت معها
كالمعتاد؛ كل الإشارات الحية حُدّثت: المهارة وREADME وبرومبتا
التثبيت وMCP).

- **الحضور:** مخطط v8 يضيف `last_announce_at`/`last_heartbeat_at`
  منفصلين (الصفوف القديمة NULL حتى إعلان/نبض جديد، بلا ختم
  مختلق)؛ أي مغلّف موثّق من عضو يحدّث `last_seen_at` (لا التكرار
  المُعاد). `maestro presence` يعرض لكل عضو: مؤكد؟ دور، نسخة
  مهارة، آخر إعلان ونبض بحداثتهما، آخر ظهور، مهام جارية، وحالة
  بعتبات مطبوعة وموثقة: present = شوهد خلال 15 دقيقة (نافذة
  توزيع طابور المتاحين نفسها)، stale = خلال ساعة، absent =
  أقدم/أبدًا/ملغى. التوزيع (`task-assign --available` و
  `task-dispatch`) للحاضرين فقط — كان مشروطًا بالحداثة أصلًا
  وصار الاسم والعتبة واحدًا؛ الإسناد الاسمي لغائب يبقى طابورًا
  دائمًا مع تنبيه CLI صريح. غياب عضو بمهمة
  assigned/running/repair يصعّدها `task-check-stuck` بسبب
  `member_absent` وتنبيه محفوظ، ولا إعادة توزيع صامتة أبدًا:
  إعادة التوزيع بعد التصعيد فقط بقرار `task-reassign` المسجل
  (وnever-auto-retry يبقى outcome_unknown). تنبيه
  `member_absent` لا يطلق على حاضر.
- **chat.open:** ثلاثة أنواع في المجموعة المغلقة
  (`chat.open`/`chat.opened`/`chat.unavailable`) بصيغ صارمة في
  `internal/chat` كأنواع task/review (حقول topic/purpose/task_id
  اختياري مربوط بمهمة المغلّف؛ الرد بعنوان/معرف شات إن وجد أو
  reason_code مغلق القائمة). الاتجاه مفروض عند الطرفين:
  المايسترو يطلب فقط، والردود للمايسترو فقط؛ generic send لا
  يحملها. أوامر: `maestro chat-open --member --topic --purpose
  [--task]` و`client chat-opened`/`client chat-unavailable`؛
  عدم التوفر يرفع تنبيه `chat_unavailable` محفوظًا. `chat.open`
  شغل جديد عند العضو (هدوء/حمل يرفضان مرئيًا). تعليمة المهارة
  §17 بالإنجليزية: إن توفرت أداة فتح شات جانبي في حساب العضو
  استخدمها بعنوان الموضوع وبلّغ، وإلا صرّح بالتعذر واعمل في
  دور التصحية الحالي واطلب من المالك فتح الشات. الحد موثق
  بصراحة في README والمهارة: وثائق Muse المحلية لا تصف API
  لوكيل مصحّى/خلفي يفتح شاتًا جانبيًا (الشاتات الجانبية
  موثقة كمحادثات ينظمها المستخدم)، فالقدرة تُثبت برد
  `chat.opened` فقط ولا تُفترض.
- اختبارات TDD لكل سلوك جديد (صيغ صارمة، اتجاهات، عتبات
  حضور، تخطي stale في التوزيع، تصعيد غائب بلا إعادة توزيع،
  نشاط يحدّث الحضور، CLI). ملحوظة سلوك: نتيجة العضو صارت
  تحدّث حضوره فيُوزَّع له فورًا عند تحرره؛ حُدّث اختبار
  التوزيع القديم ليعكس ذلك صراحة.
- إصلاح عيب مانع من مراجعة PR #20 (2026-12-13): إعادة تشغيل
  مغلّف heartbeat (أو announce) قديم مكرر كانت تحدّث
  `last_heartbeat_at`/`last_announce_at` و`last_seen_at` فتُحيي
  حضور عضو غائب وتمسح تنبيه `member_absent` وتطلق توزيعًا،
  لأن `submitHeartbeat`/`submitAnnounce` تجاهلا
  `accepted.Duplicate`. الآن التكرار بلا أي أثر جانبي للحضور
  (إعادة عرض البريد غير المؤكد عند announce مكرر باقية كإعادة
  عرض تأكيد accept)، واختبار regression
  `TestReplayedHeartbeatDoesNotRevivePresence` يثبت أن replay
  بعد ساعتين يبقي العضو absent بختمين بلا تغيير وتنبيه قائم،
  وأن نبضًا جديدًا فعليًا يعيد الحضور.

```text
$ ~/go/bin/gofmt -l .            (نظيف)
$ ~/go/bin/go vet ./...          (ناجح)
$ ~/go/bin/go test ./... -count=1
ok  (13 حزمة قلب + prototype + جذر بلا اختبارات)
$ ~/go/bin/go test -race ./internal/chat/ ./internal/store/ \
    ./internal/maestro/ ./internal/client/ ./cmd/maestro/ ./cmd/client/
ok  (الحزم الست)
$ cd internal/mcp && ~/go/bin/go vet ./... && ~/go/bin/go test ./... -count=1
ok  muse-maestro-bridge/internal/mcp
ok  muse-maestro-bridge/internal/mcp/cmd/bridge-mcp
$ node --test mailbox/worker.test.mjs
pass 3 / fail 0
```

بعد إعادة البناء فوق `main` (`ecb3e06`) أُعيد التشغيل
2026-12-13: `gofmt -l .` نظيف، `go vet ./...` ناجح،
`go test ./... -count=1` أخضر (13 حزمة + prototype)، وحدة
MCP vet/test خضراء، و`node --test mailbox/worker.test.mjs`
pass 3 / fail 0. كود Go مطابق حرفيًا لكوميت ما قبل إعادة
البناء (`3a6dd24`)؛ الفروق توثيق فقط.

## تحديث 2026-12-13: وحدة تعلّم DSPy جانبية (تجربة، فرع feat/dspy-learning-sidecar)

بموافقة المالك الصريحة 2026-12-13 05:54: `sidecar/` بايثون/DSPy عند
المايسترو فقط، دفعات خارج وقت التنفيذ، تصدير قراءة-فقط (mode=ro +
allowlist أعمدة) لعينة آثار ونتائج مراجعة بلا سجلات خام عملاء (لا
عناوين ولا نص موجز ولا أسماء أعضاء؛ مرجع المهمة هاش مقصوص). مقياس:
قبول أول مرة/جولات إصلاح/زمن/صحة تصنيف حساسية (اتجاه نقص التصنيف
فقط). قالب واحد أولًا: موجز `task.assign`؛ أمثلة من المقبول أول مرة؛
روبرك بنيوي وقت التجميع ومقياس النتائج بعد النشر. القوالب ترجع
بمراجعة + تحديث موقّع (internal/update) لا تعديل صامت، والكتابة في
skill/prompts مرفوضة بالكود. سقف مفروض بالكود: 200 استدعاء/5 دولارات
تقديريًا للتشغيلة، يُخصم قبل كل استدعاء LM؛ لا مفاتيح في المستودع
(بيئة فقط + علم صريح). العائق: لا قاعدة مايسترو بآثار حقيقية موسومة
بعد (تنفيذ المحتوى غير مثبت)؛ القياس الأولي على 240 مثالًا تركيبيًا
موسومًا: قبول أول مرة 0.596، إصلاح 0.717، صحة تصنيف 0.975، مركّب
0.694 — إثبات خط لا تعلّم. حجم العينة المطلوب: ~358 مهمة موسومة لكل
ذراع لكشف +10 نقاط قبول أول مرة من أساس 0.60. توثيق إنجليزي في
sidecar/README.md + ADR-0007 ومقارنة dspy-go مؤجلة. اختبارات Python
(16، مع/بدون DSPy) وgo test خضراء. PR مكدّس هدفه main، بلا دمج.

### إصلاح عيب مانع في تصدير DSPy (2026-12-13، نفس الفرع، PR #21)

التصدير من قاعدة مايسترو حقيقية الشكل كان ينتج **صفر أمثلة موسومة**:
كان يستنتج القبول أول مرة من `review_rounds.decision`، وهي تبقى `''`
في قرار الإجماع ولا تُكتب إلا في كسر تعادل المايسترو/قرار المالك/
إعادة قرار بعد خفض الحساسية؛ النتيجة الفعلية في `review_rounds.state`
(accepted/repair/rejected/escalated_owner). fixture الاختبار الأصلي
اخترع `state='closed'` + `decision='accept'` فخبّى العيب. الإصلاح:
الوسم من أول جولة وصلت لحكم (تخطّي open/tie_break/cancelled/
superseded)، عدّاد الإصلاح موسوم فقط بعد حكم، والزمن من الإنشاء
للحكم النهائي (None أثناء التنفيذ). اختبارات جديدة بمخطط حرفي من
`internal/store/store.go` وصفوف بشكل Go، منها قاعدة تركيبية 240 مهمة
بالمخطط الحقيقي تُصدَّر عبر المسار الفعلي: 240/240 موسومة، قبول أول
مرة 0.592، إصلاح 0.617 (السقف الحقيقي 2 ثم تصعيد)، وسيط زمن 18955ث،
صحة تصنيف 0.954، مركّب 0.700؛ DummyLM: 4 عروض من 142 مقبولًا أول
مرة، 4 استدعاءات. القياس إثبات خط على قاعدة تركيبية لا آثار حقيقية.
لا دمج — بانتظار مراجعة مستقلة.
