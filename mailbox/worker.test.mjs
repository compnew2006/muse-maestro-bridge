// node --test mailbox/worker.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import worker, { LIMITS } from "./worker.js";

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
