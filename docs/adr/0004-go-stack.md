# ADR-0004: Go 1.26 for the core — standard-library-first, no framework, no broker

- Status: approved and final (owner decision, 2026-12-12; confirmed the same
  evening after an engineering review)
- Source: the design document, "Left to the implementer"; the implementation
  plan, Tech Stack and global constraints.

## Context

The bridge is a coordination service with a persistent connection: a maestro
hosting a queue and log and routing messages, and a persistent client at
each member reconnecting, receiving what it missed, and waking its agent.
The owner set the selection criterion: **lightest, fastest, and most
dependable** for this kind of service, and set the project boundary with it:

> The bridge is infrastructure: it transports, orders, records, and guards.
> The intelligence lives in the Muse accounts.

That is, the core does not understand or analyze content and does not distill
memory; that is the agents' work. The design and plan contain no comparative
performance numbers between languages, and this decision is not built on
invented numbers; it is built on the language's fit for a long-lived
persistent-connection service installed on multiple accounts with the least
possible effort.

## Decision

- **Go 1.26** for the whole core, standard-library-first.
- **One static binary per role**: `maestro` for the host service and
  `client` for the member client; installation is copying one file, with no
  runtime environment and no system dependencies.
- Persistent connection: `net/http` + `coder/websocket` (ISC; described by
  the plan as minimal/idiomatic and actively maintained).
- Storage at the maestro: SQLite via `modernc.org/sqlite` (pure Go, no CGO,
  WAL mode) for the queue, log, and collaboration traces — so the binary
  stays static and portable as-is.
- Formats, signing, and logging from the standard library: `encoding/json`
  for envelopes, `crypto/ed25519` for message signing, `log/slog` for logs.
- The official Go MCP SDK is confined to the MCP module alone (Task 12); the
  core has no MCP dependency, because MCP is an interface for an awake
  agent, not a notification mechanism.
- **No web framework, no ORM, no external message broker** (see ADR-0001 for
  rejecting NATS).

On the current development machine the toolchain is at `~/go/bin/go`
(go1.26.0) and not on PATH; the build and test commands in the README use
that path explicitly.

## Alternatives considered

The plan requires documenting the choice against Rust, Elixir, Node, and
Python. The following assessment uses the owner's criteria (lightness, speed,
and dependability for a persistent-connection service installed on several
accounts) and is a fit assessment, not a performance measurement:

- **Rust:** excellent performance and memory safety, but far higher
  development and maintenance cost for an infrastructure core that does not
  need that level; the weight is misplaced as long as the bridge does not
  analyze content.
- **Elixir:** its process model suits persistent connections in theory, but
  it is an extra runtime environment on every account with less available
  expertise in the implementation team, for a gain a service of this size
  does not need.
- **Node/TypeScript:** fast to develop, but a persistent service with npm
  dependencies and a runtime environment at every member is heavier to
  install and run than one static binary, and long-lived dependability is
  the decisive criterion here.
- **Python:** excellent for scripts, but the heaviest to install across
  multiple accounts (environment and packages) and the least fit for one
  static, dependency-free persistent-connection service.

## Consequences

- Installing a new member is copying one binary plus the unified skill; the
  fixed install prompt stays short and repairable by re-pasting.
- The core has a small surface: standard library + two deliberate
  dependencies (websocket and SQLite) + the MCP SDK isolated in its module.
  Every new dependency passes GitHub research first (stars, maintenance,
  license) before being added.
- **The single condition for revisiting:** if the bridge itself one day has
  to analyze or distill memory instead of only transporting insights, the
  language decision is reopened; as long as the boundary holds
  (infrastructure transports, orders, records, and guards, and the
  intelligence lives in the Muse accounts), the decision is final and is not
  re-raised with every task.
