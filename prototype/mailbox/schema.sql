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
CREATE TABLE IF NOT EXISTS auth_log (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  ts             TEXT NOT NULL,
  path           TEXT NOT NULL,
  claimed_member TEXT,
  reason         TEXT NOT NULL
);
