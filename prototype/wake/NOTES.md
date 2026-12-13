# NOTES — local wake and transport prototype (Task 1, throwaway)

> This prototype is **explicitly disposable**: thrown away after the gate
> ruling, never turned into production code. The real code comes in
> `internal/` after Task 1 and 1B. The ruling and evidence are in
> `docs/adr/0003-wake-mechanism.md` and `docs/adr/0005-transport.md`. Here:
> the idea, the alternatives, and how the experiment runs.
>
> **Honesty note:** no live Muse was woken in this local work, and that
> was never claimed. The watcher here is a measurement substitute (it writes
> a receipt) for the candidate wake mechanism, not the mechanism itself.

## 1. The usedhonda/muse-agent-bridge precedent — what it actually is

Source: reading its README, `docs/worker.md`, `docs/runtime-lifecycle.md`,
and `deploy/run-wake.sh` via `gh` on 2026-12-12. MIT repository, 8 stars,
created 2026-10-23, last push 2026-10-31 (`gh repo view` data). **No code
was copied**; what follows is an attributed description of the idea.

- [Confirmed — from its README] The bridge receives Slack (Socket Mode) or
  Telegram, filters messages by local audience configuration, writes accepted
  ones to a **durable local queue**, and exposes a worker CLI
  (`bridge.worker`) that claims the turn and replies.
- [Confirmed — from its README and worker.md] "wake hook (5-second poll)
  starts a Muse turn" — but the repository **does not provide the hook
  itself**: it states "You must supply the model/runtime, its wake hook, and
  secure credential injection" and "Register a wake hook in your existing
  runtime… no faster than every five seconds". That is, the hook is a
  registration in a runtime the account holder already has, periodically
  calling `python -m bridge.worker next --with-context` (or
  `deploy/run-wake.sh`, which passes the same call), returning JSON that is
  either `null` (nothing) or an event packet, and the runtime must start one
  Muse turn for a non-empty packet.
- [Confirmed — from worker.md] `hookPollIntervalSec` in the configuration
  **schedules nothing by itself**; scheduling is the runtime's responsibility.
  And `run-wake.sh` "does not start a listener/model, install a scheduler, or
  mark any work complete".
- [Confirmed — from its README] Their tests are offline, with local contracts
  and fake platform replies, and "do not establish live service…
  acceptance"; they have no documented live proof of a single candidate on
  either platform.
- [Confirmed — from runtime-lifecycle.md] They themselves count listener /
  polling / execution lifecycle as three separate responsibilities, child
  process survival after a short poll ends is unproven, and they offer no
  `nohup`/`setsid` recipe as a substitute for a supported lifecycle mechanism.

### What the precedent proves and does not prove

- It proves [confirmed]: the pattern "a listener writing a durable queue +
  short periodic polling claiming the next event + a receipt/reply bound to a
  durable event id + no automatic retry on delivery ambiguity" is a pattern
  that can be built and tested locally, and a 5-second interval is the limit
  its author chose for polling.
- It does **not** prove [confirmed from their texts]: that an ordinary Muse
  account has a surface for registering such a wake hook, that a Muse turn
  actually starts from periodic polling, live response time, or listener
  survival across runtime restart. Their hook is an **assumption about the
  runtime**, not a documented Muse capability.
- The lesson carried to our idea (not their code): separate durable receiving
  from wake from execution, make the queue the truth, claim by a stable id,
  and never auto-retry ambiguity.

## 2. Candidate wake alternatives on a Muse account

Local sources: `~/docs/chat/scheduling-and-watching.md`,
`~/docs/scheduling-and-watching.md`, and the `hooks` and `cron` tool
descriptions in the current runtime. Anything with no source is marked a
guess and is not built on.

