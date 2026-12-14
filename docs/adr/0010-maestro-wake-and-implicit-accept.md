# ADR-0010: Maestro wake capture and implicit accept

- Status: ordered by the owner 2026-12-14 ("the clients talk to
  you and you don't pick up their messages"); implemented in
  `fix/maestro-wake-and-implicit-accept`.

## Context

Two capture defects, both proven live:

1. **The maestro agent was never woken.** Members had a 5-second
   wake hook (`client hook`); the maestro had none. Alerts landed
   in `serve.log` and the `alerts` table, local mail sat
   `status=local` in the queue with no consumer, and everything
   waited for a human to run a manual check. A reviewer's finished
   update result sat unprocessed for hours.
2. **A result before `task.accept` was rejected.** The lifecycle
   refused an assignee's signed result from `assigned` /
   stuck-from-`assigned`, even though it still had to pass the
   contract verification gate (ADR-0008) and independent review.
   This happened live twice to the same reviewer; finished work
   was recorded `rejected` and the task went stuck.

## Decision

- **`maestro hook`** mirrors `client hook`: a Muse hook
  checks it every 5 seconds; it prints `silent`, or `wake` plus
  JSON items (unread local mail, open meaningful alerts, stuck /
  awaiting-review tasks). Items are claimed durably
  (`wake_claims`) with a 30-minute renotify window: routine polls
  stay silent, a dead wake turn re-wakes instead of losing the
  item, and processed items stop appearing once acked. Recurring
  batch noise (`anchor_due`, `stale_skill`) never wakes alone.
- **`maestro inbox` / `maestro inbox-ack`** are the woken agent's
  reading surface: local mail with decrypted payloads, acked per
  item only after real processing.
- **Implicit accept:** a signed result from the assignee in
  `assigned` or stuck-from-`assigned` is itself the accept. It is
  recorded (`accepted_at`, `implicit_accept` in the audit detail),
  passes the same contract gate (insufficient evidence returns it
  unverified and the task is `running`, not stuck), and still
  needs review. Owner/sensitivity gates precede it unchanged; a
  non-assignee's result is still rejected. One-occupying-task is not waived: a member already running
  other work gets a recorded `member_busy` refusal, exactly as an
  explicit accept would. Explicit `task.accept`
  remains the preferred path — it confirms the member may start —
  but a missing accept no longer destroys finished work.

## Limits

The wake reaches the chat the hook is registered to deliver to;
it does not inject into an arbitrary open conversation. The
renotify window bounds duplicate wakes, so a genuinely new item
arriving while an identical-key item is claimed waits for its own
key (mail and alerts are per-item keys, so this does not delay
new mail).
