# ADR-0001: A light bridge designed for the team — not A2A or NATS as the base

- Status: approved (owner decision, 2026-12-12)
- Source: the design document, "Build approaches considered" and owner
  decision 13; the implementation plan, Architecture section.

## Context

The owner has several Muse accounts, each with its own memory, context, and
machine, and is today the manual relay between them. What is needed is a
durable coordination bridge: a host maestro managing the work, two workers
executing, two reviewers reviewing, and the owner intervening directly with
any member at any time, for varied general tasks, not programming only. All
accounts belong to the same owner.

Confirmed facts from the design:

- [Confirmed] Muse has no native built-in A2A support (no setting, no Agent
  Card, no A2A endpoint in the product).
- [Confirmed] Muse supports MCP through the custom-connector path, but MCP
  is a request from the agent to a tool, so it does not by itself wake a
  sleeping agent when a task arrives; it is an interaction interface for an
  awake agent, not a notification mechanism.
- Every account has a durable Linux machine, so a host service can be
  installed at the maestro and a persistent client at each member.

GitHub research before proposing (2026-12-12, as in the design):

- `a2aproject/A2A`: the official Agent2Agent protocol, ~26.9k stars,
  Apache-2.0, with active SDKs including Go (~527 stars).
- `nats-io/nats-server`: a messaging server, ~21.4k stars, Apache-2.0.
- A later search the same day for projects similar to our design found no
  matching project; the closest were very small projects (largest ★8),
  suitable for borrowing specific ideas (wake hook, task log, security
  gate) from MIT projects after inspecting their code, with nothing ready
  that removes the need to build.

## Decision

We build a **light bridge designed entirely for this team**: a service at
the maestro with a persistent connection, durable queue, audit log, and
collaboration traces; a persistent client at each member; and a unified
skill above both. We borrow A2A ideas in message shape and task lifecycle
(agent card, task states) so the door to later compatibility stays open,
without depending on the protocol itself.

The bridge is infrastructure only: it transports, orders, records, and
guards. The intelligence — understanding a task, executing it, reviewing
it, and answering memory questions — lives in the Muse accounts themselves.

## Rejected alternatives

1. **Built on A2A:** a ready standard protocol for defining agents, tasks,
   and messages, but not designed for an ensemble with roles, reviewers,
   memory asks, and owner intervention, so we would add our layer on top of
   it with extra complexity. And since Muse does not support it natively,
   we would build the wake layer and persistent client ourselves anyway; no
   gain offsets the complexity.
2. **NATS at the maestro:** proven delivery and queues for instant
   notification, but an extra server for the maestro to run, and we would
   still need the task/role/review/skill model above it. An external broker
   does not solve our hard problem (wake) and adds operations.
3. **Starting from an existing similar project:** rejected by the owner on
   the evening of 2026-12-12 after the alternatives were presented; we build
   light from scratch and borrow ideas only, starting from no existing
   project as a base.

## Consequences

- Full control over roles, review, memory asks, and owner intervention, in
  shapes designed for the team rather than adapted from a general protocol.
- The price: building the foundation (persistent connection, queue, log,
  message signing) ourselves and maintaining it.
- No official A2A compatibility in v1 (an explicit non-goal in the design);
  the borrowed message shape keeps the door open with no commitment.
- The maestro is a single point of failure for new coordination: accepted in
  v1 by the host-at-the-leader decision, and mitigated by the durable queue
  and log and a restore-tested backup (Task 3).
- Any missing capability during the build is researched on GitHub first
  (stars, last update, license — MIT preferred, AGPL flagged) before being
  written from scratch.
