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

## Live rerun (ready, waiting on people)

Prerequisites: the joined Instinct member resumed and renamed to
`instinct781`, plus a second real reviewer member confirmed at
the maestro. No invite goes to the evaluating account until it
asks for one.

Scenario, non-sensitive data only (e.g. review a README wording
change):

1. Maestro assigns the task as sensitive with a contract and
   required evidence; executor submits.
2. Confirm both reviewers received requests and neither saw the
   other's verdict before giving their own (ask each, record
   answers with timestamps).
3. Force one repair verdict; executor repairs and resubmits.
4. Mid-round-2, stop the maestro service for at least one wake
   cycle of each reviewer, then restart it. Record: no result
   lost, no duplicate review request, no double-counted verdict.
5. Both accept; task closes accepted exactly once; owner summary
   arrives; `maestro audit-verify` passes.
6. Repeat the reject path on a throwaway task: both reject, task
   closes rejected, findings visible to the executor only
   (verify by asking each party what it received and comparing
   against the maestro record).

Success criteria: every step above observed with timestamps, no
manual message relaying by the owner, and the audit chain intact.
Any failure is recorded as-is in HANDOFF.md, not worked around.
