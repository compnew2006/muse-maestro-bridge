// node --test mailbox/worker.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import worker, { LIMITS, cleanup, retentionDays } from "./worker.js";

// Minimal in-memory D1 fake matching the Worker's SQL shapes.
class FakeDB {
  constructor() {
    this.invites = new Map(); // hash -> {member_id, expires_at, used_at}
    this.members = new Map(); // member_id -> {token_hash, revoked_at}
    this.messages = new Map();
    this.authLog = [];
  }
  prepare(sql) {
    const db = this;
    return {
      args: [],
      bind(...args) {
        // Real D1 rejects statements with more than 100 bound parameters.
        if (args.length > 100) throw new Error("too many SQL variables");
        this.args = args; return this;
      },
      async first() {
        if (sql.includes("FROM auth_log")) {
          const [claimed, since] = this.args;
          return { n: db.authLog.filter((r) => r.claimed_member === claimed && r.ts > since).length };
        }
        if (sql.includes("FROM members")) {
          for (const [id, m] of db.members) {
            if (m.token_hash === this.args[0] && !m.revoked_at) return { member_id: id };
          }
          return null;
        }
        if (sql.includes("COUNT(*) AS n FROM messages")) {
          const [sender, since] = this.args;
          return { n: [...db.messages.values()].filter((m) => m.sender === sender && m.created_at > since).length };
        }
        if (sql.includes("FROM messages WHERE id")) return db.messages.get(this.args[0]) ?? null;
        throw new Error("fake first: " + sql);
      },
      async all() {
        const [recipient] = this.args;
        const results = [...db.messages.values()]
          .filter((m) => m.recipient === recipient && !m.acked_at)
          .sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id))
          .slice(0, 100) // LIMIT 100
          .map(({ id, sender, body, created_at }) => ({ id, sender, body, created_at }));
        return { results };
      },
      async run() {
        if (sql.startsWith("INSERT INTO auth_log")) {
          const [ts, path, claimed_member, reason] = this.args;
          db.authLog.push({ ts, path, claimed_member, reason });
          return { meta: { changes: 1 } };
        }
        if (sql.includes("UPDATE invites")) {
          const [ts, hash, member] = this.args;
          const inv = db.invites.get(hash);
          if (inv && inv.member_id === member && !inv.used_at && inv.expires_at > ts) {
            inv.used_at = ts;
            return { meta: { changes: 1 } };
          }
          return { meta: { changes: 0 } };
        }
        if (sql.includes("INSERT INTO members")) {
          const [member_id, token_hash] = this.args;
          db.members.set(member_id, { token_hash, revoked_at: null });
          return { meta: { changes: 1 } };
        }
        if (sql.includes("INSERT OR IGNORE INTO messages")) {
          const [id, sender, recipient, body, created_at] = this.args;
          if (db.messages.has(id)) return { meta: { changes: 0 } };
          db.messages.set(id, { id, sender, recipient, body, created_at, acked_at: null });
          return { meta: { changes: 1 } };
        }
        if (sql.includes("UPDATE messages SET acked_at")) {
          const [ts, id, recipient] = this.args;
          const m = db.messages.get(id);
          if (m && m.recipient === recipient) { m.acked_at = m.acked_at ?? ts; return { meta: { changes: 1 } }; }
          return { meta: { changes: 0 } };
        }
        if (sql.includes("UPDATE messages SET delivered_at")) return { meta: { changes: 1 } };
        if (sql.startsWith("DELETE FROM messages")) {
          const [cutoff] = this.args;
          let changes = 0;
          for (const [id, m] of db.messages) {
            if (m.acked_at && m.acked_at < cutoff) { db.messages.delete(id); changes++; }
          }
          return { meta: { changes } };
        }
        if (sql.startsWith("DELETE FROM auth_log")) {
          const [cutoff] = this.args;
          const before = db.authLog.length;
          db.authLog = db.authLog.filter((r) => r.ts >= cutoff);
          return { meta: { changes: before - db.authLog.length } };
        }
        if (sql.startsWith("DELETE FROM invites")) {
          const [cutoff] = this.args;
          let changes = 0;
          for (const [hash, inv] of db.invites) {
            if ((inv.used_at && inv.used_at < cutoff) ||
                (!inv.used_at && inv.expires_at < cutoff)) {
              db.invites.delete(hash); changes++;
            }
          }
          return { meta: { changes } };
        }
        throw new Error("fake run: " + sql);
      },
    };
  }
}

