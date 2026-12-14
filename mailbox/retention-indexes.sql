-- ADR-0013 relay retention indexes for an EXISTING D1 database
-- (fresh databases get them from schema.sql). Run once with the
-- Worker deploy; indexes only, no data change. The Worker also
-- needs a cron trigger for scheduled() cleanup (see README.md);
-- hourly opportunistic cleanup covers a missing trigger.
CREATE INDEX IF NOT EXISTS idx_messages_acked
  ON messages (acked_at);
CREATE INDEX IF NOT EXISTS idx_auth_log_ts
  ON auth_log (ts);
