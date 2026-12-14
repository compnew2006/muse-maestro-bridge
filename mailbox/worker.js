// WakilMesh bridge mailbox Worker (production, Task 13 hardening).
// Owner-owned Cloudflare Worker mailbox: members join with a
// one-time invite, send idempotent messages, pull unacked
// messages, and ack them. Invites are seeded directly into D1
// (hash only) by the maestro side; there is deliberately no admin
// endpoint and no admin secret in the Worker. Tokens are stored
// only as SHA-256 hashes. Identity/signing/trust live in the Go
// bridge; this relay sees sealed envelopes and metadata only.
//
// Task 13 rate limits (ADR-0006 §4), enforced from D1 state so
// they survive isolate restarts:
//   - join: >=10 failed joins for one claimed member in 10 min
//     -> 429, and the valid invite is NOT consumed;
//   - auth: >=30 failed authentications from one client IP
//     (stored only as a SHA-256 hash) in 10 min -> 429;
//   - send: >=300 messages from one sender in 1 min -> 429.
// claimed_member in auth_log is sanitized to the member shape or
// an ip:<hash> marker — never raw attacker-controlled text.
// Worker-written timestamps are toISOString() (fixed-width UTC),
// so rate-limit windows compare them lexicographically (ts > ?)
// and the schema indexes apply; wrapping the column in datetime()
// forced a full table scan per request and burned the account's
// D1 daily row-read quota on 2026-12-14.
// Deploying this file over the live muse-bridge-mailbox script is
// an owner-approved step (see mailbox/README.md); bindings and D1
// data are preserved by the deploy metadata.
//
// Relay retention (ADR-0013): acked message bodies are deleted
// ACKED_MESSAGE_RETENTION_DAYS after the ack (default 7, clamped
// 1..90) — the durable copies live in the maestro/member stores,
// the relay copy is transport only. Unacked mail is never
// age-deleted (delivery would silently break). Auth log rows and
// dead (used/expired) invites go after 90 days. Cleanup runs on
// the scheduled() cron trigger and, throttled to hourly,
// opportunistically on authenticated traffic so deletion still
// happens if the cron trigger was never configured.

const json = (obj, status = 200) =>
  new Response(JSON.stringify(obj), {
    status,
    headers: { "content-type": "application/json" },
  });

async function sha256hex(text) {
  const digest = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(text),
  );
  return [...new Uint8Array(digest)]
    .map((b) => b.toString(16).padStart(2, "0"))
    .join("");
}

function randomToken() {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return [...bytes].map((b) => b.toString(16).padStart(2, "0")).join("");
}

const now = () => new Date().toISOString();
const minutesAgo = (m) => new Date(Date.now() - m * 60_000).toISOString();
const MEMBER_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
const ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

export const RETENTION = {
  ackedMessageDaysDefault: 7,
  ackedMessageDaysMin: 1,
  ackedMessageDaysMax: 90,
  authLogDays: 90,
  deadInviteDays: 90,
};

export const LIMITS = {
  joinFailuresPerMember: 10,
  joinWindowMinutes: 10,
  authFailuresPerIP: 30,
  authWindowMinutes: 10,
  sendsPerSenderPerMinute: 300,
};

// retentionDays reads an owner-configured day count from env,
// clamped to bounds; anything unparsable falls back to the
// default rather than disabling deletion.
export function retentionDays(env, name, fallback, min, max) {
  const raw = Number.parseInt(env?.[name], 10);
  if (!Number.isFinite(raw)) return fallback;
  return Math.min(max, Math.max(min, raw));
}

const daysBefore = (base, days) =>
  new Date(base.getTime() - days * 86_400_000).toISOString();

// cleanup deletes expired relay copies (ADR-0013). It never
// touches unacked messages, live invites, or members.
export async function cleanup(env, base = new Date()) {
  const ackedDays = retentionDays(
    env, "ACKED_MESSAGE_RETENTION_DAYS",
    RETENTION.ackedMessageDaysDefault,
    RETENTION.ackedMessageDaysMin, RETENTION.ackedMessageDaysMax,
  );
  const messages = await env.DB.prepare(
    "DELETE FROM messages WHERE acked_at IS NOT NULL AND acked_at < ?1",
  ).bind(daysBefore(base, ackedDays)).run();
  const authLog = await env.DB.prepare(
    "DELETE FROM auth_log WHERE ts < ?1",
  ).bind(daysBefore(base, RETENTION.authLogDays)).run();
  const invites = await env.DB.prepare(
    `DELETE FROM invites
     WHERE (used_at IS NOT NULL AND used_at < ?1)
        OR (used_at IS NULL AND expires_at < ?1)`,
  ).bind(daysBefore(base, RETENTION.deadInviteDays)).run();
  return {
    ackedMessagesDeleted: messages.meta.changes ?? 0,
    authLogDeleted: authLog.meta.changes ?? 0,
    deadInvitesDeleted: invites.meta.changes ?? 0,
    ackedMessageDays: ackedDays,
  };
}

