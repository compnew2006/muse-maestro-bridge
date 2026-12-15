# ADR-0017 — Release updates: the maestro sends them, the owner hears only about silence

Date: 2026-12-15. Owner order: with every new release, the maestro
itself tells the team to update. The owner is not the relay for
version news, and a member sitting on an old skill because nobody
sent the update task is a maestro failure, not a member failure.

## Decision

The rollout order for every release is fixed:

1. **Maestro first.** The maestro deploys its own new binary and
   verifies it is serving before any member is asked to move.
   `maestro update-broadcast` enforces this mechanically: it
   refuses any version other than the running maestro's own skill
   version, so a broadcast for a release the maestro is not yet
   running cannot go out.
2. **Then the team, over the bridge.** The maestro runs
   `maestro update-broadcast --source <official source>
   --manifest-url <published manifest asset URL>
   --update-key <update key file>
   --update-fingerprint <from maestro update-public>
   [--relay-url <team relay>] [--respond-within 2h]`. The command
   fetches the published manifest and verifies its signature,
   version, fingerprint, expiry beyond the accept window, and
   exact artifact set before any task goes out; a release
   published without its signed manifest cannot be broadcast. Every
   **present** member still announcing an older skill receives one
   update task carrying the official source, the published
   signed-manifest address, the update-key
   fingerprint to verify the signed manifest against, and the
   team's relay address (unchanged). Members already current are
   reported `already_current`; members not present are reported
   `skipped_not_present` — no task sits unseen in an absent
   member's queue, and the maestro re-runs the same command when
   they return. Task ids are deterministic per member and version
   (`wakilmesh-update-<member>-<x>-<y>-<z>`), so re-running is a
   safe retry with the original deadline, never a second copy.
3. **Follow the announcement.** `maestro update-status` shows, per
   member, the announced skill, presence, task state, and
   deadline. Done is judged by the member announcing the new
   skill version — that announcement is the proof the new skill
   is live at that account — not by review acceptance of the
   update task's result.
4. **Escalate only on silence.** A present member has a clear
   deadline to accept the update task (default **2 hours** from
   the broadcast, settable between 15 minutes and 7 days). Past
   that deadline with no acceptance and the old skill still
   announced, the serve loop's alert check raises one
   `release_update_overdue` alert — that alert is the single
   point where the owner is brought in, and the next step is a
   nudge in the member's own chat. Accepting and working counts
   as responding; silence after acceptance is the stuck-task
   rules' business. Announcing the new version clears the alert.

## Bounds of the standing approval

The routine update inside these bounds — official source, signed
manifest verified against the pinned update key, no new
permission, role, or secret — is covered by the owner's standing
order of 2026-12-15, so the update task is normal sensitivity and
does not wait at the owner gate. The brief tells the member to
stop and note to the maestro instead of installing if the source
differs, the fingerprint does not match their pin, the manifest
is unsigned or expired, or the update asks for anything new.
Those cases, rollbacks, and key changes are outside the standing
approval and return to the owner. No secret travels in the task:
the source, fingerprint, and relay address are public material.
The validators refuse source/relay values carrying credentials in
the userinfo, a query, or a fragment; a secret embedded in the URL
path itself is not detectable that way, so the operator must keep
path-embedded secrets out of the values they broadcast — the brief
repeats them to every recipient. The signed manifest is published
at the official source before broadcasting, so members can fetch
it for `client update-verify`; announcing it to the owner alone
does not put it in members' hands.

## Limits, stated plainly

- The broadcast reaches present members only, by design; a member
  away for a week updates when they return and the maestro
  re-runs the command. Nothing auto-sends on their return — the
  maestro's follow-up (`update-status` in its routine checks) is
  what catches them, and `skipped_not_present` keeps them visible
  in every broadcast report until then.
- The deadline judges acceptance, not completion: a member who
  accepts and then stalls is handled by the stuck-task rules and
  review, not by this alert. Until the deadline the task stays
  acceptable — the generic 15-minute accept timeout does not move
  an update task to stuck inside its promised window; past the
  deadline it goes stuck as usual, and a rebroadcast resumes and
  re-offers the brief rather than reporting `already_sent` for a
  brief that may never have arrived.
- Each release bumps the skill version, even a wording-only one,
  so the announcement can prove the rollout member by member.
