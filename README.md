# Muse–Muse Bridge (the Maestro and the Ensemble)

A durable coordination bridge between one owner's own Muse accounts, so
they work as one team — a **maestro** (leader), **workers**, and
**reviewers** — instead of the owner acting as the manual relay who
carries requests and results between chats.

The bridge is infrastructure: it transports, orders, records, and guards.
The intelligence stays in the Muse accounts. All accounts belong to the
same owner; this is not a multi-tenant or public service, and the
repository is private unless the owner explicitly orders otherwise.

## Features

- **Maestro-hosted team record** — roster and roles, durable task queue
  (SQLite), review rounds, owner-approval gates, file versions, long
  multi-step projects, and an append-only, hash-chained audit log.
- **Wake-on-message** — each member runs a persistent client; a 5-second
  wake hook starts a worker agent when work arrives (proven live:
  ~15 s from message creation to turn start), and missed mail is
  delivered on reconnect, deduplicated.
- **Signed, payload-encrypted envelopes** — Ed25519 signatures and
  X25519 + HKDF-SHA256 + AES-256-GCM payload encryption, relayed through
  an owner-owned Cloudflare Worker mailbox that sees ciphertext and
  metadata only. One-time invites, owner-confirmed fingerprints, and
  signed updates with a separately pinned update key.
- **RoMem-lite memory** — raw memory never leaves its owner; a memory
  question returns a scope-limited insight (answer + source + date +
  confidence) or a refusal. The maestro keeps collaboration traces only.
- **Sensitivity-based review** — one reviewer for normal tasks, two
  independent reviewers for large/sensitive ones, no self-review.
  Sensitive actions (money, secrets/permissions, irreversible deletion,
  external publishing, production changes, data disclosure, unresolved
  never-auto-retry) wait for recorded owner approval, even while the
  owner is asleep.
- **Owner override** — the owner can intervene directly with any member
  at any time; it is the highest authority, is recorded, and the maestro
  is notified at once. Follow-up happens in the maestro chat; there is
  no web dashboard.
- **Presence and side chats** — the maestro checks who is actually
  present (announce/heartbeat freshness) before distributing work, and
  can ask a member to open a topic side chat.
- **Go 1.26, standard-library-first** — one static binary per role
  (`maestro`, `client`), no web framework, no ORM, no external broker.
  An MCP interface for an already-awake agent lives in its own module.
- **DSPy learning sidecar (experiment)** — offline, maestro-only
  template optimization from real assignment traces; candidates return
  only via human review and the signed update path.

## Quick start

Install the **maestro first**, then the members. The two fixed install
prompts are the only launch path; re-pasting one repairs or upgrades the
install idempotently, and no secret or real invite is ever committed to
this repository.

1. Paste the filled maestro prompt into the maestro account:
   [`prompts/maestro-install.md`](prompts/maestro-install.md)
   (flow: [docs/install-maestro.md](docs/install-maestro.md)).
2. The maestro replies that it is installed completely, with a filled,
   ready-to-paste client prompt per member. The owner fills only each
   member's `{{MAILBOX_INVITE}}` and pastes it into that member's chat:
   [`prompts/client-install.md`](prompts/client-install.md)
   (flow: [docs/install-client.md](docs/install-client.md)).
3. Confirm each member's fingerprint — read from that member's own
   chat — at the maestro. Until then the member is pending: no sensitive
   work is assigned to, or accepted by, an unconfirmed member.

Where every install value comes from (mailbox URL, invites, maestro
public identity and pinned fingerprint, update key, skill version):
[docs/install-values.md](docs/install-values.md).

Build and test (Go 1.26, matching `go.mod`):

```sh
go build ./... && go vet ./... && go test ./... && gofmt -l .
```

## Documentation

| Topic | Document |
|---|---|
| Installation overview and authorization | [docs/installation.md](docs/installation.md) |
| Install the maestro | [docs/install-maestro.md](docs/install-maestro.md) · [prompt](prompts/maestro-install.md) |
| Install a client | [docs/install-client.md](docs/install-client.md) · [prompt](prompts/client-install.md) |
| Install values and their sources | [docs/install-values.md](docs/install-values.md) |
| Architecture, presence, proven-live status, known limits | [docs/architecture.md](docs/architecture.md) |
| Security summary and unbreakable rules | [docs/security.md](docs/security.md) · [threat model](docs/threat-model.md) |
| Example task prompts (software, video, YouTube, e-commerce) | [docs/examples/](docs/examples/README.md) |
| Repository layout, build, and test | [docs/development.md](docs/development.md) |
| DSPy learning sidecar | [docs/dspy-learning.md](docs/dspy-learning.md) · [sidecar](sidecar/README.md) |
| Architecture decisions | [docs/adr/](docs/adr/) |
| Unified team skill | [skill/muse-bridge/SKILL.md](skill/muse-bridge/SKILL.md) |
| Terminology | [GLOSSARY.md](GLOSSARY.md) |
| Execution record | [HANDOFF.md](HANDOFF.md) |

## Status

Tasks 0–13 are built, independently reviewed, and merged. The double
gate — transport between two real accounts through the owner-owned
mailbox, and wake-on-message — is proven live, as is executing task
content (memory, research, code review) after official install. Honest
details, including what is *not* proven yet and the known limits, are in
[docs/architecture.md](docs/architecture.md).