async function sha256hex(text) {
  const d = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return [...new Uint8Array(d)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function req(path, { method = "POST", body, token, ip } = {}) {
  const headers = { "content-type": "application/json" };
  if (token) headers.authorization = `Bearer ${token}`;
  if (ip) headers["cf-connecting-ip"] = ip;
  return new Request(`https://mailbox.example${path}`, {
    method, headers, body: body === undefined ? undefined : JSON.stringify(body),
  });
}

// Review repair P2-6 (PR #44): opportunistic retention cleanup
// runs only after authentication — an unauthenticated request
// must not trigger deletion work. (First test in the file: the
// hourly cleanup throttle is module state.)
test("unauthenticated request does not trigger cleanup", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  db.members.set("worker-a", { token_hash: await sha256hex("tok-a"), revoked_at: null });
  const old = new Date(Date.now() - 30 * 86400e3).toISOString();
  db.messages.set("old-acked", {
    id: "old-acked", sender: "maestro", recipient: "worker-a",
    body: "x", created_at: old, acked_at: old,
  });
  const unauth = await worker.fetch(req("/inbox", { method: "GET", token: "bad" }), env);
  assert.equal(unauth.status, 401);
  assert.ok(db.messages.has("old-acked"), "unauthenticated request triggered cleanup");
  const auth = await worker.fetch(req("/inbox", { method: "GET", token: "tok-a" }), env);
  assert.equal(auth.status, 200);
  assert.ok(!db.messages.has("old-acked"), "authenticated traffic did not run cleanup");
});

test("join rate limit pauses guesses without burning the invite", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  db.invites.set(await sha256hex("real-invite"), {
    member_id: "worker-a", expires_at: new Date(Date.now() + 3600e3).toISOString(), used_at: null,
  });
  for (let i = 0; i < LIMITS.joinFailuresPerMember; i++) {
    const res = await worker.fetch(req("/join", { body: { member: "worker-a", invite: "guess-" + i } }), env);
    assert.equal(res.status, 401);
  }
  const limited = await worker.fetch(req("/join", { body: { member: "worker-a", invite: "real-invite" } }), env);
  assert.equal(limited.status, 429);
  // Invite not consumed by the rate-limited attempt.
  const inv = [...db.invites.values()][0];
  assert.equal(inv.used_at, null);
  // Another member is unaffected.
  db.invites.set(await sha256hex("other-invite"), {
    member_id: "worker-b", expires_at: new Date(Date.now() + 3600e3).toISOString(), used_at: null,
  });
  const ok = await worker.fetch(req("/join", { body: { member: "worker-b", invite: "other-invite" } }), env);
  assert.equal(ok.status, 200);
});

test("auth failures rate-limit by hashed IP and claimed is sanitized", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  for (let i = 0; i < LIMITS.authFailuresPerIP; i++) {
    const res = await worker.fetch(req("/inbox", { method: "GET", token: "bad", ip: "203.0.113.7" }), env);
    assert.equal(res.status, 401);
  }
  const limited = await worker.fetch(req("/inbox", { method: "GET", token: "bad", ip: "203.0.113.7" }), env);
  assert.equal(limited.status, 429);
  const otherIP = await worker.fetch(req("/inbox", { method: "GET", token: "bad", ip: "203.0.113.8" }), env);
  assert.equal(otherIP.status, 401);
  for (const row of db.authLog) {
    assert.ok(row.claimed_member === null || row.claimed_member.startsWith("ip:"));
    assert.ok(!String(row.claimed_member).includes("203.0.113"));
  }
  // Attacker-controlled claimed member text is not stored raw.
  await worker.fetch(req("/join", { body: { member: "x".repeat(500) + "<script>", invite: "y" } }), env);
  assert.ok(db.authLog.every((r) => !String(r.claimed_member).includes("<script>")));
});

