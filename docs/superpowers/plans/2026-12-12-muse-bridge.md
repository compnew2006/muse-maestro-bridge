# Muse–Muse Bridge (Maestro & Team) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the full Muse–Muse coordination bridge from the start: maestro-hosted service, persistent clients on each of the owner's Muse accounts, unified team skill, fixed maestro/client install prompts, RoMem-lite memory, task assignment with review, owner override, file transfer, long multi-step projects, and an MCP interface over the bridge.

**Architecture:** A light custom bridge (owner decision; not A2A-based, not NATS). The maestro account hosts the service (roster, durable queue, audit log, collaboration traces); each other account runs a persistent client daemon that receives instant notifications and wakes its Muse. Message shapes borrow A2A concepts (agent card, task lifecycle) without depending on the protocol. Memory follows RoMem-lite: raw records stay owner-only, only collaboration traces and scoped insights travel.

**Tech Stack:** Go 1.26, stdlib-first, single static binary per role (`maestro`, `client`), chosen 2026-12-12 as the lightest/fastest/most reliable fit for a persistent-connection coordination daemon (see ADR-0004 in Task 0): `net/http` + `coder/websocket` (ISC, minimal/idiomatic, actively maintained) for persistent connections, SQLite via `modernc.org/sqlite` (pure Go, no CGO, WAL mode) at the maestro, `encoding/json` envelopes, `crypto/ed25519` stdlib signing, `log/slog`. Official `modelcontextprotocol/go-sdk` only inside the Task 12 MCP module boundary so the core carries no MCP dependency. No web framework, no ORM, no external queue/broker. Skill + install prompts shipped in-repo, versioned. Methodology: obra/superpowers (brainstorming → writing-plans → TDD → subagent-driven-development) and mattpocock/skills (domain-modeling glossary/ADRs, to-tickets tracer-bullet slices with blocking edges, prototype for the wake spike, codebase-design deep modules).

**Spec:** `docs/superpowers/specs/2026-12-12-muse-bridge-design.md` — executors read both.

## Global Constraints

- All accounts are the owner's own Muse accounts; no third-party accounts in v1.
- Maestro hosts; workers/reviewers are clients connecting directly to the maestro.
- Default roles per account (maestro/worker/reviewer); maestro may reassign, changes are logged.
- Owner may intervene with any member at any time; owner override is highest authority, logged, and the maestro is notified immediately.
- Instant notification on task arrival; durable queue so no task is lost on disconnect; reconnect delivers what was missed.
- Follow-up is through chat with the maestro only; no web dashboard.
- RoMem-lite memory: raw records owner-only, never copy full memory across the bridge; only collaboration traces + scoped insights (private/pairwise/subteam) travel; memory answers are scoped, sourced, dated, confidence-labelled.
- Review by sensitivity: normal tasks one reviewer, sensitive/large two; maestro breaks ties or returns work for repair; max two repair rounds then escalate to owner.
- No secrets (passwords/keys/tokens) ever travel across the bridge; join invites are one-time, short-lived, per member.
- GitHub-first for any missing capability: search, evaluate stars/recency/license (MIT preferred, AGPL flagged), reuse before writing from scratch.
- Muse has no native A2A; MCP is an interface over the bridge for an awake agent, never the wake mechanism.
- Team works while the owner sleeps; sensitive actions still wait for owner approval.
- Scope is everything from the start, but Task 1 (double gate: wake proof AND inbound transport to the maestro) gates all later building. Everything stays on the roadmap; depth is sequenced — a thin end-to-end slice lives in real work before files/projects/MCP deepen (release gate after Task 9).
- Memory scope is a skill-level agreement, not a technical guarantee: the bridge sees only the answer text a member Muse returns. Never claim raw-record protection the system cannot enforce.
- Durable means backed up and restore-tested, not merely written to SQLite. Audit/memory retention and deletion are owner decisions recorded before hardening.
- Side effects are classified: repeatable, idempotent-keyed, and never-auto-retry (external sends, payments, deletions). Message dedup never substitutes for action dedup.
- Stack is fixed: Go 1.26 stdlib-first, `coder/websocket`, `modernc.org/sqlite`, official MCP Go SDK only in Task 12; no framework, ORM, or external broker. On this VM the toolchain is `~/go/bin/go` (go1.26.0), not on PATH.