let lastOpportunisticCleanup = 0;
async function maybeCleanup(env) {
  const t = Date.now();
  if (t - lastOpportunisticCleanup < 3600_000) return;
  lastOpportunisticCleanup = t;
  try {
    await cleanup(env);
  } catch {
    // Retention failure must not break mail flow; the scheduled
    // trigger and the next hourly pass retry it.
  }
}

function sanitizeClaimed(claimed) {
  return typeof claimed === "string" && MEMBER_RE.test(claimed)
    ? claimed
    : null;
}

async function ipMarker(request) {
  const ip = request.headers.get("cf-connecting-ip") ?? "";
  if (!ip) return null;
  return "ip:" + (await sha256hex(ip)).slice(0, 32);
}

async function logAuthFailure(env, path, claimed, reason) {
  await env.DB.prepare(
    "INSERT INTO auth_log (ts, path, claimed_member, reason) VALUES (?1, ?2, ?3, ?4)",
  )
    .bind(now(), path, claimed ?? null, reason)
    .run();
}

async function failureCount(env, claimed, sinceISO) {
  const row = await env.DB.prepare(
    "SELECT COUNT(*) AS n FROM auth_log WHERE claimed_member = ?1 AND ts > ?2",
  )
    .bind(claimed, sinceISO)
    .first();
  return row?.n ?? 0;
}

async function authenticate(env, request, path) {
  const marker = await ipMarker(request);
  if (
    marker &&
    (await failureCount(env, marker, minutesAgo(LIMITS.authWindowMinutes))) >=
      LIMITS.authFailuresPerIP
  ) {
    return { member: null, rateLimited: true };
  }
  const header = request.headers.get("authorization") ?? "";
  const match = header.match(/^Bearer ([A-Za-z0-9._-]+)$/);
  if (!match) {
    await logAuthFailure(env, path, marker, "missing_or_malformed_bearer");
    return { member: null, rateLimited: false };
  }
  const hash = await sha256hex(match[1]);
  const row = await env.DB.prepare(
    "SELECT member_id FROM members WHERE token_hash = ?1 AND revoked_at IS NULL",
  )
    .bind(hash)
    .first();
  if (!row) {
    await logAuthFailure(env, path, marker, "unknown_or_revoked_token");
    return { member: null, rateLimited: false };
  }
  return { member: row.member_id, rateLimited: false };
}

async function handleJoin(env, request) {
  let body;
  try {
    body = await request.json();
  } catch {
    return json({ error: "bad_json" }, 400);
  }
  const { member, invite } = body ?? {};
  if (!MEMBER_RE.test(member ?? "") || typeof invite !== "string" || !invite) {
    await logAuthFailure(env, "/join", sanitizeClaimed(member), "bad_join_shape");
    return json({ error: "bad_join_shape" }, 400);
  }
  // Rate limit before consuming: a burst of guesses pauses joins
  // for this member without burning the real invite.
  if (
    (await failureCount(env, member, minutesAgo(LIMITS.joinWindowMinutes))) >=
    LIMITS.joinFailuresPerMember
  ) {
    return json({ error: "rate_limited" }, 429);
  }
  const inviteHash = await sha256hex(invite);
  // expires_at is owner-seeded with no pinned format, so keep
  // datetime() parsing here; the invite_hash primary key already
  // bounds this to one row, unlike the rate-limit counts above.
  const consumed = await env.DB.prepare(
    `UPDATE invites SET used_at = ?1
     WHERE invite_hash = ?2 AND member_id = ?3 AND used_at IS NULL
       AND datetime(expires_at) > datetime(?1)`,
  )
    .bind(now(), inviteHash, member)
    .run();
  if (!consumed.meta.changes) {
    await logAuthFailure(env, "/join", member, "invite_invalid_used_or_expired");
    return json({ error: "invite_invalid_used_or_expired" }, 401);
  }
  const token = randomToken();
  await env.DB.prepare(
    `INSERT INTO members (member_id, token_hash, joined_at, revoked_at)
     VALUES (?1, ?2, ?3, NULL)
     ON CONFLICT(member_id) DO UPDATE SET token_hash = ?2, joined_at = ?3, revoked_at = NULL`,
  )
    .bind(member, await sha256hex(token), now())
    .run();
  return json({ member, token });
}

