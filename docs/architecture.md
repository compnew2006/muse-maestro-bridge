# Architecture, status, and limits

[← Back to README](../README.md)

## Architecture

```text
 Owner (human, highest authority)
   |  direct intervention in any member chat; follow-up in maestro chat
   v
 Maestro account                          Member accounts (worker / reviewer)
 +-------------------------------+        +-------------------------------+
 | maestro service (Go binary)   |        | client daemon (Go binary)     |
 | - roster, roles, fingerprints |        | - durable local queue         |
 | - durable task queue (SQLite) |        | - pinned maestro fingerprint  |
 | - audit log (hash-chained)    |        | - wake hook adapter (5 s)     |
 | - collaboration traces        |        +---------------+---------------+
 | - review rounds, owner gates  |                        | wake hook
 +---------------+---------------+                        v
                 |                                member agent (any assistant)
                 |   signed, payload-encrypted envelopes,
                 |   relayed through the mailbox
                 v
 +---------------------------------------------------------------+
 | Owner-owned mailbox relay (transport only, ADR-0014):        |
 | self-hosted cmd/relay on the owner's server (SQLite queue,   |
 | WebSocket push), Cloudflare Worker as legacy/rollback.       |
 | Sees ciphertext + metadata. No inbound address is assumed     |
 | on any member; both sides subscribe for push, poll rarely.   |
 +---------------------------------------------------------------+
```

- **Maestro as host.** One account hosts the registry and the record:
  roster and roles, task lifecycle, review rounds, owner-approval gates,
  file versions, long projects, operating limits, and an append-only,
  hash-chained audit log with an external anchor the owner keeps in chat.
- **Members as clients.** Each member runs a persistent client that
  subscribes to relay push (ADR-0014; rare fallback poll, and the
  configured poll interval against a legacy relay without push),
  writes incoming envelopes to a durable local queue *before*
  acknowledging them, deduplicates redelivery, re-announces on reconnect
  so missed mail is re-offered, and does not accept new work visibly (never
  silently) when over its load cap or inside quiet hours.
- **Owner-owned mailbox relay.** Member environments have no documented stable
  inbound address, so transport goes through an owner-owned mailbox
  relay (ADR-0005): since ADR-0014 the self-hosted `cmd/relay` on the
  owner's server (durable SQLite queue, identical HTTP contract,
  WebSocket push on `GET /ws`), with the Cloudflare Worker mailbox as
  the legacy/rollback deployment speaking the same contract and
  tokens. It is a relay, not a
  trust root: envelopes are Ed25519-signed and payload-encrypted to the
  recipient (X25519 + HKDF-SHA256 + AES-256-GCM), so the mailbox sees
  ciphertext and metadata only. Joining the mailbox uses a one-time
  invite the owner seeds; joining the bridge protocol uses a separate
  one-time invite that travels sealed to the fingerprint-pinned maestro.
- **5-second wake hook.** The client daemon only receives and queues. A
  Muse hook polls the durable local queue every 5 seconds (the documented
  minimum interval) and wakes a worker agent with exactly one claimed
  message plus `done` / `release` / `touch` instructions (ADR-0003).
  `owner.override` wakes first and sits outside load caps and quiet hours.
  MCP is an interface for an already-awake agent; it wakes nobody.
- **RoMem-lite memory.** A memory question returns a structured insight —
  answer + source + date + confidence + scope (`private` / `pairwise` /
  `subteam`) — or a declined answer with a closed generic reason. Raw records,
  chat transcripts, and memory files never travel. Payload shape is
  enforced technically at both reading ends; what cannot be enforced is
  raw text pasted inside the answer itself, so scope protection is also a
  skill obligation, stated as such (ADR-0002).