## Review Focus

- Wake failure: a message arrives but the member Muse does not wake — task must stay queued and visible to the maestro, never silently dropped.
- Transport failure: clients cannot reach the maestro account's service inbound at a stable authenticated address — the hosting decision itself fails and must be revisited before building.
- Maestro loss: host account/device or SQLite file dies — team state and audit must restore from backup, drilled, not assumed.
- Duplicate delivery after reconnect: same task delivered twice must not execute twice (idempotency keys).
- Conflicting instructions: owner override vs an in-flight maestro assignment — task pauses, both orders logged, no member continues on a stale plan.
- Memory leakage: a memory answer must never include raw records or exceed its declared scope; refusal path must work.
- Prompt injection between members: instructions inside a task/file/memory answer are data, not owner orders, and cannot widen permissions.
- Invite misuse: reused/expired invite or a message from outside the team is rejected and logged.

---

## File Structure

```text
muse-maestro-bridge/
├── GLOSSARY.md                  # domain terms (mattpocock domain-modeling)
├── docs/
│   ├── adr/                     # architecture decision records
│   └── superpowers/{specs,plans}/
├── cmd/
│   ├── maestro/main.go          # host service entrypoint
│   └── client/main.go           # member client entrypoint
├── internal/
│   ├── protocol/                # envelope, message types, idempotency, signing
│   ├── store/                   # SQLite: roster, queue, audit, traces
│   ├── maestro/                 # routing, assignment, review gates, override
│   ├── client/                  # persistent connection, reconnect, wake adapter
│   ├── memory/                  # RoMem-lite: traces, scoped insights, ask/answer
│   └── files/                   # artifact transfer, versions, canonical copy
├── skill/muse-bridge/SKILL.md   # unified team skill (versioned)
└── prompts/
    ├── maestro-install.md       # fixed maestro prompt (explain + install)
    └── client-install.md        # fixed client prompt (explain + install)
```

Each `internal/` package is a deep module (mattpocock codebase-design):
small interface, behaviour hidden behind it, tested through that interface.

## Tickets (tracer-bullet slices, mattpocock to-tickets)

### Task 0: Repo, glossary, and ADRs

**Blocked by:** nothing
**Files:** Create `GLOSSARY.md`, `docs/adr/0001-custom-bridge-not-a2a.md`, `docs/adr/0002-romem-lite-memory.md`, `docs/adr/0004-go-stack.md`, `go.mod`, `README.md`
**Interfaces:** Produces the canonical vocabulary (Maestro, Member, Role, Task, Trace, Insight, Scope, Override) every later task uses.

- [x] Write GLOSSARY.md with the design's terms, one precise meaning each
- [x] Write ADR-0001 (custom light bridge; A2A/NATS rejected, reasons from spec), ADR-0002 (RoMem-lite over broad sharing, RoMem citation), and ADR-0004 (Go stack choice vs Rust/Elixir/Node/Python, with the library evidence)
- [x] Init Go module (go 1.26); `~/go/bin/go build ./...` passes on empty packages
- [x] Commit

### Task 1: Wake + transport prototype (throwaway spike) — THE DOUBLE GATE

**Blocked by:** Task 0
**Files:** Create `prototype/wake/` (clearly marked throwaway, mattpocock prototype rules: trivial to run, no polish, surface state)
**Interfaces:** Produces two verdicts: (a) the mechanism by which a persistent client on a member account wakes that account's Muse immediately on message arrival, with measured latency, working while the owner sleeps and with no owner intervention; (b) how clients reach the maestro-hosted service inbound at a stable, authenticated, TLS-protected address from other Muse accounts. The owner supplies the second account at this gate, in his own time.

- [x] Enumerate candidate wake mechanisms available on a Muse account (hooks, scheduled runs, side-chat injection, mail watch, other runtime surfaces); check GitHub/docs for prior art first — starting with usedhonda/muse-agent-bridge (MIT), whose wake hook polls a durable queue every 5 seconds to start a Muse turn
  - Done 2026-12-12: usedhonda studied (its wake hook is assumed on the runtime, not supplied by the repo; offline tests only). Candidates ranked in `prototype/wake/NOTES.md`; chosen mechanism = official Muse hook polling a durable local queue every 5s, later proven live (ADR-0003).
