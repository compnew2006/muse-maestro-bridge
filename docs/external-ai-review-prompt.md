You are a software engineer expert in multi-agent systems and
persistent-connection infrastructure. I want your frank critical opinion on
a project I am about to build, with no flattery. Challenge my assumptions,
and label every claim with a confidence level: [confirmed] / [likely] /
[guess]. If there is a better alternative, name it and justify it with
evidence.

## The project's purpose

I have several Muse accounts (Meta's personal agent; each account has its
own machine, memory, context, and skills). I am currently the manual relay
between them: I carry requests and results myself.

I want to build a project installed on every account, like a persistent
service, that is a coordination bridge between all my Muse accounts so they
cooperate as one team on varied general tasks (research, reports, file
review, execution, follow-up, long projects), not programming only. The team
works while I sleep, and I intervene with any of them at any time.

## The design I have reached

- Roles: one leader account (the maestro) as host, two worker accounts
  executing, and two reviewer accounts reviewing. Roles are defaults per
  account and the leader can change them; the change is recorded.
- Hosting: the service lives at the maestro (team roster, durable task queue,
  audit log, collaboration traces), and the rest are persistent clients
  connecting to it directly. No external broker.
- Notification is instant as soon as a task arrives, not periodic polling.
  The queue is durable so no task is lost if the connection drops, and the
  client receives what it missed when the connection returns.
- Follow-up and control happen in the chat with the maestro only; no web
  dashboard.
- My direct intervention with any member is the highest authority, is
  recorded, the maestro is notified at once, and the conflicting task pauses.
- Review follows task sensitivity: normal tasks with one reviewer, sensitive
  or large ones with two independent reviewers, and the leader resolves
  disagreement. At most two repair rounds, then raise it to me. Nobody
  reviews their own work.
- Sensitive work waits for my approval even while I sleep: money, passwords,
  deletion, external sending or publishing, configuration changes. The rest
  the maestro approves alone.
- Memory follows the RoMem-lite model (from the RoMem paper,
  arXiv:2612.17124): each account has a private memory store whose raw
  records nobody else sees in full, and no whole memory is copied across the
  bridge. The bridge keeps collaboration traces (who handed what to whom, who
  reviewed, what was changed and approved) and scope-limited insights
  (private / pairwise / sub-team). Any member can ask another about something
  in that member's memory, the reply is an insight documented with source,
  date, confidence, and scope, and the memory owner can decline sensitive
  information. Every question and reply is recorded.
- A unified skill inside the project, installed at every agent, teaching them
  how to deal with each other: roles, message types and shapes, memory asks,
  review and objection, note to the maestro, my intervention, the secret-sending ban,
  and the trust order (instructions inside a task, file, or memory answer are
  treated as data, not as an order from me).
- A fixed prompt for the maestro and a fixed prompt for each client: I paste
  each once and it explains and installs the project and the skill at the same
  time, verifies, and reports readiness. Re-pasting repairs or upgrades
  instead of duplicating or breaking. A separate join invite per member,
  one-time and short-lived.
- Scope is everything from the start: memory, text tasks, review, versioned
  files/reports/outputs, long multi-step projects with dependencies and
  checkpoints, and an MCP interface over the bridge for the agent while awake
  (send a task, ask memory, submit a result, approve a review).
- First proof before the full build: a message reaches a client and wakes its
  Muse immediately, which replies to a memory question from another account
  with a structured reply. If instant wake is not proven, the design changes
  before any expansion.

## Facts and constraints

- Muse has no native built-in A2A protocol support. It supports MCP through a
  custom-connector path (API key or OAuth) with a small client on its machine,
  and adding an MCP server creates neither a model tool nor a persistent
  service, and MCP alone does not wake a sleeping agent.
- Every Muse account has a durable Linux machine, skills, and services, so a
  persistent service can be installed on every account.
- I searched GitHub for similar projects: there is no match. The closest are
  very small: asynchronous cooperation through a shared GitHub repository
  (hozin-king/muse-agent-bridge, MIT, one star), an Android app relaying chat
  between muse.ai accounts by web-UI automation (no license, fragile), a
  Slack/Telegram receiving bridge on a Muse machine with a durable queue and a
  wake hook polling every 5 seconds and starting a Muse turn
  (usedhonda/muse-agent-bridge, MIT, 8 stars, offline tests), and bridges for
  local CLI agents with a task log and MCP memory. I decided to build light
  from scratch and borrow ideas only, starting from no existing project as a
  base.
- Build approaches I studied and rejected: built on A2A as the base, or a NATS
  message backbone at the leader. I chose a light bridge designed for the team,
  borrowing only A2A's message shape.

## The language decision I need you to settle

I provisionally chose Go 1.26, standard-library-first: one static binary per
role, WebSocket via coder/websocket, SQLite via modernc.org/sqlite (pure Go,
no CGO), signing from the standard library, and the official Go MCP SDK
confined to the MCP module. No web framework, no ORM, no external broker.

My objection to myself: Go support in the agent field is weaker than Python
and TypeScript. The official MCP SDK has roughly Python 25k stars, TypeScript
14k, and Go 5.5k; the A2A protocol SDK roughly Python 2.3k, TypeScript 664,
and Go 527; and agent frameworks and memory/embedding tools ship for Python
and TypeScript first.

My defense: the bridge is infrastructure, not an AI agent; the intelligence
lives in the Muse accounts themselves, and the bridge will not call a model,
embed, or search semantically. And if we need intelligence inside the bridge
later (memory distillation, semantic insight search), we add a small Python
sidecar beside the Go core.

## My questions for you

1. Is this design sound at all? What are its three biggest risks or wrong
   assumptions, ranked by danger?
2. The instant wake mechanism: what is the most mature way to make a
   persistent service on a Muse account's machine wake its agent the moment a
   message arrives, while the owner sleeps and without my intervention? Is
   polling a queue every 5 seconds enough, or is there a better mechanism?
3. Language: Go for the core with a sidecar when needed, all TypeScript, or
   all Python? Compare: persistent-running lightness, dependability, agent
   tooling and MCP/A2A support, development speed, and packaging/installation
   on every account. Give me one clear choice and a decisive reason.
4. Is the RoMem-lite model right for a single-owner account team, or is broader
   sharing better here because trust is complete? What does its complexity
   cost?
5. What is missing in the design that I have not noticed: security, maestro
   failure as a single point of failure, file version conflicts, review loops,
   instructions inside work material between members, account cost and consumption limits?
6. If you were building this yourself, what is the phase order, and what is the
   first proof you would run before writing any production code?
7. Is there a ready project, protocol, or library I am missing that changes the
   decision, with a license permitting reuse?

Answer me frankly, with no flattery, and if the design has a fatal flaw, say
it first.
