-- THROWAWAY GATE PROTOTYPE schema — muse-bridge-mailbox (D1).
-- D1 chosen over KV: the queue needs atomic invite consumption,
-- idempotent insert by message id, and ordered unacked scans;
-- KV's eventual consistency cannot give those guarantees.
CREATE TABLE IF NOT EXISTS invites (
  invite_hash TEXT PRIMARY KEY,
  member_id   TEXT NOT NULL,
  expires_at  TEXT NOT NULL,
  used_at     TEXT
);
CREATE TABLE IF NOT EXISTS members (
  member_id  TEXT PRIMARY KEY,
  token_hash TEXT NOT NULL,
  joined_at  TEXT NOT NULL,
  revoked_at TEXT
);
-- Auth resolves every request by token hash; without this index
-- each poll scanned the whole members table.
CREATE INDEX IF NOT EXISTS idx_members_token
  ON members (token_hash);
CREATE TABLE IF NOT EXISTS messages (
  id           TEXT PRIMARY KEY,
  sender       TEXT NOT NULL,
  recipient    TEXT NOT NULL,
  body         TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  delivered_at TEXT,
  acked_at     TEXT
);
CREATE INDEX IF NOT EXISTS idx_messages_inbox
  ON messages (recipient, acked_at, created_at);
-- Send rate limit counts one sender's last minute on every send.
CREATE INDEX IF NOT EXISTS idx_messages_sender_created
  ON messages (sender, created_at);
-- Relay retention cleanup (ADR-0013): acked copies expire.
CREATE INDEX IF NOT EXISTS idx_messages_acked
  ON messages (acked_at);
CREATE TABLE IF NOT EXISTS auth_log (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  ts             TEXT NOT NULL,
  path           TEXT NOT NULL,
  claimed_member TEXT,
  reason         TEXT NOT NULL
);
-- Every authenticated request counts recent failures for its IP
-- marker before doing anything else; auth_log only grows, so an
-- unindexed count made each poll scan the whole log (2026-12-14:
-- the scans burned the account's D1 daily row-read quota and
-- took every app on the account down with it).
CREATE INDEX IF NOT EXISTS idx_auth_log_claimed_ts
  ON auth_log (claimed_member, ts);
-- Retention cleanup deletes auth_log by age alone (ADR-0013).
CREATE INDEX IF NOT EXISTS idx_auth_log_ts
  ON auth_log (ts);
