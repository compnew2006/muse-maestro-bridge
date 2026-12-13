# ADR-0003: Wake mechanism — a hook polling a durable queue (gate closed live 2026-12-12)

- Status: **accepted and proven live (2026-12-12)** — the wake half of the
  double gate closed in a live experiment on the second account (member-b)
  with no owner intervention during measurement.
- Source: implementation plan Task 1 (the double gate), the design's
  "Constraints and confirmed facts" and "First proof gate", and
  `prototype/wake/NOTES.md`.

## Context

The whole project rests on one unconfirmed capability: a persistent client
on a member account waking that account's Muse immediately when a message
arrives, while the owner is asleep, with no owner intervention (owner
decisions 8 and 15). MCP does not wake (a request from an awake agent to a
tool), and Muse has no native A2A. The closest precedent,
usedhonda/muse-agent-bridge (MIT), uses a wake hook polling every 5 seconds
— but inspecting its code and docs shows it **does not provide the hook**:
it asks for the hook to be registered in an existing runtime and assumes it,
and its offline tests do not prove live acceptance (detail and attribution
in NOTES.md; no code was copied).

## Local ruling

**First candidate for the wake mechanism: an official Muse hook polling a
durable local queue every 5 seconds, waking a worker agent when an
undelivered message exists.** The persistent client (a systemd service on
the guest) is responsible only for receiving and writing the queue; wake is
the hook's responsibility; execution is the woken agent's turn. A three-way
split on the precedent's lesson, with a documented surface instead of an
assumed one.

Candidate evidence:

- [Confirmed — local docs and the hooks tool description] The hook is a
  light polling script ending in `silent` or `wake`; on `wake` a worker
  agent starts with a registered instruction and the event payload; the
  minimum poll interval is 5 seconds — the precedent's own interval; the
  script polls local data with no secrets and no connector credentials, so
  polling a queue file on disk suits it; new hooks start disabled and are
  dry-run tested before enabling.
- [Confirmed — local docs] The alternatives are weaker: cron at minute
  intervals with loose timing (fit as a safety net, not instant wake); no
  documented surface for injecting a side-chat from an external process;
  email watching passes through cron/hook and inherits their slowness; a
  systemd service receives and does not wake; Feed runs on a system schedule,
  not events. (The full alternatives table with
  [confirmed]/[likely]/[guess] marks is in NOTES.md.)
- [Likely] Wake latency = 0–5 seconds of poll wait + the agent's start and
  message-read time. The second part was entirely unmeasured, so no number
  was promised.

## What was proven locally (throwaway prototype, one account)

The prototype in `prototype/wake/` (Go standard library only): a local
server accepting a message with a one-time token and writing it to a durable
on-disk queue, and a watcher picking it up and writing a visible receipt
with send→receipt time, idempotent by message id. The watcher is a
**measurement substitute** for the hook, not the hook itself.

Verification commands and output (2026-12-12, on this account):

```text
$ ~/go/bin/go test ./... -v   (abridged)
=== RUN   TestWrongTokenRejectedAndDoesNotConsume
--- PASS
=== RUN   TestOneTimeTokenConsumedAfterFirstSuccess
--- PASS
=== RUN   TestDuplicateIDNeverEnqueuesTwice
--- PASS
=== RUN   TestQueueSurvivesRestartAndReceiptWrittenOnce
--- PASS
=== RUN   TestBadIDRejected
--- PASS
ok  muse-maestro-bridge/prototype/wake
```

Local live experiment (state under /tmp, deleted afterwards with its logs;
the token was never saved in any repository file):

```text
healthz: ok
-- wrong token:            HTTP 401 unauthorized (bad or already-used one-time token)
-- correct one-time token: HTTP 200 {"duplicate":false,"id":"demo-1","queued":true}
-- token reuse:            HTTP 401 unauthorized (bad or already-used one-time token)
(server killed before watcher ran; queue.jsonl still held demo-1)
-- watcher drain #1:       receipt written: .../receipts/demo-1.json
                           latency_ms: 21.95   (send → receipt after restart)
-- watcher drain #2:       (nothing — no redelivery after watcher restart)
-- live poll (200ms):      latency_ms: 96.84   (send → receipt, watcher running)
```

That is, proven locally: a durable queue that does not lose a message when
the server dies before delivery, delivery after the watcher returns, no
duplication across restart or resending the same id, and trial authentication
with a one-time token. These receipt times are local Go-process times at a
200ms poll — **not** agent wake times, and the real hook poll is no faster
than 5 seconds.

## What was not yet proven — the explicit stopping point

**No Muse was woken live in this work, and that was never claimed.** No
hook, cron, or persistent service was created on the account. The gate stayed
open until it was executed on the second account when delivered, in exactly
these steps:

1. Install the trial client on the second account: a service receiving a
   message and writing it to a durable local queue (or a first manual queue
   write, to isolate the wake variable alone).
2. Create a hook at a 5-second interval polling the queue (dry-run first,
   then enable with owner approval), instructed to: read the undelivered
   message, write a visible receipt with the wake time, and reply to a trial
   memory question with a structured reply (answer + source + date +
   confidence).
3. Send a message with the owner not intervening; measure send→turn-start
   time, send→receipt time, and whether the turn completed with no human
   touch.
4. Deliberate failure cases: a message during client absence/restart (stays
   in the queue and is delivered after return with no duplication), two
   consecutive messages, and a message from an unauthenticated source
   (refused, logged, and waking no execution).
5. Record the results here and update the status: success = closing the wake
   half of the gate; failure = stop and redesign notification before any
   other build, as the plan requires.

Until those five steps were done, any talk of "proven instant wake" was
forbidden in project documents and reports.

## Live closure (2026-12-12, member-b account)

With the owner's explicit approval, member-b enabled a persistent client
pulling the mailbox every 5 seconds into a durable local queue, and an
official hook at a 5-second poll interval polling the queue. Live wake
measurement (all times Cairo):

- `gate-wake-1` was created at the server 23:27:40.003, entered member-b's
  local queue 23:27:44.295, and the woken agent's turn started 23:27:55.470
  — **15.467 seconds from creation to turn start**.
- The reply was prepared 23:28:21.326, discovered at the maestro
  23:28:33.153, and acknowledged.
- `gate-wake-2` was handled in the same wake turn, and its reply arrived and
  was acknowledged — two consecutive messages with no loss and no duplication.
- Before that, the memory question `gate-memory-1` proved the full path:
  pull, durable queue write, safe acknowledgement, and a structured reply
  (`gate-memory-1-reply`: answer/source/date/confidence, no raw records)
  that reached the maestro and was acknowledged.

Ruling: **the wake half is closed.** The approved mechanism: a persistent
client writing a durable local queue before acknowledgement, and a
5-second hook waking the agent.

### Open durability note (from member-b)

Its persistent client is a background process, not a systemd service: a
systemd service does not inherit the credentialed egress-proxy environment,
so its pulls failed, and secrets are never copied into a unit or environment
file. The background process does not guarantee survival across VM
replacement, while the hook and the durable queue remain. Client durability
across VM replacement is an open item for the client and hardening tasks
(Task 4/13) and does not reopen the gate: what was proven is the wake
mechanism itself.