| Candidate | What it is | Local ruling |
|---|---|---|
| **Hooks** (periodic polling waking an agent) | [Confirmed] A light Bash script under `~/hooks/scripts/` polled periodically (minimum interval **5 seconds** per the tool description), ending in one decision, `silent` or `wake`; on `wake` a worker agent starts with a registered instruction and the event reason/payload. The script polls local or public data, **with no secrets and no connector credentials**. New hooks start disabled and are dry-run tested before enabling. | **Most promising.** Matches the usedhonda pattern (polling a queue every 5 seconds) with an official documented surface instead of an assumed hook. The local queue is a file on disk, so the script polls it with no secret at all. Expected wake time [likely]: 0–5 seconds of poll wait + agent start time (unmeasured). |
| **Scheduled tasks (cron)** | [Confirmed] An agent running on a schedule (minute-unit intervals in the examples); timing is "loose… give or take minutes"; no process watches between polls; the result is a chat message + push to the owner. | [Confirmed] Slower than the "instant notification" need (owner decision 8: no periodic polling as the base, and at minute intervals instant collapses). Fit as a safety net / stuck escalation, not the primary wake mechanism. |
| **Side-chat injection** | [Partially confirmed] A side chat is a conversation surface inside Muse, and the main agent can message another chat. The local docs contain no surface letting an external process (the bridge client) inject a message into a side chat to start a turn. | [Guess] Unavailable to a local process; never relied on. If an official surface appears later, revisit. |
| **Email watching** | [Confirmed] Email is a connector the agent reads when it runs; watching means cron/hook polling. A hook has no connector credentials, so it cannot read email itself; cron reads but at minute intervals with loose timing, and external sending stops on approval. | [Likely] A theoretically possible slow alternative transport channel, not instant wake. The gate is not built on it. |
| **Persistent systemd service** | [Confirmed] The guest has systemd (verified locally: `systemctl is-system-running` → `running`), and the docs describe services for programs that stay running (listeners/local servers), with a warning: a minimal boot target, no assumption of survival across VM replacement without a supported start path, and no inheritance of tool credentials. | [Confirmed] This is the **receiving** surface (a persistent client connecting to the maestro and writing the queue), not the wake surface: a service alone does not start a Muse turn. The candidate combination: a service receiving and writing a queue + a hook polling the queue every 5 seconds and waking the agent. Service survival across VM replacement is [unproven] and needs a supported start path tested live. |
| **Feed / other surfaces** | [Confirmed] Feed is background generation on a system-controlled schedule, not the agent's. | Unrelated to wake on an external event. Excluded. |

Local summary: **first candidate = a hook polling a durable local queue every
5 seconds**, with the persistent client (a service) writing the queue. This
matches the usedhonda idea but with a documented Muse surface. What was not
yet proven: that `wake` starts an actual turn that reads the message and
replies in acceptable time while the owner sleeps — that is live proof on a
second account, not an inference from docs.

Note: no hook, cron, or persistent service was created in this local work;
creating durable state on the account is outside the authorized "local only"
scope here and is left to the live gate step with owner approval.

## 3. The local prototype in this directory

`main.go` (Go standard library only) with three commands:

- `serve`: a local HTTP server (loopback) generating a **one-time token** at
  start, printing it once to the operator, and keeping only its SHA-256 hash
  in memory (never written to disk or into git). The first successful
  `POST /msg` consumes it; reuse is 401; a wrong token is 401 and does not
  consume the correct one. Accepted messages are appended to
  `state/queue.jsonl` with fsync, keyed by a client idempotency id: a
  duplicate id never inserts twice, even after a server restart.
- `watch`: polls the queue periodically (default 200ms for local measurement;
  the real hook is no faster than 5s) and writes a visible receipt
  `state/receipts/<id>.json` with send time, receipt time, and `latency_ms`.
  Receipt creation is `O_EXCL`: a watcher restart delivers what was missed and
  never writes a second receipt.
- `send`: sends a message with the token from the `WAKE_TOKEN` environment
  variable (never passed as a command-line argument, where it would remain in
  shell history).

Running a manual experiment (state under `/tmp` so the repository stays
clean):

```sh
~/go/bin/go build -o /tmp/wake-proto ./prototype/wake
mkdir -p /tmp/wake-state
/tmp/wake-proto serve -dir /tmp/wake-state        # prints the one-time token
WAKE_TOKEN=<redacted>
/tmp/wake-proto watch -dir /tmp/wake-state -once  # writes the receipt
cat /tmp/wake-state/receipts/demo-1.json
```

Tests: `~/go/bin/go test ./...` — covering wrong-token refusal without
consumption, token consumption after the first success, no duplicate id across
restart, queue survival after server death, one receipt across watcher
restart, and refusal of a path-shaped id.

## 4. Explicit prototype limits

- Loopback only, no TLS, no persistent connection, no second account: real
  transport (a secure stable inbound address for the maestro) was not touched
  here — see ADR-0005.
- The watcher is an ordinary Go process, not a hook or a Muse: locally
  measured receipt time is an optimistic lower bound and does not represent
  agent wake time.
- The one-time token here simulates a join invite, not an identity design;
  identity, signing, and the trust root are in Task 1B and 2.