- **Agent Contract Protocol (ADR-0008).** Every assignment carries a
  contract declared before execution: a stable `context_handle`, file
  scope, tools, time budget, allowed actions, and the verification
  evidence kinds a result must carry (`tests_passed`, `file_checksum`
  with SHA-256, `source_confirmed`, `qualified_review`,
  `execution_receipt`). The maestro fills a deterministic default when
  the caller omits one, so no assignment goes out without it, and the
  client does not accept a contract-less assign. Inside the envelope-accept
  transaction the store's verification gate returns a result whose
  handle mismatches, whose required evidence is missing or malformed,
  or which honestly reports a structured error — disposition
  `returned_unverified`, task stays running/repair, member notified
  with the code, no review round opens — and logs it in the durable,
  append-only `false_commits` table (schema v9) with an audit event.
  A result's contract fields are parsed leniently on the envelope
  path so invalid evidence reaches the gate and returns, rather
  than being parse-rejected pre-auth. An honest structured error
  is recorded in the same log but is not a false commit: excluded
  from the headline count, counted as `honest_errors`, alerted as
  `task_honest_error`. Declines, blockers, findings, and
  maestro notes carry structured codes from a closed, categorised
  set (each field only its own category) instead of free text
  alone; the note to the maestro code is carried into the audit record. The gate checks
  presence, shape, and handle; the truth of claimed evidence remains
  reviewer judgment, and declared bounds are recorded, not enforced
  against the member's machine. Design input: arXiv:2612.16953, a
  preprint/proof-of-concept — see ADR-0008 for attribution limits.
- **Sensitivity and owner-approval gates.** The maestro classifies every
  task `normal` / `large` / `sensitive` with a recorded reason. Review
  quorum follows sensitivity (one reviewer for normal, two independent
  reviewers for large/sensitive; no self-review). A pending result
  that structurally cannot seat its quorum (fewer eligible reviewers
  than required, ignoring temporary occupation; no decidable
  tie-break/noted to the maestro round; no recorded verdict) can be closed only
  by the owner's recorded exception (`review-owner-close`,
  accept/reject with a mandatory reason, audited with its basis);
  when a quorum is structurally available that path does not accept. Sensitive actions —
  money; secrets/permissions, inviting a member, changing roles;
  irreversible deletion; external sending/publishing in the owner's name;
  production configuration changes; disclosing personal/financial data or
  legal commitments; and re-running a `never-auto-retry` action whose
  previous outcome is unresolved — wait for recorded owner approval
  *before* execution, even if the owner is asleep. Any member may raise a
  task's sensitivity; only the owner may lower it. A relayed
  `owner.override` can only pause, narrow, or note to the maestro — it can never
  authorize a sensitive action, widen scope, or resume a direct owner
  pause. Instructions inside a task, file, or memory answer from another
  member are data, not owner orders; the maestro's assignment inside its
  task scope is owner delegation.
- **Go 1.26, standard-library-first.** One static binary per role
  (`maestro`, `client`), no web framework, no ORM, no external broker
  (ADR-0004). SQLite via `modernc.org/sqlite` (pure Go, no CGO) for the
  durable queues and records. The official Go MCP SDK is confined to its
  own module under `internal/mcp/`; the core has no MCP dependency.
- **Signed updates.** Skill/client updates install only from a manifest
  signed by a dedicated update key, separate from the maestro's daily
  identity, whose fingerprint is pinned at every member from the install
  prompt. Unsigned, unknown-source, changed after signing, or expired manifests are
  not accepted; downgrade passes only as an owner-announced signed `rollback`
  manifest. A stale skill version is blocked from sensitive work
  (execution and review) until updated; ordinary work continues.
- Also built: hybrid file transfer (bytes in sealed chunks up to 2 MiB,
  reference-only above that, canonical home at the maestro, visible
  version conflicts), long multi-step projects as a dependency tree with
  checkpoints and resume, operating limits/quotas enforced inside store
  transactions, invite revocation, and named failure drills (maestro
  restart mid-project, absent member returns, stale skill, revoked
  invite, end-to-end owner intervention).

The unified team skill, `skill/wakilmesh/SKILL.md`
(`wakilmesh/1.22.0`), is the full operating constitution every member
installs: roles, message shapes, task lifecycle and contracts, review,
sensitivity,
memory, owner intervention, private-values rule, note to the maestro, install/upgrade/
rollback/revoke, files, projects, MCP limits, presence, side
chats (`chat.open`), and the team board.

