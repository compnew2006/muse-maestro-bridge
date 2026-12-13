# ADR-0006: Trust root — identity, owner intervention, and updates

- Status: approved as a design (Task 1B, 2026-12-12). The section
  "Sensitive-action list and who classifies it" was **approved by the owner
  as-is on 2026-12-12 23:39**, so it is a settled decision, not a proposal.
- Source: implementation plan Task 1B and Interfaces, the design (security,
  trust order, invites and updates), ADR-0002/0003/0005, and the companion
  `docs/threat-model.md`.

## Context

The double gate closed live with a throwaway prototype: a one-time invite
redeemed for a member token stored as a hash, and the message body plaintext
in D1 (ADR-0005). That suffices to prove transport and wake and does not
suffice as team identity: the token proves to the mailbox that its holder
joined, and does not prove to another member who sent a message, nor prevent
the mailbox or the maestro from claiming a sender. Before building the
envelope (Task 2), these had to be settled: where each member's identity
comes from, how it is distributed, rotated, and revoked; how a member
verifies that an owner intervention really came from the owner and not a
maestro claim; what the update-signing trust root is; what the invite
delivery risks are; and how sensitive the audit log is and how it is retained.

## Decision

### 1. Per-member identity model

- **An Ed25519 signing key pair per member** (`crypto/ed25519` from the
  standard library, ADR-0004), generated **locally on the member's account**
  at install. The private key never leaves the account: not across the
  bridge, not to the maestro, not into git, memory, or a text log; stored
  outside the repository with restricted permissions (600).
- **A separate X25519 encryption key pair per member** for encrypting the
  envelope payload to the recipient, so the mailbox sees ciphertext and
  metadata only (the relay threat in the threat model). Separating the
  signing key from the encryption key is deliberate: rotating one does not
  break the other.
- **Distribution:** both public keys are announced at join
  (`member.announce`) bound to the member's name and role in the maestro's
  roster, and the announcement itself is signed with the signing key. The
  fingerprint is a short readable hash covering **both keys together**
  (signing and encryption), confirmed by **the owner alone** against a
  fingerprint read directly from the member's chat or an expected value
  pre-recorded at the maestro — confirmation by the maestro alone from the
  join announcement is self-confirmation, worthless against a stolen invite.
  Before owner confirmation the member is joined but is assigned no sensitive
  work. This narrows the stolen-invite window without eliminating it: a
  stranger stays joined for non-sensitive work until detected and revoked,
  but receives no sensitive work.
- **The first trust root:** the install prompt the owner pastes personally
  into the member's chat carries the maestro public key's fingerprint; the
  member pins it and accepts no maestro with a different one. Trust here
  comes from the owner's own channel (the owner's direct paste), not the
  network or the mailbox.
- **Rotation:** a member generates a fresh pair and signs the rotation
  announcement with the old key; the maestro records the change with its
  reason and time and notifies the owner. Rotation with no old signature
  (lost/compromised key) is treated as a fresh join: a fresh invite and
  owner fingerprint confirmation.
- **Revocation:** the maestro revokes a member's identity (and its invite if
  unconsumed) without affecting the others; after revocation, messages signed
  with the revoked key are refused and recorded, and no work is assigned.
  Revocation itself is recorded in the audit log and announced to the owner.
  Revoking the maestro identity or its update key happens only through a
  fresh owner install prompt.
- Implementation and tests in Task 2 (envelope, signing, invites), Task 4
  (client announce), and Task 13 (revocation drills).

### 2. Verifying that an owner intervention really came from the owner

The owner is a human with no signing key in this design, and the intervention
arrives by two paths of different strength, never to be confused:

- **Direct intervention:** the owner writes in the member's own chat. Its
  source is the Muse channel itself, the strongest we have: the member
  executes immediately as highest authority and reports to the maestro for
  recording. Execution and reporting are a skill obligation, not a technical
  guarantee (threat model).
- **Relayed intervention through the maestro** (`owner.override` inside an
  envelope signed with the maestro's key): this proves the **maestro claims**
  the owner intervened, and does not prove the intervention itself. Its
  authority is therefore limited to the safe direction only:
  - It may **pause** a running task, narrow its scope, or request escalation,
    immediately and without waiting for confirmation, because an error in
    pausing is repairable.
  - It may not **authorize** a sensitive action, widen permission, cancel a
    skill rule, or resume a task a direct intervention paused. Any widening
    needs the owner's direct confirmation: in the member's chat, or in the
    maestro's chat where the maestro reads it from its source and then relays
    it — and it remains a maestro claim at the member, so it alone never
    suffices for sensitive work.
  - When a relayed intervention conflicts with a running assignment: the task
    stops, both orders are recorded, and nobody continues on an old plan
    until the owner decides, or the maestro under its delegation (Task 9).
- Rejected alternative for v1: a signing key in the owner's hand signing every
  intervention. Stronger in theory, but an operational burden on a human
  intervening from a chat, and if the key were stolen it would become full
  authority. Revisit only if a real need appears for a relayed intervention
  that widens permission.

### 3. Update-signing trust root

- Skill and client updates are signed with an **update key separate** from
  the maestro's daily identity key, its fingerprint pinned at every member
  from the install prompt the owner pasted. Separating the keys means
  compromising the daily maestro service alone does not suffice to push a
  malicious update if the update key stays outside the running service.
- A member never installs an unsigned or unknown-source update, nor a version
  older than the current one except by an explicit owner-announced rollback
  (signed and announced). Every update is announced to the owner before or at
  applying it, and the skill version is announced at every connection so the
  maestro bars sensitive work from a stale version (Task 5/13).
- Explicit limit: the update key lives on the maestro account; compromising
  the account itself compromises the root. The only remedy then is a fresh
  owner install prompt with a fresh fingerprint and revocation of the old
  one. We claim no external root (certificate authority / separate owner key)
  that does not exist in this design.

### 4. Invite delivery risks

- The invite passes through the owner's chat with the client prompt; any copy
  or leak before consumption opens a join window in the intended member's
  name. There is no other secret delivery channel in this design, so the risk
  is narrowed, not eliminated: one invite per member bound to name and role,
  one-time, short-lived, hash-only at the server (atomic consumption and reuse
  refusal proven live, ADR-0005), rate-limiting join attempts (Task 3/13),
  and confirming the joiner's key fingerprint before sensitive work (section 1
  above).
