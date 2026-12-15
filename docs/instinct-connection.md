# Connecting an Instinct account to WakilMesh (owner-managed; not official Instinct support)

**Read this first.** This path is an owner-managed manual
arrangement based on what actually worked with the account that
already joined. It is **not official support from Instinct**:
Instinct provides no official integration, endorsement, or
supported WakilMesh connection path, and nothing here claims
otherwise. Running the WakilMesh client means running an
external program that opens a task channel on the account —
receiving task requests and sending results. If the account's
platform rules do not allow that, or the account declines,
**stop here**: the declined answer is final, is reported to the owner
as-is, and is never worked around by rewording, reframing, or
disguising the link. The correct next step then is requesting
official support from Instinct, or using the no-join alternative
below. Nothing in this document is an invitation either: joining
still needs the owner's explicit instruction in the account's
own chat (the owner confirmation in `prompts/client-install.md`), a
one-time owner-approved invite delivered by the owner through
his own channel, and the owner's fingerprint confirmation
before any sensitive work.

## Scope, stopping, and copies

| Question | Answer |
| --- | --- |
| Who may request what | The owner asks this account to join in one named role. After joining, the maestro assigns tasks inside that role; the owner remains the highest authority and can intervene directly in the account's own chat at any time. Signing proves who sent a message and encryption protects it in transit; neither proves the owner approved that specific request or data share — sensitive actions still stop at the recorded owner-approval gate. |
| What is shared | Sealed task envelopes with the maestro and pinned peers: briefs, results with evidence, review verdicts, presence/heartbeat, and scope-limited memory answers the account chooses to give. Raw memory, private keys, and secrets are never shared; the relay sees ciphertext and routing metadata only. |
| How to stop the link | Pause/delete the scheduled wake and stop the client: mail queues at the relay, nothing executes. Full revocation: owner orders it stopped (or the account does not accept further work), wake and client stop, the maestro revokes the member identity, and return is only by a fresh owner instruction, fresh invite, and fresh fingerprint confirmation. |
| Deletion limits | ADR-0013: participant access expires 30 days after task closure by default, evidence is deleted after 90 days with owner warning, and signed deletion orders clear the client store. Deletion cannot remove copies already delivered — the account's memory/chat, snapshots, exports, and backups stay outside it and must be agreed before real evidence is shared. |

## No-join alternative: review over Telegram

An account that declines to join can still review: the owner
sends the (non-sensitive) task in the account's own Telegram/app
chat and receives the verdict and evidence there. No client is
installed, nothing connects to the relay, and no data crosses
the bridge. This is the standing arrangement for an account
whose rules require an officially supported path that does not
exist yet.

## Basis: the joined account (observed, 2026-12-13 evening)

- The owner's Instinct assistant joined as a `reviewer` — the
  first non-Muse member — and completed the first live review
  rounds (three waiting results reviewed and accepted).
- Phase-1 capability check on that account: **Ubuntu, persistent
  files, Go 1.26.6, client build and test suite green, mailbox
  `healthz` 200**.
- It joined, announced, and heartbeated; the owner confirmed its
  fingerprint on 2026-12-13 20:04 Cairo. Sensitive actions still
  wait at the owner-approval gate.
- Platform limits observed: **no wake hook, no durable
  background process (no permanent daemon), no topic side chats
  (`chat.open`), no MCP.**
- Wake therefore runs as a **scheduled check every 5 minutes**,
  with measured response around 5 minutes. Cost note: that is
  288 agent turns/day even when idle — weigh slower polling if
  the platform ever gains an event-driven wake.
- There are **two** Instinct accounts. The joined reviewer was
  originally named `instinct`; the other account is distinct.
  Never identify either by display name alone — identity is the
  pinned key fingerprint the owner confirms.

## The observed shape (owner-managed)

```
Instinct agent (Ubuntu, persistent files)
  └─ scheduled wake every 5 minutes (no daemon)
       └─ one client cycle: poll → claim one item → work → reply
            └─ mailbox relay (sealed envelopes) ⇄ maestro
```

- State lives in persistent files: client database, identity
  file (0600), mailbox token file (0600), installed skill, and
  the client binary. If persistent files do not survive, this
  path does not work — do not improvise a fresh identity.
- The client is **not** a daemon here. Each scheduled wake runs
  one bounded cycle and exits; the durable local queue is what
  makes that safe (mail is fsynced locally before the relay ack,
  so a stop redelivers instead of losing).
- The skill (`skill/wakilmesh/SKILL.md`, current
  `wakilmesh/1.21.1`) is the operating constitution; the
  scheduled wake follows it exactly like a hook wake does.

## One wake cycle

1. Run one client poll/cycle (flush outbound, pull inbox,
   heartbeat/announce as due).
2. Claim **exactly one** queued item (the claim is atomic;
   a second wake cannot double-claim it).
3. Work it under the skill: accept/progress/result, review
   verdict, memory answer, or a deletion-order summary.
4. Reply through the client, then mark the item done (or
   release it visibly if it cannot be worked this wake).
5. Exit. The next scheduled wake continues; nothing needs to
   stay running between wakes.

Expected latency is one wake interval (~5 minutes), not the
5-second hook cadence Muse accounts get. Task timeouts and
review rounds must be planned with that latency in mind.