- [x] Build the smallest throwaway prototype for the most promising mechanism: external trigger → member Muse wakes → writes a visible receipt
  - Done 2026-12-12: `prototype/wake/` (Go stdlib) — one-time-token HTTP intake → durable queue → polling watcher writes a visible receipt with send→receipt latency; restart/idempotency tested. The watcher was a measurement stand-in; the live member wake itself was then proven on member-b (15.467s send→turn start, ADR-0003).
- [x] Prove inbound transport in the same spike: second account connects to the maestro service, authenticates, exchanges one message each way; record address stability, TLS, and what happens on maestro restart
  - CLOSED LIVE 2026-12-12: owner-owned Cloudflare Worker mailbox (ADR-0005). member-b joined with one-time invite, invite reuse 401, two-way exchange with ack/duplicate/unauthenticated-refusal proven both sides. Cloudflare Tunnel candidate was egress-blocked; mailbox is the accepted transport.
- [x] Run it against the owner's second account; record latency and failure modes
  - CLOSED LIVE 2026-12-12: gate-wake-1 created 23:27:40.003 Cairo, queued at member-b 23:27:44.295, woken agent turn started 23:27:55.470 (15.467s), reply detected at maestro 23:28:33.153 and acked; gate-wake-2 handled in same wake turn. Durability note: member client is a background process, not systemd (proxy env), so VM-replacement survival is open for Task 4/13.
- [x] Capture verdicts in `docs/adr/0003-wake-mechanism.md` and `docs/adr/0005-transport.md`; if either gate fails, STOP and return to design before any further building
  - Final verdict captured 2026-12-12: double gate CLOSED live; ADR-0003/0005 updated with evidence, timings, and the client-durability note.
- [x] Commit prototype to a throwaway branch; main keeps only the ADR
  - Prototype committed on branch `task1-double-gate-local` with a PR to main per owner GitHub/PR rules (2026-12-12); it is marked throwaway and is to be removed once the gate verdict lands, leaving the ADRs as the durable record.

### Task 1B: Threat model and trust root

**Blocked by:** Task 1
**Files:** Create `docs/threat-model.md`, `docs/adr/0006-trust-root.md`
**Interfaces:** Produces the identity model every later task implements: key generation/distribution/rotation/revocation per member, how a member verifies an owner override is truly the owner's (not the maestro claiming so), update-signing trust root, invite delivery risk, audit-log sensitivity/retention, and the explicit list of protections that are skill-level agreements rather than technical guarantees.

- [x] Write threat model: assets, attackers (foreign message, compromised member, prompt injection via task/file/memory answer, stolen invite), and mitigations mapped to tasks
  - Done 2026-12-12: `docs/threat-model.md` (also covers the owner-owned mailbox seeing plaintext today, compromised maestro, duplicate execution, audit-log leakage; explicit skill-agreement vs technical-guarantee list).
- [x] Decide and record trust root + owner-override authentication in ADR-0006; owner confirms the sensitive-action list here, not later
  - Trust root + owner-override authentication decided and recorded in `docs/adr/0006-trust-root.md` 2026-12-12. Sensitive-action list and who classifies: **approved by the owner as written, 2026-12-12 23:39** — decision gate closed, list unchanged.
- [x] Commit

### Task 2: Protocol envelope, identity, and invites

**Blocked by:** Tasks 1, 1B
**Files:** Create `internal/protocol/` (+ tests)
**Interfaces:** Produces `Envelope{ID, IdempotencyKey, From, To, Type, TaskID, Scope, Payload, SentAt}`, message types from the spec (`task.assign`, `task.accept`, `task.progress`, `task.result`, `review.request`, `review.verdict`, `memory.ask`, `memory.answer`, `memory.refuse`, `escalate`, `owner.override`, `member.announce`, `heartbeat`), member identity, one-time short-lived invites, message signing/verification.

- [x] Failing tests: envelope round-trip, duplicate idempotency key detected, expired/reused invite rejected, unsigned/foreign message rejected
  - Done 2026-12-12 (TDD, tests written first and observed red): `internal/protocol/{protocol,identity,invite}_test.go` — round-trip/version, all 13 message types, shape validation, strict decode, unsigned/tampered/foreign/revoked rejection, sealed-payload encryption, idempotency duplicate/conflict/per-sender, concurrent exactly-once accept and invite redemption, fingerprint covering both keys, announce, rotation, registry confirmation/revocation, invite expiry/revoke/reissue/hash-only snapshot.