test("send rate limit per sender", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  db.members.set("worker-a", { token_hash: await sha256hex("tok-a"), revoked_at: null });
  const nowISO = new Date().toISOString();
  for (let i = 0; i < LIMITS.sendsPerSenderPerMinute; i++) {
    db.messages.set("m" + i, { id: "m" + i, sender: "worker-a", recipient: "maestro", body: "x", created_at: nowISO, acked_at: null });
  }
  const res = await worker.fetch(
    req("/send", { token: "tok-a", body: { id: "m-new", to: "maestro", body: "hello" } }), env);
  assert.equal(res.status, 429);
});

test("inbox with a full 100-message page stays within D1 parameter limit", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  db.members.set("maestro", { token_hash: await sha256hex("tok-m"), revoked_at: null });
  const base = Date.now();
  for (let i = 0; i < 150; i++) {
    db.messages.set("m" + i, {
      id: "m" + i, sender: "worker-a", recipient: "maestro", body: "x",
      created_at: new Date(base + i * 1000).toISOString(), acked_at: null,
    });
  }
  const res = await worker.fetch(req("/inbox", { method: "GET", token: "tok-m" }), env);
  assert.equal(res.status, 200);
  const data = await res.json();
  assert.equal(data.messages.length, 100);
  assert.equal(data.messages[0].id, "m0");
});

test("member rename in D1 keeps the same token working under the new name", async () => {
  // ADR-0011: renaming is a D1 data move (members.member_id and
  // unacked messages), never a Worker change and never a new
  // token: auth resolves the token hash to whatever member_id
  // the row now carries. See rename-member.sql.
  const db = new FakeDB();
  const env = { DB: db };
  db.members.set("worker-a", { token_hash: await sha256hex("tok-a"), revoked_at: null });
  db.messages.set("m1", {
    id: "m1", sender: "maestro", recipient: "worker-a", body: "sealed",
    created_at: new Date().toISOString(), acked_at: null,
  });
  // The rename-member.sql move, in fake form.
  db.members.set("worker-b", db.members.get("worker-a"));
  db.members.delete("worker-a");
  for (const m of db.messages.values()) {
    if (m.recipient === "worker-a" && !m.acked_at) m.recipient = "worker-b";
    if (m.sender === "worker-a" && !m.acked_at) m.sender = "worker-b";
  }
  const inbox = await worker.fetch(req("/inbox", { method: "GET", token: "tok-a" }), env);
  assert.equal(inbox.status, 200);
  const data = await inbox.json();
  assert.equal(data.member, "worker-b");
  assert.equal(data.messages.length, 1);
  const sent = await worker.fetch(
    req("/send", { token: "tok-a", body: { id: "m2", to: "maestro", body: "hello" } }), env);
  assert.equal(sent.status, 200);
  assert.equal(db.messages.get("m2").sender, "worker-b");
});

// ADR-0011 repair: execute the real rename-member.sql (not a
// simulation) against node:sqlite with the real schema. D1 is
// SQLite, so the guard constraint, statement order, and row
// effects proven here are the ones the operator batch runs;
// only D1's batch transport itself is not exercised.
import { DatabaseSync } from "node:sqlite";
import { readFileSync } from "node:fs";