async function handleSend(env, request, sender) {
  let body;
  try {
    body = await request.json();
  } catch {
    return json({ error: "bad_json" }, 400);
  }
  const { id, to, body: text } = body ?? {};
  if (
    !ID_RE.test(id ?? "") ||
    !MEMBER_RE.test(to ?? "") ||
    typeof text !== "string" ||
    text.length === 0 ||
    text.length > 65536
  ) {
    return json({ error: "bad_message_shape" }, 400);
  }
  const recent = await env.DB.prepare(
    "SELECT COUNT(*) AS n FROM messages WHERE sender = ?1 AND created_at > ?2",
  )
    .bind(sender, minutesAgo(1))
    .first();
  if ((recent?.n ?? 0) >= LIMITS.sendsPerSenderPerMinute) {
    return json({ error: "rate_limited" }, 429);
  }
  const inserted = await env.DB.prepare(
    `INSERT OR IGNORE INTO messages (id, sender, recipient, body, created_at)
     VALUES (?1, ?2, ?3, ?4, ?5)`,
  )
    .bind(id, sender, to, text, now())
    .run();
  if (inserted.meta.changes) return json({ id, queued: true });
  const existing = await env.DB.prepare(
    "SELECT sender, recipient, body FROM messages WHERE id = ?1",
  )
    .bind(id)
    .first();
  if (
    existing &&
    existing.sender === sender &&
    existing.recipient === to &&
    existing.body === text
  ) {
    return json({ id, queued: true, duplicate: true });
  }
  return json({ error: "id_conflict" }, 409);
}

async function handleInbox(env, member) {
  const { results } = await env.DB.prepare(
    `SELECT id, sender, body, created_at FROM messages
     WHERE recipient = ?1 AND acked_at IS NULL
     ORDER BY created_at, id LIMIT 100`,
  )
    .bind(member)
    .all();
  // D1 allows at most 100 bound parameters per statement; a full
  // 100-message page plus the timestamp would exceed it and throw
  // (live 500 once a backlog reached 100). Mark delivered in chunks.
  for (let i = 0; i < results.length; i += 50) {
    const chunk = results.slice(i, i + 50);
    const marks = chunk.map(() => "?").join(",");
    await env.DB.prepare(
      `UPDATE messages SET delivered_at = COALESCE(delivered_at, ?1)
       WHERE id IN (${marks})`,
    )
      .bind(now(), ...chunk.map((r) => r.id))
      .run();
  }
  return json({ member, messages: results });
}

async function handleAck(env, request, member) {
  let body;
  try {
    body = await request.json();
  } catch {
    return json({ error: "bad_json" }, 400);
  }
  const { id } = body ?? {};
  if (!ID_RE.test(id ?? "")) return json({ error: "bad_id" }, 400);
  const updated = await env.DB.prepare(
    `UPDATE messages SET acked_at = COALESCE(acked_at, ?1)
     WHERE id = ?2 AND recipient = ?3`,
  )
    .bind(now(), id, member)
    .run();
  if (!updated.meta.changes) return json({ error: "not_found" }, 404);
  return json({ id, acked: true });
}

export default {
  async scheduled(event, env, ctx) {
    ctx.waitUntil(cleanup(env));
  },
  async fetch(request, env) {
    const { pathname } = new URL(request.url);
    if (pathname === "/healthz" && request.method === "GET") {
      return json({ ok: true, service: "muse-bridge-mailbox" });
    }
    if (pathname === "/join" && request.method === "POST") {
      return handleJoin(env, request);
    }
    if (["/send", "/inbox", "/ack"].includes(pathname)) {
      const { member, rateLimited } = await authenticate(env, request, pathname);
      if (rateLimited) return json({ error: "rate_limited" }, 429);
      if (!member) return json({ error: "unauthenticated" }, 401);
      // Opportunistic retention cleanup runs only on
      // authenticated traffic: an unauthenticated request must
      // not be able to trigger deletion work (or its timing).
      await maybeCleanup(env);
      if (pathname === "/send" && request.method === "POST")
        return handleSend(env, request, member);
      if (pathname === "/inbox" && request.method === "GET")
        return handleInbox(env, member);
      if (pathname === "/ack" && request.method === "POST")
        return handleAck(env, request, member);
      return json({ error: "method_not_allowed" }, 405);
    }
    return json({ error: "not_found" }, 404);
  },
};
