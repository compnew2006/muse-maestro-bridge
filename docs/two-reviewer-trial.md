# Two-reviewer review + interruption trial

Purpose: prove, with non-sensitive data, the full review cycle the
second-account Instinct evaluation asked for — two independent
reviewers, repair, reject-and-close, and recovery after an
interruption — before any live review traffic moves onto WakilMesh.

## Local protocol proof (done, rerunnable)

`TestTrialTwoReviewersRepairInterruptRecover`
(`internal/maestro/trial_test.go`) runs the whole scenario against
the real maestro service and store with four local identities
(maestro, worker, reviewer-a, reviewer-b) and a fake mailbox:

1. Sensitive task assigned (owner approval recorded), accepted,
   result submitted with contract evidence.
2. Both reviewers receive sealed review requests; neither request
   names the other reviewer, and reviewer-a's repair verdict sends
   nothing to reviewer-b (independence).
3. Split verdicts (repair vs accept) park in `awaiting_tiebreak`;
   the maestro tie-break sends the task to repair round 1.
4. Executor resubmits; reviewer-a accepts round 2; then the
   maestro store is closed mid-review (interruption) and reopened
   on the same database. The recorded verdict survives, a
   byte-identical redelivery of the same sealed verdict does not
   double-count or close the task, and reviewer-b's accept closes
   it exactly once (`accepted`, accepted result = round-2 result).
5. A second sensitive task is rejected by both reviewers and
   closes as `rejected`.
6. The audit hash chain verifies across the interruption.

Run it:

```bash
go test ./internal/maestro/ -run TestTrialTwoReviewersRepairInterruptRecover -v -count=1
```

The interruption is a clean store close inside one process;
the mailbox server, tokens, and clock keep running. It is not a
process kill or a mailbox outage — the live rerun below covers
those. Honest limit: this is a local protocol proof with local
identities. It does not prove two real accounts on separate
platforms, their wake cadence, or a supported connection inside
any third-party assistant. That live proof is still owed.

## Live rerun on the self-hosted relay (ready, waiting on a second reviewer)

Prepared 2026-12-15 (owner order 03:36 Cairo) for execution the
moment a second real reviewer is confirmed. State at
preparation: the joined Instinct member is renamed
`instinct781`, confirmed reviewer on `wakilmesh/1.19.0`, present
on the Contabo relay; `member-b` is a confirmed worker on
`wakilmesh/1.19.0`. There is still only **one** real reviewer,
so the live two-reviewer cycle remains **not proven**. No invite
goes to the evaluating (Saudi-number) account until it asks for
one, and nothing here claims official Instinct support.

Prerequisites, all verified live before starting (record each
with a Cairo timestamp):

- Executor and both reviewers `present` in `maestro presence`,
  confirmed, skill at or above `wakilmesh/1.18.0` (the
  sensitive floor is 1.10.0, but evidence-deletion orders need
  1.18.0 or they sit visibly `blocked_stale_skill`), on the
  Contabo relay.
- A fourth confirmed member seated as non-participant witness
  for scenario B's nothing-received check.
- Relay healthz ok; maestro push connected; no open alerts.
- Owner approval recorded for the sensitive trial task (the
  sensitive gate is part of what is being proven, not went around).

Scenario A — accept after repair, with a real interruption
(non-sensitive data only, e.g. review a README wording change;
classified sensitive solely to seat two reviewers):

1. Maestro assigns the task as sensitive with a contract
   (context handle, bounds, required evidence
   `execution_receipt` + `file_checksum`); owner approval
   recorded; executor accepts and submits.
2. Both reviewers receive sealed `review.request`s. Confirm
   neither request names the other reviewer and neither verdict
   is visible to the other reviewer before they give their own
   (ask each, record answers with timestamps).
3. Reviewer A returns `repair` with a structured finding;
   reviewer B returns `accept`. Split verdicts park in
   `awaiting_tiebreak`; maestro tie-break sends the task to
   repair round 1. Record that B received nothing about A's
   finding.
4. Executor repairs and resubmits; round 2 requests go to both
   reviewers. Reviewer A accepts.
5. **Real interruption, mid-round-2:** first record the
   pre-stop state (task state, verdicts recorded so far,
   queue counts, audit head) so a verdict counted before the
   stop cannot be mistaken for recovery after it; then stop
   the maestro service
   (`maestro serve`) *and* restart the relay service on Contabo
   while reviewer B's verdict is in flight or queued; wait at
   least one wake cycle of each member (Muse hook ~seconds,
   Instinct scheduled wake ~5 min), then restart both. This is
   a process kill and a relay outage, not a clean store close.
6. Reviewer B accepts (its client queue retries the identical
   sealed envelope if the first send was interrupted — a
   transport retry of the same envelope, never a re-drafted
   verdict). The task must close
   `accepted` exactly once, accepted result = round-2 result,
   no verdict double-counted, no result lost, no duplicate
   review request acted on, owner summary delivered,
   `maestro audit-verify` passes.

Scenario B — reject and close (throwaway task, same seating):

1. Executor submits a deliberately wrong non-sensitive result.
2. Both reviewers reject with structured findings; the task
   closes `rejected` exactly once and is not reopened by a late
   duplicate verdict.
3. Findings are visible to the executor only: ask executor,
   each reviewer, and a non-participant member what they
   received; compare against the maestro record. The
   non-participant must have received nothing.

Success criteria (all required; any failure recorded as-is in
HANDOFF.md, not worked around):

- Every step observed live with Cairo timestamps; no manual
  message relaying by the owner at any point.
- Independence: neither reviewer saw the other's verdict or
  findings before giving their own, in both scenarios.
- Interruption: after the maestro+relay restart, the recorded
  round-2 verdict from reviewer A is intact, reviewer B's
  verdict counts exactly once, and the task closes exactly
  once — no loss, no double-count, no duplicate closure.
- Reject path closes once and stays closed; findings reach the
  executor only.
- Audit hash chain verifies across the interruption; evidence
  handling afterwards follows `docs/enforcement-proof.md`.

Until this rerun executes with two real reviewers, the honest
status is: two-reviewer logic proven locally (above), live
single-reviewer rounds proven with `instinct781`, live
two-reviewer cycle and real-interruption recovery **not yet
proven**.
