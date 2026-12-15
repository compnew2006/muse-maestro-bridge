# Live enforcement proof (participant expiry, signed deletion, relay copies)

Purpose: prove with non-sensitive data, on the live self-hosted
relay (`https://wakilmesh.alarkanlibrary.com`, Contabo) and with
real members on `wakilmesh/1.19.0`, that ADR-0013 enforcement
actually runs — not only that it is documented and unit-tested.
Requested by the second-account Instinct evaluation; owner order
2026-12-15 03:36 Cairo. No invite goes to the evaluating
account, and nothing here claims official Instinct support: the
connection path in `docs/instinct-connection.md` is this
project's documented path, proven on the joined account only.

## Scenario

1. Executor is assigned a normal non-sensitive task: create
   `enforcement-proof.txt` (one throwaway line), upload it as
   an artifact under the task, submit the result with
   `execution_receipt` + `file_checksum` evidence. First
   assigned to `member-b` (`enforcement-proof-20261215`,
   03:38 Cairo); its client was not acking new relay mail
   (6 unacked, task unaccepted at 03:45 Cairo), so that task
   was cancelled with the reason recorded and the proof was
   reassigned to `instinct781`
   (`enforcement-proof-instinct781-20261215`, confirmed
   reviewer, skill `wakilmesh/1.19.0`, present on the relay;
   presence evidence 2026-12-15 03:46 Cairo: announce
   01:44:14Z, heartbeat current, and `member-b` announce
   01:20:25Z on `wakilmesh/1.19.0` — both members switched to
   the Contabo relay after the HANDOFF base entry of ~01:18Z,
   and HANDOFF is updated in this same change).
2. The task closes (accept, or recorded cancellation after the
   artifact lands if no qualified reviewer is seated — the
   executor is the only reviewer) and the retention clock
   starts (`closed_at` stamped). Closure path is recorded
   honestly below; this proof is about evidence enforcement,
   not about review quorum.
3. Participant-access expiry: the owner policy is temporarily
   set to `participant_access=0d` (trial value, audited, bounds
   0–90d; retention/warning unchanged), the executor is asked by
   maestro notice to `client file-request` the artifact, and the
   maestro must answer with a clear note with
   `participant_access_expired`, queue no bytes, and audit the
   decline. The policy is then restored to the ADR-0013 default
   `participant_access=30d` (audited).
4. Signed deletion: owner-approved `evidence-purge` of the
   closed throwaway task. The purge must record signed
   `evidence.delete` orders for every participant; each member
   client executes against its own store and returns a signed
   `evidence.deleted` acknowledgement with counts
   (`scope: client_store`). Tracked with
   `maestro evidence-orders`.
5. Relay copies: acked relay message bodies are deleted 7 days
   after ack (`ACKED_MESSAGE_RETENTION_DAYS`, clamped 1–90);
   unacked mail is never age-deleted.

## Results

(Filled in as each phase is observed live, with Cairo times.
Any phase not observed is stated as not proven, not assumed.)

- Artifact under task, observed live: `instinct781` uploaded
  `enforcement-proof-2` v1 complete under
  `enforcement-proof2-instinct781-20261215` (53 bytes, sha256
  `49137add8b368d38ab90c78d557e64cbc56fe3b8a93879fb3c789039eb219d0b`,
  chunk received 2026-12-15T02:26:17Z, result
  `c-4d7f40beca8551b5f179b0bc1567d67e`); task closed accepted
  by owner-exception close 04:28 Cairo (executor is the only
  reviewer, 0 eligible). An earlier upload
  (`enforcement-proof` v1–v6, same bytes) omitted `--task`, so
  its versions carry no task binding and cannot prove expiry;
  several allocation-notice retries allocated conflict
  versions before one chunk completed (v4) — recorded as-is.
- Participant-access expiry decline: **pending, not yet
  observed**. Trial policy `participant_access=0d` was set
  (audited) 04:28 Cairo and the member was asked to
  `file-request` the artifact; no request or decline was
  observed by 04:38 Cairo, and the policy was restored to
  `participant_access=30d` (audited). The member stated in its
  result that phase 3 needs the owner's own instruction in
  his chat with it, not maestro-authored mesh content alone.
- Signed deletion order + acknowledgement: **pending, not yet
  observed**, for the same reason. No purge was run.
- Relay copy state checked read-only on Contabo
  2026-12-15 03:38 Cairo: relay service `active`; 2,990
  messages, all acked, oldest ack 2026-12-12T18:29Z, zero acked
  rows older than 7 days, zero unacked. So the 7-day acked
  deletion has not come due yet on the live relay — the first
  rows become due 2026-12-19/20. Live deletion of relay copies
  is therefore **not yet observed**; it is covered by the relay
  unit tests and must be re-checked after 2026-12-20 (count of
  acked rows older than 7 days must stay zero while newer rows
  remain). Unacked-never-age-deleted is likewise code+test
  covered only until an unacked row ages past 7 days.

## What remains outside deletion (agreement, not enforcement)

Per ADR-0013, stated plainly for any future evidence sharing:

- Copies already delivered before expiry/purge, and anything in
  a member agent's memory, chat history, notes, or files copied
  outside its client store — skill obligation only; the signed
  ack covers `client_store` only and claims nothing more.
- Screenshots, exports, backups, snapshots, and copies made
  before the deletion order arrived.
- A member who does not accept, runs modified software, or falsely
  acknowledges: their order stays visibly unacked/blocked, which
  is the honest signal; their copies are outside technical
  reach.
- Forensic recovery from storage media despite
  `secure_delete=ON` and WAL truncation.
- Relay metadata and ciphertext in backups of the relay host;
  the relay never holds plaintext, but its backups are the
  operator's responsibility.
- Hashes, metadata, decisions, traces, task/result/review
  records, and the audit chain remain after purge by design:
  they are the accountability record, not content.