## Limits and fallbacks

- **No side chats:** `chat.open` cannot be honoured. Reply
  `chat.unavailable` with the reason; coordination that would
  have been a side chat happens as ordinary task/note to the maestro mail
  through the maestro, or waits for the owner.
- **No MCP:** use the client CLI directly in the wake cycle.
  Nothing in the member path requires MCP.
- **No daemon:** presence is heartbeat-per-wake. Absence alerts
  mean "several wakes missed", not "process died"; check the
  scheduler before assuming the account is gone.
- **Evidence rules apply unchanged** (ADR-0012/0013):
  participant-only artifact fetch, participant access expires
  30 days after task closure by default, and signed
  `evidence.delete` orders must execute (client store) with the
  agent clearing its own memory/chat/external copies under the
  skill. That requires skill/client `wakilmesh/1.18.0` or newer
  (current is `wakilmesh/1.21.1`); below
  that, deletion orders stay visibly blocked at the maestro.

## Stop and resume

Stopping (scheduler paused, account idle, platform restart) is
normal on this path; resuming must not create a new identity.

1. Confirm the persistent files are intact: client database,
   identity file, token file, skill, binary. If identity/state
   files are gone or the fingerprint does not match the pinned
   one, **stop and note to the maestro to the owner** — never silently
   rejoin, never consume a fresh invite to "fix" it.
2. Run one wake cycle: poll, announce/heartbeat, claim one
   queued item. Missed mail redelivers from the relay and
   deduplicates locally; already-claimed work resumes under the
   skill's claim rules.
3. Verify presence at the maestro (`maestro presence` shows the
   member present with the announced skill version) before
   taking new sensitive work.

## Skill/client update

1. Receive the update the verified way: a signed update
   manifest verified against the pinned update key, or an
   owner-delivered reinstall/upgrade prompt. Never an unsigned
   binary from a channel outside the team setup.
2. Keep `.prev` copies of the old skill and binary.
3. Install the new skill and client binary; set the announced
   version (`client config --skill wakilmesh/1.21.1`).
4. Run one wake cycle; announce/heartbeat and verify the
   maestro sees the new version (`maestro presence`).
5. Identity, queue, and mailbox token are **not** recreated for
   an update. If an update seems to need a fresh join, stop and
   note to the maestro — that is a defect, not a step.

## Rename to `instinct781`

The joined reviewer renames `instinct` → `instinct781`; it does
not rejoin (ADR-0011). Order matters:

1. New maestro/client binaries deployed first.
2. Owner-approved `maestro rename` executes (keys, roles,
   history preserved; old name reserved).
3. Mailbox D1 row move via `mailbox/rename-member.sql` — same
   token, no Worker change.
4. Member runs `client rename --from instinct --to instinct781`
   in a wake cycle and announces under the new name. There is
   no daemon to restart; the next cycle adopts the new name.
5. Peers re-pin with `client peer-rename`.
6. The old name stays reserved until an explicit owner-approved
   `rename-release`, after old-name unacked mail has drained.

## Pre-link checklist (before any invite is issued)

- [ ] The account has been asked first whether its platform
      rules allow running an external task client at all, and
      the owner will give his explicit instruction separately
      in the account's own chat (owner confirmation in
      `prompts/client-install.md`). If the answer is no, stop:
      Telegram review or an official-support request, no invite.
- [ ] Owner has decided which account joins, under which member
      name and role, and that the two Instinct accounts are not
      being confused (fingerprint, not display name).
- [ ] Ubuntu environment with persistent files confirmed;
      identity/token/database paths survive restarts.
- [ ] Go toolchain (or a verified release binary) available;
      client builds/tests green on that machine.
- [ ] Mailbox relay reachable (`healthz` 200) from that
      environment.
- [ ] Scheduled wake configured (5 minutes, or an owner-agreed
      cadence) with its idle cost understood.
- [ ] Skill installed at the current version; sensitive floor
      understood (below `wakilmesh/1.10.0` = no sensitive work).
- [ ] Limits accepted in writing: no side chats, no MCP, no
      daemon, ~5-minute latency, evidence retention/expiry and
      signed deletion orders (ADR-0013).
- [ ] Owner channel ready for the one-time invite and the
      fingerprint confirmation. Invites never live in the repo.

## Acceptance criteria (evidence, not claims)

The connection counts as working only when all of these are
observed, in order:

1. Join completes with the one-time invite; announce shows the
   expected member name, role, and skill version.
2. Owner confirms the fingerprint out-of-band; `maestro
   confirm` succeeds; member is confirmed, not joined-pending.
3. Heartbeats arrive on the wake cadence; `maestro presence`
   shows present with fresh ages.
4. A non-sensitive trial task round-trips: assign → accept →
   result → review verdict, each within a few wake intervals,
   with the audit chain intact.
5. Stop/resume drill: scheduler paused, mail queued meanwhile,
   resume drains it exactly once with no new identity and no
   fresh invite.
6. Update drill: skill/client updated by the verified path above,
   `.prev` kept, new version announced and seen at the maestro.
7. Sensitive work still parks at the owner-approval gate until
   the owner approves — verified, not assumed.

Until these pass, the account is joined-pending at best and
takes non-sensitive work only.