function renameDB() {
  const db = new DatabaseSync(":memory:");
  db.exec(readFileSync(new URL("./schema.sql", import.meta.url), "utf8"));
  return db;
}
function runRenameSQL(db, oldName, newName) {
  const sql = readFileSync(new URL("./rename-member.sql", import.meta.url), "utf8")
    .replaceAll("OLD_NAME", oldName)
    .replaceAll("NEW_NAME", newName);
  db.exec(sql);
}
function seedRename(db) {
  db.exec(`
    INSERT INTO members VALUES ('worker-a', 'hash-a', '2026-12-14T00:00:00Z', NULL);
    INSERT INTO invites VALUES ('inv-old', 'worker-a', '2026-12-15T00:00:00Z', NULL);
    INSERT INTO invites VALUES ('inv-new', 'worker-b', '2026-12-15T00:00:00Z', NULL);
    INSERT INTO invites VALUES ('inv-used', 'worker-a', '2026-12-15T00:00:00Z', '2026-12-14T01:00:00Z');
    INSERT INTO messages VALUES ('m1', 'maestro', 'worker-a', 'sealed', '2026-12-14T00:00:00Z', NULL, NULL);
    INSERT INTO messages VALUES ('m2', 'worker-a', 'maestro', 'sealed', '2026-12-14T00:00:00Z', NULL, NULL);
    INSERT INTO messages VALUES ('m3', 'maestro', 'worker-a', 'sealed', '2026-12-14T00:00:00Z', NULL, '2026-12-14T02:00:00Z');
  `);
}

test("rename-member.sql moves member, unacked mail, deletes both invites", () => {
  const db = renameDB();
  seedRename(db);
  runRenameSQL(db, "worker-a", "worker-b");
  const member = db.prepare("SELECT member_id, token_hash FROM members").all();
  assert.deepEqual(member.map((r) => [r.member_id, r.token_hash]), [["worker-b", "hash-a"]]);
  const msgs = db.prepare("SELECT id, sender, recipient FROM messages ORDER BY id").all();
  assert.deepEqual(msgs.map((r) => [r.id, r.sender, r.recipient]), [
    ["m1", "maestro", "worker-b"],
    ["m2", "worker-b", "maestro"],
    ["m3", "maestro", "worker-a"], // acked history keeps the old name
  ]);
  const invites = db.prepare("SELECT invite_hash FROM invites ORDER BY invite_hash").all();
  assert.deepEqual(invites.map((r) => r.invite_hash), ["inv-used"]);
});

test("rename-member.sql guard refuses when the new name already exists", () => {
  const db = renameDB();
  seedRename(db);
  db.exec("INSERT INTO members VALUES ('worker-b', 'hash-b', '2026-12-14T00:00:00Z', NULL)");
  assert.throws(() => runRenameSQL(db, "worker-a", "worker-b"), /CHECK|constraint/i);
  // Nothing moved and no invite was deleted: guard runs first.
  const members = db.prepare("SELECT member_id FROM members ORDER BY member_id").all();
  assert.deepEqual(members.map((r) => r.member_id), ["worker-a", "worker-b"]);
  assert.equal(db.prepare("SELECT COUNT(*) AS n FROM invites").get().n, 3);
  assert.equal(
    db.prepare("SELECT COUNT(*) AS n FROM messages WHERE recipient = 'worker-b' OR sender = 'worker-b'").get().n, 0);
});

test("rename-member.sql guard refuses when the old row is missing", () => {
  const db = renameDB();
  seedRename(db);
  assert.throws(() => runRenameSQL(db, "ghost", "worker-b"), /CHECK|constraint/i);
  const members = db.prepare("SELECT member_id FROM members").all();
  assert.deepEqual(members.map((r) => r.member_id), ["worker-a"]);
  assert.equal(db.prepare("SELECT COUNT(*) AS n FROM invites").get().n, 3);
});

