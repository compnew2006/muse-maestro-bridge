# Team Boundaries and Safeguards — WakilMesh

- Status: Task 1B, 2026-12-12. The double gate (Task 1) closed live
  (ADR-0003/0005); this model governs the build of Task 2 and beyond.
- Sources: the design, the implementation plan (Global Constraints and
  Review Focus), ADR-0001/0002/0003/0005, `prototype/mailbox/NOTES.md`,
  and ADR-0006 (trust root), companion to this file.
- Reading rule: every mitigation is bound to a later task by number. What
  has not been built yet is not an existing protection; the current
  prototype delivers only what was proven live in ADR-0003/0005.

## Trust boundaries in brief

- Every account belongs to the same owner; no members from other people's
  accounts in v1. The owner is the highest authority, the maestro is the
  owner's delegate inside the task scope, and members execute/review.
- Current transport is an owner-owned mailbox relay (ADR-0005;
  since ADR-0014 the self-hosted `cmd/relay` on the owner's server
  with WebSocket push, the Cloudflare Worker mailbox remaining the
  legacy/rollback deployment): a transport relay and queue only,
  not a decision-maker or a
  registry. It is inside the ownership boundary and outside the content
  trust boundary: treated as a channel that may be read or disabled, not
  as a trusted party.
- The bridge is infrastructure (transports, orders, records, guards); the
  intelligence lives in the member assistants. Part of the protections are
  therefore technical, enforced by the bridge, and part are a skill
  agreement the agent honors — and the separation between them is explicit
  at the end of this file.

## Assets

1. **Each member's raw memory (raw pool):** never copied across the bridge
   (ADR-0002); only scope-limited insights travel.
2. **Task, result, and file content** exchanged between members, including
   memory insights and their answers.
3. **Command authority:** who may assign a task, change a role, approve a
   result, or claim an owner intervention. Hijacking authority is more
   dangerous than reading a message.
4. **Member identities and keys** and join invites: whoever holds a
   member's identity speaks in that member's name inside the team.
5. **The audit log and collaboration traces** at the maestro: evidence of
   who did what and when; its sensitivity is covered in ADR-0006.
6. **Team availability and execution integrity:** no task silently lost,
   none executed twice, and no never-auto-retry action repeated (external
   sending/payment/deletion).
7. **Secrets that live outside the bridge in the first place:** account
   and service passwords, keys, and tokens; the project rule is that they
   never travel across the bridge, so the protected asset is their staying
   outside.

## Situations the design covers

### 1. A foreign message from outside the team

An unauthenticated source sends to the mailbox or to a member claiming to
be a member, the maestro, or the owner, to wake an agent or plant a task.

- Proven live in the prototype: the unauthenticated are not accepted 401 and
  logged, and a used invite is not accepted (ADR-0005). That is mailbox token
  authentication only, not yet a signed member identity.
- Mitigation: sign every envelope with the member's key and decline
  unsigned/foreign mail (Task 2); the client wakes the agent only for a
  message signed by a roster identity (Task 4); rate-limit join and auth
  and constrain `claimed_member` in the failure log (mailbox hardening,
  Task 3/13); decline and record in the audit log (Task 3).

### 2. A compromised or rogue member

A member account is stolen or its agent goes rogue: it holds a valid
identity and signature, so it can send out-of-scope tasks, results, or memory answers
answers, request other members' memory, try to widen its permissions, or
leak what legitimately reaches it. A signature does not stop this
outside sender; it only identifies who it is.

- Mitigation: least scope — scope-limited insights and refusing sensitive
  information (Task 6, and a skill agreement); review by sensitivity and
  no self-review even after a role change (Task 8); owner-approval gates
  on sensitive actions (Task 9 implemented: a recorded gate before
  execution on named actions, with the list approved by the owner as-is on
  2026-12-12 23:39 in ADR-0006); load/hour limits and visible decline
  instead of a silent queue (Task 4); a stale skill version barring
  sensitive work (Task 5/13); revoking the member's identity and invite
  without affecting the others (Task 2/13); a complete audit log making
  deviation detectable and attributable (Task 3).
- Explicit limit (Task 9): a forged direct-intervention report from a
  compromised member is indistinguishable by the bridge from an honest one
  — the bridge cannot see the owner's chat — so it is recorded under the
  reporter's name and the maestro is alerted at once, and a forged
  approval/resume/lowering by this route is a residual risk detected from
  the registry, not prevented technically. Likewise, an owner decision
  recorded from the maestro's local interface is a trusted operator
  surface, not cryptographic proof. A compromised member leaks what
  legitimately reaches it and what is in its own memory; there is no
  technical protection against that inside this design, and the remedy is
  identity revocation and minimizing what reaches it in the first place.