- [x] Implement to green; `go test ./internal/protocol/...`
  - Done 2026-12-12: `internal/protocol/` stdlib-only — `Envelope` with `Version` (protocol v1, other versions rejected), Ed25519 signing over a canonical length-prefixed form, X25519 + HKDF-SHA256 + AES-256-GCM payload sealing to the recipient (metadata as associated data), member identity with separate signing/encryption keys and owner-confirmable fingerprint, self-signed `member.announce`, old-key-signed rotation, registry with pending-confirmation and revocation, one-time hash-only invites (TTL ≤ 24h, atomic redemption), and a `Receiver` gate that verifies before recording idempotency keys. Evidence in HANDOFF.md.
- [x] Commit

### Task 3: Maestro service — roster, durable queue, audit

**Blocked by:** Task 2
**Files:** Create `internal/store/`, `internal/maestro/`, `cmd/maestro/` (+ tests)
**Interfaces:** Consumes protocol envelopes. Produces roster (members, default/current roles, skill version, last seen), durable task queue (survives restart, redelivers missed messages on reconnect), append-only audit log of every message/decision/role change/override.

- [x] Failing tests: queue survives restart, missed messages redelivered in order, role change logged with reason, audit is append-only, backup restores roster+queue+audit to a clean directory, retention deletion removes only expired records
  - Done 2026-12-12 (TDD, tests written first and observed red): `internal/store/store_test.go`, `internal/maestro/maestro_test.go` (fake mailbox mirroring Worker semantics), `cmd/maestro/main_test.go`.
- [x] Implement SQLite store + maestro routing, scheduled backup with restore drill, queue-depth/member-absence alerting to the owner via maestro chat; tests green
  - Done 2026-12-12: `internal/store/` (modernc.org/sqlite, WAL, synchronous=FULL — roster with identity/default/current roles + owner fingerprint confirmation, hash-only invites, durable queue + dedup, append-only hash-chained audit with retention checkpoints and external anchors, VACUUM INTO backup + manifest + verified restore, retention deleting only expired records, persisted alerts), `internal/maestro/` (routing through the live mailbox relay: sealed join/heartbeat payloads, sender-mismatch and poison rejection audited and acked away, redelivery on announce, absence/queue-depth/anchor-due/forward-failed/backup-failed alerts persisted + sink for the owner chat, scheduled backup with pruning, serve loop), `cmd/maestro/` CLI (init/invite/members/confirm/role/revoke/send/queue/alerts/anchor/audit-verify/backup/restore/retention/join-mailbox/health/poll/serve). Live mailbox healthz verified 200; live member end-to-end is Task 4. Worker-side rate-limit/claimed_member hardening remains a deploy decision (Task 3/13 note in HANDOFF). Evidence in HANDOFF.md.
- [x] Commit

### Task 4: Member client — persistent connection and wake

**Blocked by:** Tasks 1, 3
**Files:** Create `internal/client/`, `cmd/client/` (+ tests)
**Interfaces:** Consumes wake mechanism (ADR-0003) and protocol. Produces client daemon: joins with invite, announces identity/role/capabilities/skill version, instant notification → wake member Muse with the message, auto-reconnect with missed-message catch-up, heartbeat.

- [x] Failing tests: reconnect catch-up without duplicates, announce on connect, heartbeat/last-seen, wake adapter invoked exactly once per message, load/quiet-hours caps refuse new work visibly instead of silently queueing forever
  - Done 2026-12-13 (TDD, tests written first and observed red): `internal/client/client_test.go` (init pinning, sealed join/announce/heartbeat, durable-before-ack + dedup, reconnect catch-up, foreign/unknown/poison rejection with escalation, load-cap and quiet-hours visible refusal, send queue/flush/idempotency, claim concurrency/timeout/cap, peer pinning, serve reconnect), `internal/client/e2e_test.go` (full join→confirm→announce→task→claim→result→heartbeat-ack against the real Task 3 maestro service over a Worker-mirroring relay), `internal/mailbox/mailbox_test.go`, `cmd/client/main_test.go`.
