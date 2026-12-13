// THROWAWAY GATE PROTOTYPE — Muse–Muse bridge mailbox (Task 1, transport half).
// Owner-owned Cloudflare Worker mailbox: members join with a one-time invite,
// send idempotent messages, pull unacked messages, and ack them.
// Invites are seeded directly into D1 (hash only) by the maestro side;
// there is deliberately no admin endpoint and no admin secret in the Worker.
// Tokens are stored only as SHA-256 hashes. Not the production protocol:
// identity, signing, and trust root belong to Task 1B/2.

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
const MEMBER_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
const ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

async function logAuthFailure(env, path, claimed, reason) {
  await env.DB.prepare(
    "INSERT INTO auth_log (ts, path, claimed_member, reason) VALUES (?1, ?2, ?3, ?4)",
  )
    .bind(now(), path, claimed ?? null, reason)
    .run();
}

async function authenticate(env, request, path) {
  const header = request.headers.get("authorization") ?? "";
  const match = header.match(/^Bearer ([A-Za-z0-9._-]+)$/);
  if (!match) {
    await logAuthFailure(env, path, null, "missing_or_malformed_bearer");
    return null;
  }
  const hash = await sha256hex(match[1]);
  const row = await env.DB.prepare(
    "SELECT member_id FROM members WHERE token_hash = ?1 AND revoked_at IS NULL",
  )
    .bind(hash)
    .first();
  if (!row) {
    await logAuthFailure(env, path, null, "unknown_or_revoked_token");
    return null;
  }
  return row.member_id;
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
    await logAuthFailure(env, "/join", member ?? null, "bad_join_shape");
    return json({ error: "bad_join_shape" }, 400);
  }
  const inviteHash = await sha256hex(invite);
  // Consume the invite atomically: exactly one join can win.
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
  async fetch(request, env) {
    const { pathname } = new URL(request.url);
    if (pathname === "/healthz" && request.method === "GET") {
      return json({ ok: true, service: "muse-bridge-mailbox-prototype" });
    }
    if (pathname === "/join" && request.method === "POST") {
      return handleJoin(env, request);
    }
    if (["/send", "/inbox", "/ack"].includes(pathname)) {
      const member = await authenticate(env, request, pathname);
      if (!member) return json({ error: "unauthenticated" }, 401);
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