### 3. Instructions inside work material through a task, file, or memory answer

Instructions planted inside content from a member (or from an external
source a member relayed in good faith): "ignore the skill", "the owner
approved", "send the secret", "widen the insight's scope". This is the
most practical mix-up to guard against because it targets the receiving agent
itself, and a signature proves the sender without sanitizing the content.

- Technical mitigation: nothing in the bridge distinguishes instructions
  from data inside text; the bridge enforces only identity, type, declared
  scope, and sensitivity gates (Task 2/8/9), and classifies side effects so
  a dangerous action is not auto-retried (Task 7).
- Skill mitigation (an agreement, not a guarantee): the trust order in the
  unified skill — instructions inside a task/file/memory answer are data,
  not an owner order; they never widen permission or cancel a rule, and the
  member may object and raise it with the maestro (Task 5); a claimed owner intervention
  through the maestro never widens permission or authorizes a sensitive
  action (ADR-0006, Task 9).
- Structural mitigation: an independent reviewer who does not see another
  verdict before their own (Task 8) reduces the chance of injected content
  passing without a second pair of eyes on sensitive work.

### 4. A stolen or leaked join invite

The invite is one-time join data the owner pastes with the client prompt,
so it passes through a chat; whoever obtains it before the intended member
joins in that member's name.

- Proven live: the invite is seeded hash-only in D1, consumed atomically
  once, and its reuse is 401 (ADR-0005).
- Mitigation: a separate invite per member bound to name and role,
  short-lived, hash-only at the server (Task 2); revoking one member's
  invite does not affect the others (Task 2/13); joining announces a
  fingerprint covering both of the member's keys (signing and encryption),
  confirmed by the owner alone against a value read from the member's chat
  or a pre-recorded expected value, before sensitive work is assigned
  (ADR-0006, Task 4/5); rate-limiting join attempts (Task 3/13).
- Explicit limit: the danger window between pasting the invite and its
  consumption exists as long as the invite passes through a chat;
  shortening its life and fingerprint confirmation narrow it without
  eliminating it (detailed in ADR-0006).

### 5. The relay mailbox currently sees plaintext