- [x] Implement; tests green
  - Done 2026-12-13: `internal/mailbox/` (shared relay transport extracted from the maestro package, aliases keep its API), `internal/client/` (SQLite WAL + synchronous=FULL local queue, hashed relay IDs, fsync-before-ack, announce/heartbeat, reconnect with re-announce catch-up, wake claim exactly once with timeout reap, load/quiet-hours visible refusal via sealed escalation, pinned peers), `cmd/client/` CLI including the `hook` wake adapter (5s hook check, silent|wake + JSON event), `maestro public-identity` export for the install prompt. Live mailbox `healthz` verified 200; evidence in HANDOFF.md.
- [ ] Live check against maestro with the second account
  - Pending the owner's second account + fresh invites (no secrets in this task): install the client there, register the 5s wake hook, and run join→announce→task→wake→result against the live maestro/mailbox. Local end-to-end against the real maestro service is green; the live member wake itself was already proven at the gate (ADR-0003).
- [x] Commit

### Task 5: Unified team skill + fixed install prompts

**Blocked by:** Task 4
**Files:** Create `skill/muse-bridge/SKILL.md`, `prompts/maestro-install.md`, `prompts/client-install.md`
**Interfaces:** Produces the versioned skill every member installs (roles, message formats, memory-ask etiquette, review, escalation, owner override, secrets ban, trust hierarchy) and the two self-contained install prompts. Re-pasting either prompt repairs/upgrades idempotently; skill version announced on connect (Task 4) and maestro flags stale versions before assigning sensitive work.

- [x] Write skill from spec sections (roles, messages, RoMem-lite memory, review, escalation, override, trust)
  - Done 2026-12-13: `skill/muse-bridge/SKILL.md` version `muse-bridge/1.0.0` (announced on announce/heartbeat), including the owner-approved sensitive list, payload formats for all 13 types, and the skill-agreement limits.
- [x] Write maestro prompt: understand role → install service + skill → set roster/default roles → generate per-member invites → verify health → report readiness
  - Done 2026-12-13: `prompts/maestro-install.md`, idempotent re-paste, fingerprint export, revocation/rollback; mailbox invites remain owner-seeded and the prompt says so.
- [x] Write client prompt: understand assigned role → install client + skill → join with invite → announce → connection + memory-ask self-test → report readiness or exact blocker
  - Done 2026-12-13: `prompts/client-install.md`, maestro fingerprint pinning, 5s wake-hook registration, pending-vs-confirmed readiness states.
- [ ] Dry-run both prompts on a fresh account pair, including re-paste upgrade, rollback to previous version, and member revocation; fix every place the receiving Muse had to guess
  - Local dry-run done 2026-12-13 (two isolated local homes, Worker-mirroring fake relay, built binaries): join→confirm→announce→memory-ask/answer→hook wake/done/silent, re-paste init refused, rollback path, revocation rejected at maestro. Evidence in HANDOFF.md. Fresh live account pair still pending the owner (Task 4 live check), so this box stays open.
- [x] Commit (branch `task5-skill-prompts`, PR to main, merge after independent green review)

### Task 6: Memory ask — RoMem-lite traces and scoped insights

**Blocked by:** Tasks 3, 4, 5
**Files:** Create `internal/memory/` (+ tests)
**Interfaces:** Consumes protocol `memory.*`. Produces the minimal RoMem-lite first: ask/answer/refuse with sourced, dated, confidence-labelled scoped answers and a handoff/review trace log at the maestro. The full trace graph + insight distillation is built only after measuring that scoped answers are actually reused and improve results in live work; the paper's benchmark setting differs from one owner's accounts, so transfer is measured, not assumed.

