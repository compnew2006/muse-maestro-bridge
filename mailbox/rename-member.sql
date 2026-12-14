-- Member rename, mailbox half (ADR-0011). Run by the owner/operator
-- directly against the mailbox D1 database, after the maestro
-- rename executes and before the member runs `client rename`.
-- Substitute the two names; run the whole file as one batch.
--
-- The token is untouched: members.token_hash stays, so the
-- member's existing token file keeps working and now resolves to
-- the new name. Unacked messages move with the member (their
-- sealed bodies keep the original envelope names; the renamed
-- client opens mail addressed to its previous name, and the
-- maestro accepts old-name envelopes from the new transport
-- sender). Unused invites bound to the old name are deleted: a
-- secret issued for the old identity must not join anyone.
-- Acked messages and auth_log keep the old name as history.
--
-- Guard first: the old row must exist and the new name must be
-- free. If either check fails, stop and fix the names — do not
-- run the updates.
--
--   SELECT member_id FROM members WHERE member_id IN ('OLD_NAME', 'NEW_NAME');
--   -- expect exactly one row: OLD_NAME

UPDATE members  SET member_id = 'NEW_NAME' WHERE member_id = 'OLD_NAME';
UPDATE messages SET recipient = 'NEW_NAME' WHERE recipient = 'OLD_NAME' AND acked_at IS NULL;
UPDATE messages SET sender    = 'NEW_NAME' WHERE sender    = 'OLD_NAME' AND acked_at IS NULL;
DELETE FROM invites WHERE member_id = 'OLD_NAME' AND used_at IS NULL;

-- Verify: one row, NEW_NAME; no unacked mail left under OLD_NAME.
--   SELECT member_id, joined_at, revoked_at FROM members WHERE member_id IN ('OLD_NAME', 'NEW_NAME');
--   SELECT COUNT(*) FROM messages WHERE acked_at IS NULL AND (recipient = 'OLD_NAME' OR sender = 'OLD_NAME');
