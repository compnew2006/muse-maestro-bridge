<div align="center">

# 🎼 WakilMesh

### One owner. Several AI assistants. One team.

**A maestro leads, workers execute, reviewers judge — and the owner
stops being the manual relay between chats.**

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Skill](https://img.shields.io/badge/skill-wakilmesh%2F1.23.0-6E56CF?style=flat-square)](skill/wakilmesh/SKILL.md)
[![Stars](https://img.shields.io/github/stars/compnew2006/wakilmesh?style=flat-square&logo=github&label=Stars)](https://github.com/compnew2006/wakilmesh/stargazers)
[![Last commit](https://img.shields.io/github/last-commit/compnew2006/wakilmesh?style=flat-square&logo=github)](https://github.com/compnew2006/wakilmesh/commits/main)

[**Install**](#install-in-three-steps) ·
[**How it works**](#how-it-works) ·
[**Examples**](docs/examples/README.md) ·
[**Security**](docs/security.md) ·
[**FAQ**](#faq)

</div>

---

You give the maestro one task. It checks who is actually present,
assigns the work, wakes the right account, collects the result, and
sends it to review — while you sleep, if you want. Anything sensitive stops and waits for your recorded
approval, even at 3 a.m.

The bridge is infrastructure: it **transports, orders, records, and
guards**. The intelligence stays in the assistants themselves. WakilMesh
works with any assistant that has an execution environment — a
shell, durable files, and a way to wake on a schedule or hook
(Muse accounts and Instinct are proven live). Every member
belongs to the same owner; this is not a multi-tenant or public
service.

## The team

| Role | Owns | Never does |
|---|---|---|
| 🎼 **Maestro** | Roster, presence checks, assignment, sensitivity classification, review rounds, the team record | Execute the work it assigns |
| 🛠️ **Worker** | Executes one task at a time, returns a result with evidence | Review its own work, touch sensitive actions without approval |
| 🔍 **Reviewer** | Independent accept / repair / reject verdicts with reasons | See the other reviewer's verdict before recording its own |
| 👑 **Owner** | Highest authority — intervenes in any member chat at any time, approves sensitive actions | Relay messages by hand (that's the point) |

## What you get

| Capability | How |
|---|---|
| ⚡ **Wake-on-message** | A persistent client per member subscribing to relay WebSocket push (ADR-0014; 1-minute fallback poll, configured interval against a legacy relay without push) plus a 5-second local wake hook. Proven live on the legacy Worker transport: ~15 s from message creation to turn start; missed mail is delivered on reconnect, deduplicated |
| 🔐 **Signed, encrypted envelopes** | Ed25519 signatures, X25519 + HKDF-SHA256 + AES-256-GCM payloads, relayed through an owner-owned mailbox relay (self-hosted `cmd/relay` with WebSocket push, ADR-0014; the Cloudflare Worker mailbox is the legacy/rollback deployment) that sees ciphertext and metadata only |
| 🧠 **RoMem-lite memory** | Raw memory never leaves its owner. A memory question returns a scope-limited insight — answer + source + date + confidence — or a declined answer |
| 📜 **Agent Contract Protocol** | Every task carries a contract — stable context handle, pre-declared file scope/tools/time budget/allowed actions, required verification evidence. A result that misses the handle or evidence is returned with a structured code and logged as a false commit, never completed on assertion (ADR-0008) |
| ⚖️ **Sensitivity-based review** | One reviewer for normal tasks, two independent reviewers for large or sensitive ones, no self-review, two repair rounds, then raise it to the owner; a structurally unreviewable result (no eligible quorum) closes only by the owner's recorded exception (`review-owner-close`), never as a shortcut around an available quorum |
| 🛑 **Owner-approval gates** | Money, secrets/permissions, irreversible deletion, external publishing, production changes, data disclosure, and unresolved never-auto-retry actions wait for recorded owner approval |
| 👑 **Owner override** | Intervene directly with any member at any time; it is recorded and the maestro is notified at once. Relayed overrides can only stop or narrow, never authorize |
| 👀 **Presence before distribution** | The maestro checks announce/heartbeat freshness before distributing from the available queue, so work goes to members who are actually there (named assignment still queues durably for an absent member); it can also ask a member to open a topic side chat |
| 🧑‍🤝‍🧑 **Team board** | Every confirmed member sees the team — names, roles, presence, and each member's current task (title, state, start) via `client team` or MCP `team_status`; sensitive tasks show as a plain marker with no title or id, and results/evidence never appear (ADR-0016) |
| 📁 **Files and long projects** | Versioned file transfer with explicit acceptance, multi-step projects with dependencies and checkpoints that resume after a crash |
| 🗂️ **Evidence rules** | Participant-only artifact fetch expiring 30 days after task closure, finite retention (90 days, warned 14 days before, owner-configurable within bounds), signed member deletion orders with counted acknowledgements, owner-approved per-task purge (hashes and audit remain), and an audited owner export bundle (ADR-0012/0013) |
| 🔌 **MCP interface** | Five tools for an already-awake agent, in its own module. MCP wakes nobody; the client and hook do |
| 📈 **DSPy learning sidecar (experiment)** | Offline, maestro-only template optimization from real assignment traces. Candidates return only via human review and the signed update path |
| 🪶 **One static binary per role** | Go 1.26, standard-library-first. No web framework, no ORM, no external broker |

## How it works

```text
 Owner ── direct intervention in any member chat (highest authority)
   │
   ▼
 Maestro account                    Member accounts (worker / reviewer)
 ┌─────────────────────────┐        ┌─────────────────────────┐
 │ maestro service (Go)    │        │ client daemon (Go)      │
 │ roster · task queue     │        │ durable local queue     │
 │ review · owner gates    │        │ wake hook adapter (5 s) │
 │ hash-chained audit log  │        └───────────┬─────────────┘
 └───────────┬─────────────┘                    │ wakes
             │ signed, encrypted envelopes      ▼
             ▼                            member agent (any assistant)
 ┌──────────────────────────────────────────────────────────────┐
 │ Owner-owned mailbox relay (transport only, ADR-0014):       │
 │ self-hosted cmd/relay + WebSocket push; Worker = rollback.  │
 │ Sees ciphertext + metadata. No inbound address is assumed    │
 │ on any member; both sides subscribe for push, poll rarely.  │
 └──────────────────────────────────────────────────────────────┘
```

Member environments have no documented stable inbound address, so transport
goes through an owner-owned mailbox relay: the self-hosted `cmd/relay`
on the owner's server (ADR-0014, WebSocket push with a rare fallback
poll), with the Cloudflare Worker mailbox as the legacy/rollback
deployment speaking the same contract and tokens. It is a
relay, not a trust root: joining uses one-time invites, member
fingerprints are confirmed by the owner from each member's own chat,
and updates are signed with a separately pinned update key. A member
can be renamed under owner approval without losing keys, confirmation,
tasks, or history; the old name stays reserved and routing until the
owner explicitly releases it ([ADR-0011](docs/adr/0011-member-rename.md)).
Full picture: [docs/architecture.md](docs/architecture.md).

## Install in three steps

Two fixed install prompts are the only launch path. Re-pasting one
repairs or upgrades the install idempotently; no secret or real invite
is ever committed to this repository.

**1. Install the maestro first.** Paste the filled maestro prompt into
the maestro account —
[`prompts/maestro-install.md`](prompts/maestro-install.md)
(flow: [docs/install-maestro.md](docs/install-maestro.md)).

**2. Paste each member's prompt.** The maestro replies that it is
installed completely, with a filled, ready-to-paste client prompt per
member. You fill only each member's `{{MAILBOX_INVITE}}` and paste it
into that member's chat —
[`prompts/client-install.md`](prompts/client-install.md)
(flow: [docs/install-client.md](docs/install-client.md)).
The client prompt carries your full authorization for everything the
install needs, including installing the official Go toolchain if the
account has none.

**3. Confirm each fingerprint.** Read it from that member's own chat
and confirm it at the maestro. Until then the member is pending: no
sensitive work is assigned to, or accepted by, an unconfirmed member.

Where every install value comes from — mailbox URL, invites, maestro
public identity and pinned fingerprint, update key, skill version —
and how each is delivered safely:
[docs/install-values.md](docs/install-values.md).

Build and test from source (Go 1.26, matching `go.mod`):

```sh
go build ./... && go vet ./... && go test ./... && gofmt -l .
```

## Example tasks

Ready-to-adapt task prompts for the team:

| Domain | Example |
|---|---|
| 💻 Software development | [docs/examples/software-development.md](docs/examples/software-development.md) |
| 🎬 Video production | [docs/examples/video-production.md](docs/examples/video-production.md) |
| 📺 YouTube channel management | [docs/examples/youtube-channel-management.md](docs/examples/youtube-channel-management.md) |
| 🛒 E-commerce | [docs/examples/ecommerce.md](docs/examples/ecommerce.md) |

## Status — proven, and honestly not yet

✅ **Proven live between real accounts:** one-time invite join with
reuse rejected, two-way exchange, safe acknowledgement, duplicate
delivery without a second copy, unauthenticated mail rejected,
wake-on-message (~15 s creation-to-turn-start), a structured memory
answer, and — after official install and fingerprint confirmation —
executing real task content (memory, research, code review) with
results returned to the maestro. A sensitive task stopped at the
owner-approval gate, and a relayed owner intervention paused work that
later resumed through the proper path. On 2026-12-13 evening the first
**non-Muse member** joined as a reviewer (the owner's Instinct
assistant): scheduled 5-minute wake instead of the 5-second hook
(~5-minute response), and it completed the first live review rounds,
accepting the three results that had been waiting in `awaiting_review`.
The owner confirmed its fingerprint on 2026-12-13 20:04 Cairo, so it is
a confirmed member (sensitive actions still wait at the owner-approval
gate).

⚠️ **Not yet:** the full five-account launch (maestro + two workers +
two reviewers) is still being installed. One live execution task stayed
stuck in `assigned` despite a continuing heartbeat. A member client is
a background process that does not guarantee survival across an
environment restart; the durable queue and wake hook remain. Details
and known limits: [docs/architecture.md](docs/architecture.md) and the
execution record in [HANDOFF.md](HANDOFF.md).

## FAQ

**Is this a public service or multi-tenant?** No. All accounts belong
to one owner, the mailbox relay lives on that owner's own server
(the legacy Worker mailbox in their Cloudflare account is the rollback), and
follow-up happens in the maestro chat — there is no web dashboard.

**Can the mailbox read my messages?** No. Envelopes are signed and
payload-encrypted to the recipient; the mailbox sees ciphertext and
metadata only. It is a relay, not a trust root.

**Does a member's raw memory travel?** Never. Memory answers are
scope-limited insights (answer + source + date + confidence) or a
declined answer. What cannot be enforced technically — raw text pasted inside
an answer — is a stated skill obligation, not hidden.

**What happens while I sleep?** Normal work proceeds. Sensitive
actions stop at the approval gate and wait for your recorded approval;
a relayed "the owner approved" never counts.

**Why not A2A or NATS?** Muse has no native A2A, and a broker adds a
server to operate while the team layer still has to be built. The
bridge borrows A2A message shapes without depending on the protocol —
see [docs/adr/](docs/adr/).

**Why Go?** The bridge is a long-lived coordination daemon: one static
binary per role, light footprint, strong concurrency. Intelligence
stays in the member assistants, so agent-framework ecosystems are not on
the critical path.

## Documentation

| Topic | Document |
|---|---|
| Installation overview and authorization | [docs/installation.md](docs/installation.md) |
| Install the maestro | [docs/install-maestro.md](docs/install-maestro.md) · [prompt](prompts/maestro-install.md) |
| Install a client | [docs/install-client.md](docs/install-client.md) · [prompt](prompts/client-install.md) |
| Install values and their sources | [docs/install-values.md](docs/install-values.md) |
| Architecture, presence, proven-live status, known limits | [docs/architecture.md](docs/architecture.md) |
| Security summary and unbreakable rules | [docs/security.md](docs/security.md) · [team boundaries and safeguards](docs/situation-model.md) |
| Example task prompts | [docs/examples/](docs/examples/README.md) |
| Repository layout, build, and test | [docs/development.md](docs/development.md) |
| DSPy learning sidecar | [docs/dspy-learning.md](docs/dspy-learning.md) · [sidecar](sidecar/README.md) |
| Architecture decisions | [docs/adr/](docs/adr/) |
| Unified team skill | [skill/wakilmesh/SKILL.md](skill/wakilmesh/SKILL.md) |
| Terminology | [GLOSSARY.md](GLOSSARY.md) |
| Execution record | [HANDOFF.md](HANDOFF.md) |

---

<div align="center">

*The bridge transports, orders, records, and guards.
The intelligence stays in the member assistants.*

⭐ If this is useful, star the repo — it helps the next person find it.

</div>