- The invite is never shown in a public chat and never saved to memory, a text
  log, or git; after consumption or expiry its value is zero, and a suspect
  invite is revoked and replaced without affecting the others.

### 5. Audit log: sensitivity and retention

- The log at the maestro is append-only: every message, decision, role
  change, owner intervention, and task state transition, with its time, actor,
  and reason. Its content is sensitive by nature — task texts, memory answers,
  and intervention reasons gathered in one place — so it is a protected asset,
  not merely a technical log.
- Its protection: a hash chain over entries with the **chain head periodically
  anchored outside the maestro** (the owner's chat, or a copy the maestro
  cannot edit) makes later tampering detectable; the chain alone with no
  external anchor does not catch a compromised maestro recomputing it in full
  (Task 3); a restore-tested backup is an availability guarantee, not tamper
  evidence, and the backup carries the original's sensitivity and is kept
  under the same constraints; no secrets, invites, or private keys are ever in
  the log (events and fingerprints are recorded, never secret values).
- **Retention and deletion are an owner decision** before Task 6 hardening (a
  decision gate in the plan), and were not settled here. Until settled: no
  automatic deletion, and deletion of retention-expired entries — when defined
  — removes only the expired and records the deletion itself (Task 3 test).
  Memory-sharing exceptions are an owner decision at the same gate.

## Sensitive-action list and who classifies it (owner approval 2026-12-12 23:39)

> The owner approved this section **as-is** on 2026-12-12 23:39, closing the
> Task 1B decision gate in the plan. The list is built on what the design and
> plan contained (money, passwords, deletion, external sending/publishing,
> configuration changes), expanded as operationally necessary, and its content
> did not change at approval.

**A sensitive action needs owner approval before execution, even while the
team works and the owner is asleep (it waits and does not bypass):**

1. Money: payment, purchase, subscription, transfer, or any financial
   commitment.
2. Secrets and permissions: accessing or changing passwords/keys/tokens,
   granting permission or inviting a new member, changing team roles.
3. Irreversible deletion or modification: deleting files/data/accounts, or
   writing over an official version with no saved previous version.
4. External sending or publishing in the owner's or the team's name: a
   message, post, email, or uploading a file to an external party.
5. Changing account or production-service configuration, or a deploy/update
   touching a live service.
6. Disclosing personal or financial data to a third party, or a
   legal/contractual commitment in the owner's name.
7. Any action whose side-effect class is "never auto-retry" and whose previous
   attempt's fate is unresolved.

**Who classifies sensitivity:**

- The maestro classifies every task at assignment (normal/sensitive) and its
  classification and reason are recorded; sensitive work takes two reviewers
  (Task 8) and an owner gate before execution (Task 9).
- Any member (executor or reviewer) may **raise** the classification to
  sensitive at any time, and nobody may **lower** it except the owner; a raise
  is recorded and never punished.
- The actions in the list above are sensitive **in themselves** however the
  maestro classified them; classification never cancels the list.
- Doubt resolves in favor of sensitive: a task of unclear sensitivity is
  treated as sensitive until the maestro or the owner clarifies.
- Apart from sensitive work, the maestro approves alone and the team works
  while the owner is asleep, as in the design decisions.

## Rejected alternatives

1. **A mailbox member token as full identity** (the prototype's state): proves
   joining the mailbox and does not prove the sender to a member, and leaves
   content plaintext to the relay. It stays a mailbox access mechanism, not a
   team identity.
2. **Keys generated and distributed by the maestro:** simpler distribution, but
   then the maestro can sign in any member's name, separation of powers
   collapses, and an intervention claim becomes indistinguishable.
3. **An owner-held signing key for every intervention:** see section 2; a
   burden and a theft risk with no current need offsetting them.
4. **An external certificate authority or identity broker:** complexity and an
   external dependency for a team whose accounts all belong to the same owner;
   a fingerprint pinned from the owner's channel suffices at this size.

## Consequences

- Task 2 builds the envelope, signing, encryption, and invites on this model;
  Task 3 builds the roster and the hash-chained log; Task 4 the client
  announce and fingerprint; Task 5 the skill trust order and the two install
  prompts with the maestro fingerprint; Task 9 owner intervention within
  section 2's limits and the approved list's gates; Task 13 revocation drills
  and signed updates.
- The sensitive-action list and who classifies it were approved by the owner
  as-is on 2026-12-12 23:39. Still open with the owner: memory exceptions and
  log retention duration, before Task 6 hardening.
- Explicit limits never claimed otherwise: the threat model's skill
  protections are an agreement, not a guarantee; the relay sees metadata even
  after encryption; compromising the maestro account compromises the update
  root; the pre-consumption invite window exists and is only narrowed.