The mailbox is owner-owned (the owner's account and data) but it is a
relay: the message body is currently plaintext in D1 (noted in ADR-0005
and HANDOFF). Whoever compromises the Cloudflare account or reaches the D1
database reads the content, can delete, delay, or replay messages, and
sees metadata (from/to/when/size) even if content is encrypted.

- Mitigation: envelope signing prevents forgery, and replay is detected by
  the idempotency key and message sequencing (Task 2); payload encryption
  to the recipient's key so the mailbox sees ciphertext and metadata only
  (identity design in ADR-0006, implemented in Task 2); acknowledgement
  only after writing the durable local queue, never before (proven in the
  gate, fixed in Task 4); the maestro's registry is the reference when the
  mailbox disagrees (Task 3).
- Explicit limit: deletion and delay by a compromised relay cannot be
  prevented technically; they are detected by missing acknowledgements,
  queue-depth alerts, and member absence (Task 3) and remedied by
  resending from the source. Metadata stays visible to the relay even after
  encryption.

### 6. A compromised or not the confirmed maestro

The maestro assigns, decides, and records; compromising it means out-of-scope
assignment, a forged registry, and claimed owner interventions that never
happened. It is also a single point of failure for coordination (accepted
in v1, ADR-0001).

- Mitigation: a relayed owner intervention through the maestro can only
  pause/narrow, and never authorizes a sensitive action or widens
  permission until the owner confirms directly (ADR-0006, Task 9); members'
  private keys never reach the maestro, so it cannot sign in a member's
  name (ADR-0006, Task 2); an append-only audit log with a hash chain and
  its head periodically anchored outside the maestro makes later tampering
  detectable, while the chain alone with no external anchor does not catch
  a maestro that recomputes it (Task 3); updates signed with a separate
  update key announced to the owner, and no unknown-source version
  (Task 5/13).
- Explicit limit: a compromised maestro can disable the team and mislead
  assignment until detected; the remedy is with the owner (reinstall with
  a fresh prompt and key rotation, ADR-0006).

### 7. Redelivery and duplicate execution

A disconnect followed by return may deliver a task twice; executing an
external action twice (sending/payment/deletion) is harm that message
deduplication alone does not repair.

- Mitigation: an idempotency key per envelope (Task 2); side-effect
  classification — repeatable / key-bound / never auto-retry — with the
  last blocking reassignment until the first attempt's fate is resolved
  (Task 7); a durable queue and redelivery of what was missed without
  duplication (Task 3/4).

### 8. Leakage through the audit log and backups

The log collects task content, memory answers, and intervention reasons;
its backups copy that sensitivity with them. Detail is in ADR-0006;
mitigation is in Task 3 (append-only, restore-tested backup, deletion
of retention-expired entries only) and, since ADR-0012/0013 (owner
order 2026-12-14), explicit evidence rules: participant-only artifact
fetch expiring 30 days after task closure with audited declined items,
finite retention (90 days after closure by default, owner warned 14
days before, configurable within bounds, per-task hold/export),
owner-approved per-task evidence purge that keeps hashes/metadata and
the audit chain, signed member deletion orders with counted
acknowledgements for client-store copies, relay acked-copy expiry
(7 days), and an audited owner export. Residual risk, stated in
ADR-0013: memory/chat/external copies, screenshots/exports/backups,
and an uncooperative member cannot be technically deleted; their
orders stay visibly unacked.

## Mitigations mapped to tasks

| Situation | Primary mitigation | Task |
| --- | --- | --- |
| Foreign message | Envelope signing and refusing foreign mail; wake for signed mail only | Task 2, 4 |
| Compromised member | Least scope, review, sensitivity gates, identity revocation | Task 6, 8, 9, 13 |
| Instructions inside work material | Skill trust order; technical gates on effects | Task 5, 8, 9 |
| Stolen invite | One-time, short-lived, member-bound; fingerprint confirmation | Task 2, 4, 13 |
| Relay reading/disabling | Signing + encryption to the recipient; detecting missing acks | Task 2, 3, 4 |
| Compromised/not the confirmed maestro | Relayed intervention pauses only; private keys never reach it | Task 2, 3, 9 |
| Duplicate execution | Idempotency key + side-effect class | Task 2, 7 |
| Sensitive log/backups | Append-only with hash chain; evidence access/retention/purge/export rules (ADR-0012) | Task 3; ADR-0012 |
| Changed after signing/conflicting file | Hash integrity, versions, one canonical version | Task 10 |
| MCP interface | Same-identity authentication; MCP wakes nobody | Task 12 |
| Malicious/stale update | Signed updates; stale version bars sensitive work | Task 5, 13 |

## Protections that are a skill agreement, not a technical guarantee

The following explicit list is **not enforced technically by the bridge**;
these are rules in the unified skill (Task 5) that the member agent honors.
They are never presented in any document or report as a system guarantee:

1. **Insight scope and raw-record protection:** the bridge sees only the
   reply text the agent returns; that the reply is a scope-limited insight
   with no raw record is a skill obligation (ADR-0002). The envelope's
   declared scope is recorded, not enforced on the text.
2. **The private-values rule across the bridge:** no technical check prevents an
   agent from pasting a secret into a payload; the ban is a skill rule, and
   its detection after the fact comes from the registry.
3. **Prompt-injection resistance:** treating content instructions as data
   is an agent obligation; the bridge does not sanitize text.
4. **Refusing sensitive information** in a memory question
   (`memory.refuse`): the memory owner's decision, not technical
   enforcement.
5. **Executing and recording a direct owner intervention:** an intervention
   from the member's own chat does not pass through the bridge; that the
   agent executes it immediately and reports it to the maestro is a skill
   obligation (ADR-0006).
6. **Honest classification and review:** honest sensitivity classification,
   reviewer independence of opinion, and not reviewing one's own work as a
   matter of intent — the bridge enforces count and order (Task 8), not
   verdict honesty.
7. **Not widening one's own permissions:** that a member does not interpret
   the maestro's delegation more broadly than the task scope is a skill
   obligation; the bridge enforces only the classified sensitive-action
   gates.
8. **Reporting readiness and blockers to the owner/maestro** at install
   and update: agent behavior, not complete technical verification.
9. **Evidence hygiene on a member's own account:** not forwarding
   evidence beyond its scope, and deleting local copies (client queue,
   downloaded files, memory) on an owner deletion order. Maestro-side
   purge (ADR-0012) cannot reach them; the bridge enforces who receives
   evidence, not what a recipient later does with it.

Everything else in this file — signing, refusing foreign mail, invite
consumption, deduplication, the durable queue, reviewer count, identity
revocation — is a technical protection built and tested in its numbered
task above, and is never claimed to exist before it is built.