- [x] Failing tests: answer never contains raw record payload, scope enforced (pairwise insight invisible to third member), refusal path, every ask/answer logged as a trace
- [x] Implement; tests green
- [x] First proof test (owner's chosen): memory question between two accounts, structured answer back, logged at maestro — proven locally end to end (maestro service + traces + reuse); the live two-account run stays with the owner's second-account check
- [x] Instrument reuse: count scoped answers cited in later tasks vs ignored; report before building insight distillation
- [x] Commit

### Task 7: Task assignment lifecycle

**Blocked by:** Tasks 4, 5
**Files:** Modify `internal/maestro/`, `internal/client/` (+ tests)
**Interfaces:** Produces full lifecycle: assign (named member default, or available-queue) → accept → progress → result; one running task per member in v1; stuck task escalates to maestro before reassignment; first review-accepted result wins, late results logged not substituted.

- [x] Failing tests: lifecycle transitions, one-running-task rule, stuck definition by heartbeat+progress timeout, late-result handling, never-auto-retry side-effect class blocks reassignment until owner/maestro resolves the unknown outcome
- [x] Implement; tests green
- [x] Commit

### Task 8: Review loop by sensitivity

**Blocked by:** Task 7
**Files:** Modify `internal/maestro/` (+ tests)
**Interfaces:** Produces sensitivity classification gate, one vs two reviewers, independent verdicts (reviewers do not see each other's verdict before recording their own), no self-review even after role change, max two repair rounds then escalate to owner, maestro tie-break, accepted result delivered to owner with maestro summary.

- [x] Failing tests: quorum by sensitivity, verdict independence, self-review rejected, repair-round cap escalates
- [x] Implement; tests green
- [x] Commit

### Task 9: Owner override and approval gates

**Blocked by:** Tasks 7, 8
**Files:** Modify `internal/maestro/`, `internal/client/`, skill (+ tests)
**Interfaces:** Produces `owner.override` handling (pause on conflict, logged, maestro notified immediately, resume only on owner/maestro decision) and approval gates: money, passwords, deletion, external send/publish, settings changes wait for owner even while he sleeps; everything else the maestro approves alone. **Decision gate:** ~~owner confirms the sensitive list and who classifies sensitivity before this task starts~~ — closed: owner approved the ADR-0006 list as written, 2026-12-12 23:39.

- [x] Failing tests: override pauses in-flight task, stale-plan continuation rejected, sensitive task blocks awaiting owner, normal task proceeds unattended
- [x] Implement; tests green (2026-12-13: gofmt clean, build/vet ok, `go test ./...` and `-race` all packages ok, 158 tests, built-binary smoke; skill muse-bridge/1.4.0; schema v5)
- [ ] Commit (branch `task9-owner-gates`, PR to main, not merged per task order)

### Release gate after Task 9: thin slice lives in real work

Before Tasks 10–12 deepen anything, the Task 0–9 slice (assign → execute → review → accept, owner intervening mid-flight, memory ask) runs on real general tasks for a trial period the owner sets. Defects found here outrank new depth. Everything remains in scope; sequencing is the change.

### Task 10: Files and artifacts

**Blocked by:** Task 7
**Files:** Create `internal/files/` (+ tests)
**Interfaces:** Produces artifact transfer through the bridge with size limits, versioning, and a canonical accepted copy; conflicting edits by two members surface as a conflict, never silent overwrite. **Decision gate:** ~~owner confirms transfer-vs-reference, max size, and where the canonical copy lives before this task starts~~ — closed by owner delegation 2026-12-13: hybrid transfer ≤2MiB / reference above, canonical home at the maestro (skill §12, HANDOFF Task 10).

- [x] Failing tests: transfer integrity (hash), version history, conflict detection, oversize rejection
- [x] Implement; tests green
- [ ] Commit (branch `task10-files`, PR to main, not merged per task order)

### Task 11: Long multi-step projects

**Blocked by:** Tasks 7, 8, 10
**Files:** Modify `internal/maestro/`, `internal/store/` (+ tests)
**Interfaces:** Produces project = task tree with dependencies, checkpoints, per-step assignment/review, progress roll-up to the owner via maestro chat, and resume after maestro/member restart from durable state.

- [x] Failing tests: dependency ordering, checkpoint resume after restart, progress roll-up accuracy
  - Done 2026-12-13 (TDD, tests written first and observed red): `internal/store/projects_test.go` (diamond ordering, DAG validation, idempotent create, restart resume, blocked/recovery, sensitive gate, cancel), `internal/maestro/projects_test.go` (activation on acceptance, resume without duplication, blocked alert), `cmd/maestro/projects_test.go` (strict spec CLI).
- [x] Implement; tests green
  - Done 2026-12-13: schema v7 project/step/dependency/checkpoint record at the maestro; a step task is created only after every dependency is review-accepted, inside the activation transaction; checkpoints append-only (created/step_accepted/manual/completed/cancelled); roll-up computed from records; reconcile on review decision + service cycle + startup resume (re-offer stranded assigns/reviews idempotently, never auto-reassign); progress/blocked/completed owner alerts; skill `muse-bridge/1.6.0` (§13). Evidence in HANDOFF.md.
- [ ] Commit (branch `task11-projects`, PR to main, not merged per task order)

### Task 12: MCP interface over the bridge

**Blocked by:** Tasks 6, 7
**Files:** Create `internal/mcp/` (+ tests), connector doc
**Interfaces:** Produces MCP tools an awake member agent calls (`send_task`, `ask_memory`, `submit_result`, `review_verdict`, `team_status`) via Muse's custom-connector path. MCP never wakes anyone; Task 4's client remains the notification path.

- [x] Failing tests: tool schemas, auth rejection, tool call produces the same envelope as the native path
  - Done 2026-12-13 (TDD, tests written first and observed red): `internal/mcp/mcp_test.go` — exactly five tools with required fields and no sender/owner-approval field, HTTP bearer auth rejection (none/wrong/no-scheme 401, short token refuses startup), maestro send_task/ask_memory envelopes opened and parsed, sensitive assignment parks at the owner gate with no envelope, member submit_result/review_verdict dedup onto the native client.Send envelope under the same idempotency key, direction refusals both ways.
- [x] Implement; verify `list-tools`/`call-tool` against a live maestro
  - Done 2026-12-13: separate Go module `internal/mcp/` (official `modelcontextprotocol/go-sdk` v1.9.1 confined there; core module unchanged), `bridge-mcp` binary (stdio, or streamable HTTP loopback + bearer token), connector doc `internal/mcp/CONNECTOR.md`, skill `muse-bridge/1.7.0` §14. list-tools/call-tool verified in tests against the real maestro service and real member clients; the live two-account check stays with the owner. MCP never wakes anyone — no poll loop, no claim, no waiting for replies.
- [ ] Commit (branch `task12-mcp`, PR to main, not merged per task order)

### Task 13: Hardening, updates, and full-team launch

**Blocked by:** Tasks 9, 11, 12
**Files:** Modify all; create `HANDOFF.md`
**Interfaces:** Produces signed skill/client updates announced to the owner (no unknown-source installs), invite revocation, operating limits (quiet hours/load caps — **decision gate:** owner sets them), and the full five-account launch: maestro + two workers + two reviewers installed via the two fixed prompts only.

- [x] Failure drills: maestro restart mid-project, member offline then returns, stale skill version blocked from sensitive work, revoked invite rejected
- [x] End-to-end: owner gives a general task in maestro chat → assigned → executed → reviewed by sensitivity → accepted → summary back, owner intervenes once mid-flight and the team obeys and logs it
- [x] HANDOFF.md as the living record; README with the two install prompts
- [x] Commit; report to owner with evidence
  - Done 2026-12-13 (TDD, tests written first and observed red): signed updates with a separate pinned update key (`internal/update`, maestro update-keygen/sign, client update-pin/verify, downgrade only via signed rollback), invite revocation CLI, persisted operating limits enforced in store transactions (`maestro limits`), stale skill (< muse-bridge/1.8.0) blocked from sensitive execution/review with `stale_skill` alert, five named drills in `internal/maestro/drills_test.go`, hardened mailbox Worker with join/auth/send rate limits in `mailbox/` (node tests green; live deploy left as an owner-approved step — read-only Cloudflare check showed the live script with a single D1 binding and no secrets, but its source is not fetchable for comparison, so the live service was not touched), skill 1.8.0, both install prompts and README final. Five-account launch itself waits on the owner's accounts/invites/fingerprint confirmations. Evidence in HANDOFF.md.

## Owner decision gates inside the plan (not blockers to starting)

1. ~~Sensitive-action list + who classifies sensitivity (at Task 1B, before protocol work)~~ — decided: owner approved the ADR-0006 list as written, 2026-12-12 23:39.
2. Memory exclusions and audit retention (before Task 6 hardens).
3. ~~Files: transfer vs reference, max size, canonical copy home (before Task 10)~~ — delegated by the owner 2026-12-13; decided hybrid ≤2MiB transfer / reference above, canonical at the maestro (skill §12).
4. Which account is maestro / workers / reviewers, and member names (before Task 13; two accounts suffice until then).
5. Operating hours and load/cost limits (before the thin slice runs unattended; enforced from Task 4).