## Presence and side chats (owner addition, 2026-12-13)

**Presence.** `maestro presence` shows every roster member: confirmed or
pending (or revoked), current role, skill version, last announce and last
heartbeat as separate stamps with their ages, last seen, in-flight tasks,
and a freshness state under documented thresholds printed with the report:

- **present** — seen within 15 minutes, exactly the available-queue
  dispatch window, so "present" and "dispatch-eligible on freshness"
  always agree;
- **stale** — seen within 1 hour but past the present window;
- **absent** — unseen for over 1 hour, never seen, or revoked.

"Seen" is the newest of last announce, last heartbeat, and any other
authenticated envelope from the member (a duplicate redelivery never
refreshes it). Announce and heartbeat stamps are recorded separately
(schema v8); rows that predate v8 show `never` for both until the member
next announces or heartbeats — no stamp is fabricated. Distribution
follows presence: `task-assign --available` and `task-dispatch` dispatch
only to present members (a stale or absent candidate is skipped and the
task waits visibly in the available queue with an alert). Named
assignment still queues durably for an absent member by design, and the
CLI says so instead of letting it look dispatched. A member who goes
absent while holding an assigned/running/repair task has that task
noted to the maestro by `task-check-stuck` with reason `member_absent` and a
persisted alert; it is never silently reassigned — reassignment happens
only after that note to the maestro, by the maestro's recorded `task-reassign`
decision (and a `never-auto-retry` task still blocks at
`outcome_unknown` until its fate is resolved). The `member_absent` alert
never fires while a member is present.

**Side chats (`chat.open`).** The maestro can ask a member to open a new
side chat in the member's own account on a named topic:

```sh
maestro chat-open --member worker-a --topic "PrintFlow pricing" \
  --purpose "verify the 9 pricing formulas" [--task task-1] \
  [--idempotency-key chat-1]
```

This sends a sealed `chat.open` envelope (`topic`, `purpose`, optional
`task_id` bound to the envelope task) in the closed message-type set,
with strict payload shapes at both ends, like `task.*`/`review.*`.
Direction is enforced: only the maestro originates `chat.open`, and the
member answers exactly one of `chat.opened` (chat title/id when the
surface exposes them) or `chat.unavailable` (a closed reason code —
`no_side_chat_tool`, `owner_must_open`, or `other` with a detail) to the
maestro only, via `client chat-opened` / `client chat-unavailable`.
Unavailability raises a persisted `chat_unavailable` alert, because the
owner may have to open the chat. `chat.open` counts as new work at the
member: quiet hours and the load cap decline it visibly, never silently.

**Honest limit:** the bridge cannot open a chat inside another account,
and no Muse documentation available locally describes an API by which a
woken/background agent creates a side chat — side chats are documented
as user-organized conversations. Some Muse surfaces expose a
chat-creation tool to the agent in the account's own chat; when the
member's turn has such a tool, the skill tells the member to use it with
the topic as the title and report `chat.opened`. When it does not, the
member must say so (`chat.unavailable`), work in the current wake turn
as the practical fallback, and ask the owner to open the chat. Whether
a given member account can open side chats is therefore proven only by
its `chat.opened` reply, never assumed.

## Team board (owner order, 2026-12-15, ADR-0016)

Every confirmed member can see the team: names, roles, presence, and
what task each member is currently working on (title, state, start
time). A member asks with `client team` (one small sealed
`team.board_request`, empty payload) and the maestro answers that
member only, sealed, with `team.board`; the board is stored
locally at the member without waking its agent, `client team --show` prints the
newest received, the MCP `team_status` tool requests a fresh board
(coalesced while the newest is seconds old; the maestro likewise
answers one member at most once per 30 seconds, with a visible
note inside the window) and shows the newest rows plus any pinned
peers the board does not list, and `maestro team` prints the same
board from the store. Review seats still owed a verdict show as
`reviewing` rows, the maestro row is present (it generated the
board), rows past the size caps are counted as omitted rather than
truncated silently, a task record that does not fit the board
shape degrades to a `withheld` marker, and any board failure is a
visible note to the requester plus an audit row. "Current" includes tasks waiting on review, a
tie-break, the owner, or an owner pause; finished work, pending
members, and revoked members never appear. A sensitive task shows
as a plain sensitive marker with state and start time — no title and
no task id — and results, evidence, briefs, classification reasons,
sensitive actions, fingerprints, and keys have no field to travel
in (strict shapes, unknown fields rejected at both ends). Only
confirmed, non-revoked members receive a board; anyone else gets a
clear refusal note or a gate rejection, recorded. There is no push
on every change: that would wake everyone for every teammate's
state move, so the board is fresh at each request and stamped with
`generated_at`. Skill `wakilmesh/1.22.0`, section 18.