// 2026-12-14 quota incident: the per-request rate-limit and auth
// lookups ran as full table scans (no indexes, datetime() around
// the timestamp column) and burned the Cloudflare account's D1
// daily row-read quota, taking every app on the account down.
// Pin the indexes and the query plans so the scans cannot return.
test("hot auth/rate-limit queries use indexes, not table scans", () => {
  const db = renameDB();
  const indexes = db
    .prepare("SELECT name FROM sqlite_master WHERE type = 'index'")
    .all()
    .map((r) => r.name);
  for (const name of ["idx_auth_log_claimed_ts", "idx_members_token", "idx_messages_sender_created"]) {
    assert.ok(indexes.includes(name), `missing index ${name}`);
  }
  const plan = (sql, ...args) =>
    db.prepare("EXPLAIN QUERY PLAN " + sql).all(...args).map((r) => r.detail).join(" | ");
  assert.match(
    plan("SELECT COUNT(*) AS n FROM auth_log WHERE claimed_member = ? AND ts > ?", "ip:x", "2026-12-14T00:00:00.000Z"),
    /USING (COVERING )?INDEX idx_auth_log_claimed_ts/);
  assert.match(
    plan("SELECT member_id FROM members WHERE token_hash = ? AND revoked_at IS NULL", "hash"),
    /USING (COVERING )?INDEX idx_members_token/);
  assert.match(
    plan("SELECT COUNT(*) AS n FROM messages WHERE sender = ? AND created_at > ?", "worker-a", "2026-12-14T00:00:00.000Z"),
    /USING (COVERING )?INDEX idx_messages_sender_created/);
});

test("relay retention deletes acked copies after 7 days, never unacked", async () => {
  const db = new FakeDB();
  const env = { DB: db };
  const base = new Date("2026-12-14T00:00:00Z");
  const daysAgo = (n) => new Date(base.getTime() - n * 86400e3).toISOString();
  db.messages.set("old-acked", { id: "old-acked", sender: "maestro", recipient: "worker-a", body: "x", created_at: daysAgo(30), acked_at: daysAgo(8) });
  db.messages.set("recent-acked", { id: "recent-acked", sender: "maestro", recipient: "worker-a", body: "x", created_at: daysAgo(30), acked_at: daysAgo(6) });
  db.messages.set("old-unacked", { id: "old-unacked", sender: "maestro", recipient: "worker-a", body: "x", created_at: daysAgo(365), acked_at: null });
  db.authLog.push({ ts: daysAgo(91), path: "/join", claimed_member: "worker-a", reason: "x" });
  db.authLog.push({ ts: daysAgo(1), path: "/join", claimed_member: "worker-a", reason: "x" });
  db.invites.set("used-old", { member_id: "worker-a", expires_at: daysAgo(100), used_at: daysAgo(95) });
  db.invites.set("expired-old", { member_id: "worker-b", expires_at: daysAgo(95), used_at: null });
  db.invites.set("live", { member_id: "worker-c", expires_at: daysAgo(-1), used_at: null });
  const result = await cleanup(env, base);
  assert.equal(result.ackedMessagesDeleted, 1);
  assert.equal(result.authLogDeleted, 1);
  assert.equal(result.deadInvitesDeleted, 2);
  assert.equal(result.ackedMessageDays, 7);
  assert.deepEqual([...db.messages.keys()].sort(), ["old-unacked", "recent-acked"]);
  assert.deepEqual([...db.invites.keys()], ["live"]);
  assert.equal(db.authLog.length, 1);
});

test("relay retention days clamp to bounds and scheduled() cleans up", async () => {
  assert.equal(retentionDays({}, "X", 7, 1, 90), 7);
  assert.equal(retentionDays({ X: "0" }, "X", 7, 1, 90), 1);
  assert.equal(retentionDays({ X: "9999" }, "X", 7, 1, 90), 90);
  assert.equal(retentionDays({ X: "junk" }, "X", 7, 1, 90), 7);
  const db = new FakeDB();
  const old = new Date(Date.now() - 30 * 86400e3).toISOString();
  db.messages.set("m1", { id: "m1", sender: "maestro", recipient: "worker-a", body: "x", created_at: old, acked_at: old });
  let waited = null;
  await worker.scheduled({}, { DB: db }, { waitUntil: (p) => { waited = p; } });
  await waited;
  assert.equal(db.messages.size, 0);
});
