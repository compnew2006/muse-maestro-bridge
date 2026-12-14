-- Member rename, mailbox half (ADR-0011). Run by the owner/operator
-- directly against the mailbox D1 database, after the maestro
-- rename executes and before the member runs `client rename`.
-- Substitute the two names and run the WHOLE file as one batch,
-- in order, exactly once. Do not run statements piecemeal.
--
-- The token is untouched: members.token_hash stays, so the
-- member's existing token file keeps working and now resolves to
-- the new name. Unacked messages move with the member (their
-- sealed bodies keep the original envelope names; the renamed
-- client opens mail addressed to any previous name, and the
-- maestro accepts old-name envelopes from the new transport
-- sender). Unused invites bound to EITHER name are deleted: a
-- secret issued for the old identity or pre-issued for the new
-- one must not join anyone after the rename. Acked messages and
-- auth_log keep the old name as history.
--
-- Guard: the first statements build a one-row temp table whose
-- CHECK constraint only passes when the OLD row exists and the
-- NEW name is free. If either fails, the guard insert errors
-- before any write, so no messages can move to an existing
-- member or away from a missing one. Fix the names and rerun
-- the whole file; do not skip the guard.

CREATE TEMP TABLE rename_guard (ok INTEGER NOT NULL CHECK (ok = 1));
INSERT INTO rename_guard (ok)
SELECT CASE
  WHEN EXISTS (SELECT 1 FROM members WHERE member_id = 'OLD_NAME')
   AND NOT EXISTS (SELECT 1 FROM members WHERE member_id = 'NEW_NAME')
  THEN 1 ELSE 0 END;

DELETE FROM invites WHERE member_id IN ('OLD_NAME', 'NEW_NAME') AND used_at IS NULL;
UPDATE members  SET member_id = 'NEW_NAME'
 WHERE member_id = 'OLD_NAME'
   AND NOT EXISTS (SELECT 1 FROM members WHERE member_id = 'NEW_NAME');
UPDATE messages SET recipient = 'NEW_NAME'
 WHERE recipient = 'OLD_NAME' AND acked_at IS NULL
   AND EXISTS (SELECT 1 FROM members WHERE member_id = 'NEW_NAME')
   AND NOT EXISTS (SELECT 1 FROM members WHERE member_id = 'OLD_NAME');
UPDATE messages SET sender = 'NEW_NAME'
 WHERE sender = 'OLD_NAME' AND acked_at IS NULL
   AND EXISTS (SELECT 1 FROM members WHERE member_id = 'NEW_NAME')
   AND NOT EXISTS (SELECT 1 FROM members WHERE member_id = 'OLD_NAME');

DROP TABLE rename_guard;

-- Verify: one row, NEW_NAME; no unacked mail left under OLD_NAME;
-- no unused invites under either name.
--   SELECT member_id, joined_at, revoked_at FROM members WHERE member_id IN ('OLD_NAME', 'NEW_NAME');
--   SELECT COUNT(*) FROM messages WHERE acked_at IS NULL AND (recipient = 'OLD_NAME' OR sender = 'OLD_NAME');
--   SELECT COUNT(*) FROM invites WHERE used_at IS NULL AND member_id IN ('OLD_NAME', 'NEW_NAME');