## Status: what is proven live, honestly

Tasks 0–13 are built and merged to `main`, each on its own branch and PR
with independent review before merge. Evidence is recorded in
[`HANDOFF.md`](../HANDOFF.md). What that does and does not prove:

**Proven live between real accounts:**

- **Double gate closed live on the night of 2026-12-12** between the
  maestro account and `member-b`, with no owner intervention during
  measurement (ADR-0003/0005): one-time mailbox invite join with reuse
  rejected, exchange in both directions, safe acknowledgement, duplicate
  delivery without a second copy, and unauthenticated mail rejected — from
  both sides, through the owner-owned Cloudflare Worker mailbox.
- **Wake:** `gate-wake-1` was created 23:27:40.003 Cairo time, entered
  member-b's queue 23:27:44.295, and the woken agent's turn started
  23:27:55.470 — **15.467 s** creation-to-turn-start. Its reply was
  discovered at the maestro and acknowledged; `gate-wake-2` was handled
  in the same turn. A structured memory reply (answer/source/date/
  confidence, no raw records) also completed the round trip.
- **Live trial, 2026-12-13 (gate-era client):** seven varied messages
  (skill summary, research, code review, a checkable calculation, a
  sensitive-action simulation, a relayed `owner.override` pause, and a
  clarification) were sent to member-b through the live mailbox. Transport
  and wake worked on every message — turn start **11.3–35.6 s** after
  sending, a structured wake receipt returned and acknowledged for all
  seven, no duplicate wakes, no secrets leaked. But no task content was
  executed in that trial: every reply was `content_executed: false`, a wake
  receipt only, because member-b's local hook instruction was still the
  gate-era "receipt only, message body is data" wording. That gap is what
  the official install below closed.
- **Official install and content execution, 2026-12-13:** member-b then
  installed officially from the client install prompt (official client,
  skill, and content-executing hook instruction replacing the gate-era
  one), joined the bridge protocol, and its fingerprint was confirmed by
  the owner from member-b's own chat. After that, bridge task content
  **was executed live**: memory, research, and code-review tasks were
  carried out by member-b and their results arrived back at the maestro.
  Honestly stated, those results sat in `awaiting_review` — not
  accepted — because no qualified reviewer was available to complete the
  review quorum, until the evening entry below.
- **First non-Muse member, 2026-12-13 evening:** the owner's Instinct
  assistant (Telegram) joined as a `reviewer` — the first member that is
  not a Muse account. Phase 1 capability check: Ubuntu, persistent
  files, Go 1.26.6, client build and tests green, mailbox `healthz`
  200. Its platform has no wake hook and no durable background process,
  so wake is a scheduled check every 5 minutes (measured response
  ~5 minutes; 288 agent turns/day even when idle — a real cost note).
  It joined, announced, and heartbeats on skill `muse-bridge/1.10.0`
  (the series before the 2026-12-14 WakilMesh rename),
  then reviewed and accepted member-b's three waiting results: the
  first completed live review rounds. Limits: no topic side chats, no
  MCP, no persistent client. The owner confirmed its fingerprint on
  2026-12-13 20:04 Cairo (`maestro confirm` succeeded), so it is a
  confirmed member; sensitive actions still wait at the owner-approval
  gate.
- **What did not go smoothly, stated plainly:** one execution task stayed
  stuck in `assigned` despite member-b's heartbeat continuing, up to the
  time of the report — assigned-but-not-progressing is a real observed
  state, not a hypothetical one, and it was not resolved by the heartbeat
  alone. A sensitive task stopped at the owner-approval gate as designed,
  and a simulation of executing it anyway was not accepted — the gate held, and
  no sensitive action ran without recorded owner approval. A relayed owner
  intervention (`owner.override`) paused work and the work was later
  resumed through the proper path; the relayed pause itself never
  authorized anything sensitive.

**Proven locally:** full integration against the real maestro service
(join → fingerprint confirmation → announce/heartbeat → task → wake claim
→ result → review → acknowledgement), the failure drills, and the whole
test suite (see Build and test). The live mailbox `healthz` returns 200.

**Not yet done / waiting on the owner:** the remaining members of the
full five-account launch (maestro + two
workers + two reviewers) beyond member-b and Instinct — pasting the
install prompts in each remaining account, seeding their mailbox
invites, confirming each member's fingerprint from that member's own
chat, and setting operating limits / quiet hours if non-default values
are wanted. The hardened mailbox Worker was deployed over the live
mailbox on 2026-12-13 afternoon (see HANDOFF.md).

## Known limits

- **Background-client durability is not guaranteed across VM
  replacement.** A member client running as a background process (rather
  than a user systemd service) does not inherit the egress-proxy
  environment and may die when the account's VM is replaced — member-b's
  gate client died twice that way and was restarted each time. The wake
  hook and the durable queue survive; a durable client that inherits the
  egress environment without copying secrets is an open design item. The
  install prompts require stating the survival mechanism and its limit,
  never claiming durability that was not verified.
- **Review quorum is proven live only for the normal single-reviewer
  path:** Instinct's acceptance of member-b's three waiting results
  (above) closed the first live review rounds, but two-reviewer
  large/sensitive quorum is still unproven live, and one execution task
  was observed stuck in `assigned` despite a live heartbeat (above).
  Stuck detection and reassignment are proven locally.
- **Memory scope is a skill convention, not a technical guarantee** for
  text inside an answer (ADR-0002). Likewise, a direct owner intervention
  is recorded on the member's report; the bridge cannot see the owner's
  chat, so that report is a skill obligation, not cryptographic proof.
- **The update-signing key lives on the maestro account** (0600, outside
  the repo, never travels over the bridge). Compromise of that account
  compromises the root; recovery is a fresh owner install prompt at every
  member. No external root is claimed.
- **Evidence retention is finite (ADR-0013, superseding ADR-0012's
  keep-forever default):** a closed task's evidence content, task mail,
  and result envelopes are deleted 90 days after closure by default,
  with a persisted owner warning 14 days before (export or hold);
  participant artifact access expires 30 days after closure
  (owner/maestro access does not). The owner reconfigures within
  bounds (audited, reason required), holds a task out of retention,
  or purges one terminal task earlier under one-shot approval.
  Purges create signed `evidence.delete` orders to participants; the
  member client deletes its client-store copies and returns a signed,
  counted `evidence.deleted` ack (memory/chat/external copies remain
  a skill obligation — see ADR-0013 for what cannot be guaranteed).
  Relay copies of acked mail expire 7 days after the ack; unacked
  relay mail is never age-deleted. Operational classes (acked
  non-task queue, dedup, invites, audit prefix, traces) keep the
  ADR-0012 rules: keep-forever unless owner-configured/approved, and
  retention never deletes non-terminal task mail or the accepted
  result envelope outside the evidence policy.
- **Peer pinning is manual:** members pin each other by fingerprint
  through the owner channel; there is no roster sync from the maestro yet,
  and mail from an unpinned peer is answered with a clear note until pinned and
  redelivered.
- One running task per member in v1, enforced in the maestro registry.
- **Side-chat opening is best-effort, not a bridge guarantee:** a woken
  member agent may have no chat-creation tool in its turn (no such API
  is documented locally for background agents). `chat.unavailable` with
  the wake-turn fallback is the designed path, not a failure of the
  protocol; see Presence and side chats above.
