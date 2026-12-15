// Package relay is the self-hosted WakilMesh mailbox relay
// (ADR-0014): a drop-in replacement for the Cloudflare Worker
// mailbox (mailbox/worker.js) with the identical HTTP contract —
// GET /healthz, POST /join (one-time invite, hash only),
// POST /send (idempotent, 65536-byte body cap, 409 on ID
// conflict), GET /inbox (unacked, oldest first, page of 100),
// POST /ack (idempotent) — plus GET /ws, a Bearer-authenticated
// WebSocket that pushes a mail notification the moment a message
// lands for a connected recipient, so clients stop polling.
//
// The queue is durable SQLite (WAL, synchronous=FULL): a restart
// on the same database redelivers unacked mail, never redelivers
// acked mail, and duplicate sends stay safe. Tokens and invites
// are stored only as SHA-256 hashes, exactly like the Worker, so
// migrating the D1 tables (members/invites/messages/auth_log)
// into this database keeps every existing member token working
// unchanged. The relay sees sealed envelopes and metadata only;
// identity, signing, and trust live in the Go bridge.
//
// Rate limits mirror the Worker (ADR-0006 §4) and are enforced
// from database state so they survive restarts: 10 failed joins
// per claimed member in 10 minutes (the valid invite is not
// consumed while limited), 30 failed joins per client IP in
// 10 minutes (rotating claimed names does not dodge the join
// limit), 30 failed authentications per client IP (stored only
// as a hash) in 10 minutes, 300 sends per sender per minute.
// Check-and-record is atomic under concurrency (rateMu), so a
// parallel burst cannot slip past a limit between the count and
// the insert. Live push connections are capped per member and in
// total, and revalidated against the database on every ping: a
// revoke, rename, or token rotation closes the socket within one
// ping interval. Retention mirrors ADR-0013: acked bodies deleted
// after ACKED_MESSAGE_RETENTION_DAYS (default 7, clamped 1..90),
// auth log and dead invites after 90 days, unacked mail never
// age-deleted.
package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"wakilmesh/internal/protocol"

	_ "modernc.org/sqlite"
)

// Limits mirror mailbox/worker.js LIMITS, plus the relay-only
// per-IP join-failure budget and push connection caps.
const (
	JoinFailuresPerMember   = 10
	JoinFailuresPerIP       = 30
	JoinWindowMinutes       = 10
	AuthFailuresPerIP       = 30
	AuthWindowMinutes       = 10
	SendsPerSenderPerMinute = 300

	// Push connection caps: one live client per member is the
	// norm, a reconnect may briefly overlap, and the maestro is a
	// member too. The caps bound file descriptors a single
	// (possibly compromised) token — or the whole team — can pin.
	DefaultMaxWSPerMember = 4
	DefaultMaxWSTotal     = 128

	// MaxBody mirrors the Worker body cap (and mailbox.MaxBody).
	MaxBody = 65536
	// InboxPage mirrors the Worker's inbox page size.
	InboxPage = 100

	authLogRetentionDays    = 90
	deadInviteRetentionDays = 90
	ackedRetentionDefault   = 7
	ackedRetentionMin       = 1
	ackedRetentionMax       = 90
)

// maxRequestBytes bounds a JSON request body. A 65536-byte message
// body JSON-escaped in the worst case (\uXXXX per byte) is ~400KiB;
// 1MiB leaves headroom without letting a client stream unbounded
// input into memory.
const maxRequestBytes = 1 << 20

var (
	bearerRE = regexp.MustCompile(`^Bearer ([A-Za-z0-9._-]+)$`)
	idRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// schema is byte-compatible with mailbox/schema.sql (same tables,
// columns, and indexes) so a D1 export imports unchanged.
const schema = `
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
CREATE INDEX IF NOT EXISTS idx_messages_sender_created
  ON messages (sender, created_at);
CREATE INDEX IF NOT EXISTS idx_messages_acked
  ON messages (acked_at);
CREATE TABLE IF NOT EXISTS auth_log (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  ts             TEXT NOT NULL,
  path           TEXT NOT NULL,
  claimed_member TEXT,
  reason         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_auth_log_claimed_ts
  ON auth_log (claimed_member, ts);
CREATE INDEX IF NOT EXISTS idx_auth_log_ts
  ON auth_log (ts);
`

// Options configures a Server. Zero values get the defaults noted.
type Options struct {
	// DBPath is the SQLite database file (required). Its directory
	// must exist. The database file and its WAL/SHM sidecars are
	// forced to 0600 by Open (and re-checked on authenticated
	// traffic) regardless of umask or a pre-existing wider mode —
	// still run under a dedicated user (deploy/).
	DBPath string
	// TrustProxyHeaders makes the client IP for auth rate limiting
	// come from X-Real-IP (set/overwritten by the reverse proxy)
	// instead of the TCP peer. Enable ONLY behind a proxy that
	// overwrites the header (deploy/nginx example does); otherwise
	// a client could spoof it to dodge the auth rate limit.
	TrustProxyHeaders bool
	// AckedRetentionDays overrides ACKED_MESSAGE_RETENTION_DAYS
	// when > 0. Clamped to 1..90 like the Worker.
	AckedRetentionDays int
	// PingInterval is the WebSocket keepalive ping cadence
	// (default 30s). Every ping first revalidates the member and
	// token hash against the database, so a revoke, rename, or
	// token rotation closes the connection within one interval.
	// A failed ping also closes it; the client reconnects with
	// backoff and re-pulls its inbox.
	PingInterval time.Duration
	// MaxWSPerMember / MaxWSTotal cap live push connections
	// (defaults DefaultMaxWSPerMember / DefaultMaxWSTotal).
	// Excess upgrades are not accepted 429 before the handshake.
	MaxWSPerMember int
	MaxWSTotal     int
	Now            func() time.Time
	Logger         *slog.Logger
}

// Server is the relay. Safe for concurrent use.
type Server struct {
	db     *sql.DB
	opts   Options
	now    func() time.Time
	logger *slog.Logger
	hub    *hub

	cleanupMu   sync.Mutex
	lastCleanup time.Time

	// rateMu makes every rate-limit check-and-record atomic:
	// join (member + IP counts, invite consumption, failure log),
	// authentication (IP count, failure log), and send (sender
	// count, insert) each run as one critical section, so a
	// concurrent burst cannot observe a stale count and slip
	// past the limit. The relay is a single process by design
	// (deploy/); the database state makes the counts themselves
	// survive restarts.
	rateMu sync.Mutex

	// Live WebSocket connections: hijacked from net/http, so the
	// HTTP server's Shutdown/Close does not touch them. Close()
	// closes them explicitly so clients see the drop and
	// reconnect instead of waiting on a dead socket.
	wsMu sync.Mutex
	ws   map[*websocket.Conn]struct{}
}

// enforceDBPerms forces the database file and its WAL/SHM
// sidecars to 0600. SQLite creates sidecars under the process
// umask, and an imported or pre-existing database may arrive
// wider; the queue holds sealed envelopes, metadata, and token
// hashes, so the mode is enforced in code, not left to deploy
// discipline. Missing sidecars are fine (not yet created, or
// checkpointed away); only an existing file with a wider mode is
// chmodded. A ":memory:" path has no files to protect.
func enforceDBPerms(dbPath string) error {
	if dbPath == ":memory:" || strings.Contains(dbPath, "?") {
		return nil
	}
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("relay: stat %s: %w", path, err)
		}
		if info.Mode().Perm() != 0o600 {
			if err := os.Chmod(path, 0o600); err != nil {
				return fmt.Errorf("relay: chmod %s: %w", path, err)
			}
		}
	}
	return nil
}

// Open creates (or opens) the relay database at opts.DBPath in WAL
// mode and applies the schema. The database is the queue: keep it
// on durable disk and back it up like any other store.
func Open(opts Options) (*Server, error) {
	if opts.DBPath == "" {
		return nil, errors.New("relay: DBPath is required")
	}
	// Create the file 0600 up front (and tighten a pre-existing
	// wider file) so there is no window where SQLite writes the
	// queue into a world-readable database.
	if opts.DBPath != ":memory:" && !strings.Contains(opts.DBPath, "?") {
		f, err := os.OpenFile(opts.DBPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("relay: create db file: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("relay: create db file: %w", err)
		}
		if err := enforceDBPerms(opts.DBPath); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + opts.DBPath +
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)" +
		"&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("relay: open db: %w", err)
	}
	// One connection serializes writers: the queue is small, and a
	// single writer makes invite consumption and idempotent insert
	// trivially atomic without busy-retry logic.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("relay: schema: %w", err)
	}
	// The schema write creates the WAL/SHM sidecars under the
	// process umask; tighten them before serving anything.
	if err := enforceDBPerms(opts.DBPath); err != nil {
		db.Close()
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = 30 * time.Second
	}
	if opts.MaxWSPerMember <= 0 {
		opts.MaxWSPerMember = DefaultMaxWSPerMember
	}
	if opts.MaxWSTotal <= 0 {
		opts.MaxWSTotal = DefaultMaxWSTotal
	}
	return &Server{db: db, opts: opts, now: now, logger: logger, hub: newHub(), ws: map[*websocket.Conn]struct{}{}}, nil
}

// Close drops live push connections (clients reconnect with
// backoff and re-pull; queued mail is durable) and closes the
// database.
func (s *Server) Close() error {
	s.wsMu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.ws))
	for conn := range s.ws {
		conns = append(conns, conn)
	}
	s.wsMu.Unlock()
	for _, conn := range conns {
		conn.CloseNow()
	}
	return s.db.Close()
}

// Handler returns the relay HTTP handler (the Worker contract
// plus GET /ws).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
			return
		}
		// Health means the queue database answers, not just that
		// the process is up: a relay with a dead/locked database
		// must fail the check so the proxy/monitor notices.
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// Touch a real table (an empty members table is healthy;
		// a missing/corrupt one is not).
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM members LIMIT 1`).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.logger.Error("relay healthz db check", "error", err)
			writeJSON(w, http.StatusServiceUnavailable,
				map[string]any{"ok": false, "error": "db_unavailable"})
			return
		}
		// Same body as the Worker so existing health checks and
		// install prompts keep working verbatim.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "muse-bridge-mailbox"})
	case "/join":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
			return
		}
		s.handleJoin(w, r)
	case "/send", "/inbox", "/ack", "/ws":
		member, tokenHash, rateLimited, err := s.authenticate(r, r.URL.Path)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if rateLimited {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limited"})
			return
		}
		if member == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthenticated"})
			return
		}
		// Opportunistic retention cleanup only on authenticated
		// traffic, throttled hourly (ADR-0013): an unauthenticated
		// request must not trigger deletion work.
		s.maybeCleanup()
		switch {
		case r.URL.Path == "/send" && r.Method == http.MethodPost:
			s.handleSend(w, r, member)
		case r.URL.Path == "/inbox" && r.Method == http.MethodGet:
			s.handleInbox(w, r, member)
		case r.URL.Path == "/ack" && r.Method == http.MethodPost:
			s.handleAck(w, r, member)
		case r.URL.Path == "/ws" && r.Method == http.MethodGet:
			s.handleWS(w, r, member, tokenHash)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	}
}

func writeJSON(w http.ResponseWriter, status int, obj any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(obj)
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	// Never log request headers or bodies: they carry tokens and
	// sealed envelopes. Path + error is enough to operate.
	s.logger.Error("relay request failed", "path", r.URL.Path, "error", err)
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal"})
}

// iso formats t exactly like JavaScript Date.toISOString()
// (fixed-width UTC, millisecond precision) so timestamps compare
// lexicographically and rows migrated from D1 interleave correctly.
func iso(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func sha256hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	if !decodeJSONBody(r, out) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return false
	}
	return true
}

func decodeJSONBody(r *http.Request, out any) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(raw) > maxRequestBytes {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

// clientIPMarker returns the auth-log marker for the client IP:
// "ip:<first 32 hex of sha256(ip)>", exactly like the Worker.
// The raw IP is never stored.
func (s *Server) clientIPMarker(r *http.Request) string {
	ip := ""
	if s.opts.TrustProxyHeaders {
		ip = strings.TrimSpace(r.Header.Get("X-Real-IP"))
	}
	if ip == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip = host
	}
	if ip == "" {
		return ""
	}
	return "ip:" + sha256hex(ip)[:32]
}

func (s *Server) logAuthFailure(path, claimed, reason string) {
	var claimedVal any
	if claimed != "" {
		claimedVal = claimed
	}
	if _, err := s.db.Exec(
		`INSERT INTO auth_log (ts, path, claimed_member, reason) VALUES (?, ?, ?, ?)`,
		iso(s.now()), path, claimedVal, reason,
	); err != nil {
		s.logger.Error("relay auth log", "error", err)
	}
}

// failureCount counts auth-log rows for one claimed marker.
// path "" counts every path; "/join" counts join failures only;
// "!/join" counts authentication failures only, so the join and
// auth per-IP budgets stay separate even though both log the IP
// marker. Rows imported from D1 keep their meaning: Worker join
// failures claimed the member, auth failures claimed the IP.
func (s *Server) failureCount(claimed, path string, since time.Time) (int, error) {
	query := `SELECT COUNT(*) FROM auth_log WHERE claimed_member = ? AND ts > ?`
	args := []any{claimed, iso(since)}
	switch {
	case path == "":
	case strings.HasPrefix(path, "!"):
		query += ` AND path <> ?`
		args = append(args, strings.TrimPrefix(path, "!"))
	default:
		query += ` AND path = ?`
		args = append(args, path)
	}
	var n int
	err := s.db.QueryRow(query, args...).Scan(&n)
	return n, err
}

// logJoinFailure records a failed join against both budgets: the
// claimed member (when it has a valid shape) and the client IP
// marker, so rotating claimed names cannot dodge the per-IP join
// limit. Callers hold rateMu: count-check + record is atomic.
func (s *Server) logJoinFailure(claimedMember, ipMarker, reason string) {
	if claimedMember != "" {
		s.logAuthFailure("/join", claimedMember, reason)
	}
	if ipMarker != "" {
		s.logAuthFailure("/join", ipMarker, reason)
	}
	if claimedMember == "" && ipMarker == "" {
		s.logAuthFailure("/join", "", reason)
	}
}

// authenticate resolves the Bearer token to a member, mirroring
// the Worker: per-IP failure rate limit first, then hash lookup.
// Failures are logged with the IP marker only — never the token.
// The token hash is returned for WebSocket revalidation. The
// count check and the failure record are one critical section
// (rateMu), so a concurrent burst of bad tokens records exactly
// AuthFailuresPerIP failures and rate-limits the rest.
func (s *Server) authenticate(r *http.Request, path string) (member, tokenHash string, rateLimited bool, err error) {
	marker := s.clientIPMarker(r)
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if marker != "" {
		n, err := s.failureCount(marker, "!/join", s.now().Add(-AuthWindowMinutes*time.Minute))
		if err != nil {
			return "", "", false, err
		}
		if n >= AuthFailuresPerIP {
			return "", "", true, nil
		}
	}
	match := bearerRE.FindStringSubmatch(r.Header.Get("Authorization"))
	if match == nil {
		s.logAuthFailure(path, marker, "missing_or_malformed_bearer")
		return "", "", false, nil
	}
	tokenHash = sha256hex(match[1])
	err = s.db.QueryRow(
		`SELECT member_id FROM members WHERE token_hash = ? AND revoked_at IS NULL`,
		tokenHash,
	).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		s.logAuthFailure(path, marker, "unknown_or_revoked_token")
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return member, tokenHash, false, nil
}

// memberTokenActive revalidates a live push connection: the same
// member name must still hold the same token hash, unrevoked. A
// revoke, a rename (the row now carries another name), or a
// re-join rotating the token all fail this check.
func (s *Server) memberTokenActive(member, tokenHash string) bool {
	var one int
	err := s.db.QueryRow(
		`SELECT 1 FROM members
		 WHERE member_id = ? AND token_hash = ? AND revoked_at IS NULL`,
		member, tokenHash,
	).Scan(&one)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		// Fail closed: a database error must not keep a possibly
		// revoked connection alive. The client reconnects with
		// backoff and re-authenticates from scratch.
		s.logger.Warn("relay ws revalidation", "member", member, "error", err)
	}
	return err == nil
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Member string `json:"member"`
		Invite string `json:"invite"`
	}
	marker := s.clientIPMarker(r)
	if !decodeJSONBody(r, &body) {
		// Bad JSON is a join failure too: count it against the
		// per-IP budget (atomically) so malformed floods are
		// bounded like invite guesses.
		s.rateMu.Lock()
		status := http.StatusBadRequest
		payload := map[string]any{"error": "bad_json"}
		if marker != "" {
			if n, err := s.failureCount(marker, "/join",
				s.now().Add(-JoinWindowMinutes*time.Minute)); err == nil &&
				n >= JoinFailuresPerIP {
				status = http.StatusTooManyRequests
				payload = map[string]any{"error": "rate_limited"}
			}
		}
		if status == http.StatusBadRequest {
			s.logJoinFailure("", marker, "bad_json")
		}
		s.rateMu.Unlock()
		writeJSON(w, status, payload)
		return
	}
	// One critical section for the whole join: per-IP and
	// per-member failure counts, invite consumption, member
	// upsert, and failure records are atomic against concurrent
	// joins, so parallel guesses cannot exceed either budget or
	// consume one invite twice.
	s.rateMu.Lock()
	status, payload := s.joinLocked(body.Member, body.Invite, marker)
	s.rateMu.Unlock()
	writeJSON(w, status, payload)
}

// joinLocked runs under rateMu. It returns the HTTP status and
// body instead of writing, so no network write happens inside
// the critical section.
func (s *Server) joinLocked(member, invite, marker string) (int, map[string]any) {
	since := s.now().Add(-JoinWindowMinutes * time.Minute)
	// Per-IP budget first: it bounds invite guessing across
	// rotating claimed names and bad-shape floods alike.
	if marker != "" {
		n, err := s.failureCount(marker, "/join", since)
		if err != nil {
			s.logger.Error("relay join rate check", "error", err)
			return http.StatusInternalServerError, map[string]any{"error": "internal"}
		}
		if n >= JoinFailuresPerIP {
			return http.StatusTooManyRequests, map[string]any{"error": "rate_limited"}
		}
	}
	if !protocol.ValidMemberName(member) || invite == "" {
		claimed := ""
		if protocol.ValidMemberName(member) {
			claimed = member
		}
		s.logJoinFailure(claimed, marker, "bad_join_shape")
		return http.StatusBadRequest, map[string]any{"error": "bad_join_shape"}
	}
	// Rate limit before consuming: a burst of guesses pauses joins
	// for this member without burning the real invite.
	n, err := s.failureCount(member, "/join", since)
	if err != nil {
		s.logger.Error("relay join rate check", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}
	}
	if n >= JoinFailuresPerMember {
		return http.StatusTooManyRequests, map[string]any{"error": "rate_limited"}
	}
	now := iso(s.now())
	consumed, err := s.db.Exec(
		`UPDATE invites SET used_at = ?
		 WHERE invite_hash = ? AND member_id = ? AND used_at IS NULL
		   AND datetime(expires_at) > datetime(?)`,
		now, sha256hex(invite), member, now,
	)
	if err != nil {
		s.logger.Error("relay join consume", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}
	}
	changed, _ := consumed.RowsAffected()
	if changed == 0 {
		s.logJoinFailure(member, marker, "invite_invalid_used_or_expired")
		return http.StatusUnauthorized, map[string]any{"error": "invite_invalid_used_or_expired"}
	}
	token, err := randomToken()
	if err != nil {
		s.logger.Error("relay join token", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}
	}
	if _, err := s.db.Exec(
		`INSERT INTO members (member_id, token_hash, joined_at, revoked_at)
		 VALUES (?, ?, ?, NULL)
		 ON CONFLICT(member_id) DO UPDATE SET token_hash = excluded.token_hash,
		   joined_at = excluded.joined_at, revoked_at = NULL`,
		member, sha256hex(token), now,
	); err != nil {
		s.logger.Error("relay join member", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}
	}
	return http.StatusOK, map[string]any{"member": member, "token": token}
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request, sender string) {
	var body struct {
		ID   string `json:"id"`
		To   string `json:"to"`
		Body string `json:"body"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !idRE.MatchString(body.ID) || !protocol.ValidMemberName(body.To) ||
		body.Body == "" || len(body.Body) > MaxBody {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_message_shape"})
		return
	}
	// Count + insert are one critical section: a concurrent burst
	// from one sender queues at most SendsPerSenderPerMinute.
	s.rateMu.Lock()
	status, payload, queued := s.sendLocked(sender, body.ID, body.To, body.Body)
	s.rateMu.Unlock()
	if queued {
		// Push after the durable insert: a notification must never
		// announce mail that a crash could still lose.
		s.hub.notify(body.To, body.ID, sender)
	}
	writeJSON(w, status, payload)
}

// sendLocked runs under rateMu and reports whether a new message
// was queued (so the caller pushes after unlocking).
func (s *Server) sendLocked(sender, id, to, body string) (int, map[string]any, bool) {
	var recent int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE sender = ? AND created_at > ?`,
		sender, iso(s.now().Add(-time.Minute)),
	).Scan(&recent); err != nil {
		s.logger.Error("relay send rate check", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}, false
	}
	if recent >= SendsPerSenderPerMinute {
		return http.StatusTooManyRequests, map[string]any{"error": "rate_limited"}, false
	}
	inserted, err := s.db.Exec(
		`INSERT OR IGNORE INTO messages (id, sender, recipient, body, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		id, sender, to, body, iso(s.now()),
	)
	if err != nil {
		s.logger.Error("relay send insert", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}, false
	}
	if changed, _ := inserted.RowsAffected(); changed > 0 {
		return http.StatusOK, map[string]any{"id": id, "queued": true}, true
	}
	var exSender, exRecipient, exBody string
	err = s.db.QueryRow(
		`SELECT sender, recipient, body FROM messages WHERE id = ?`, id,
	).Scan(&exSender, &exRecipient, &exBody)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logger.Error("relay send conflict check", "error", err)
		return http.StatusInternalServerError, map[string]any{"error": "internal"}, false
	}
	if err == nil && exSender == sender && exRecipient == to && exBody == body {
		return http.StatusOK, map[string]any{"id": id, "queued": true, "duplicate": true}, false
	}
	return http.StatusConflict, map[string]any{"error": "id_conflict"}, false
}

type inboxMessage struct {
	ID        string `json:"id"`
	Sender    string `json:"sender"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request, member string) {
	rows, err := s.db.Query(
		`SELECT id, sender, body, created_at FROM messages
		 WHERE recipient = ? AND acked_at IS NULL
		 ORDER BY created_at, rowid LIMIT ?`,
		member, InboxPage,
	)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	messages := []inboxMessage{}
	for rows.Next() {
		var m inboxMessage
		if err := rows.Scan(&m.ID, &m.Sender, &m.Body, &m.CreatedAt); err != nil {
			rows.Close()
			s.serverError(w, r, err)
			return
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.serverError(w, r, err)
		return
	}
	rows.Close()
	// Mark delivered (first delivery only), like the Worker, in
	// ONE update for the whole page: a 100-message page is one
	// write, not a hundred, and delivered_at IS NULL keeps the
	// first-delivery stamp exact under concurrent inbox pulls.
	if len(messages) > 0 {
		placeholders := make([]string, len(messages))
		args := make([]any, 0, len(messages)+1)
		args = append(args, iso(s.now()))
		for i, m := range messages {
			placeholders[i] = "?"
			args = append(args, m.ID)
		}
		if _, err := s.db.Exec(
			`UPDATE messages SET delivered_at = ?
			 WHERE delivered_at IS NULL AND id IN (`+
				strings.Join(placeholders, ",")+`)`,
			args...,
		); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"member": member, "messages": messages})
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request, member string) {
	var body struct {
		ID string `json:"id"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !idRE.MatchString(body.ID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_id"})
		return
	}
	updated, err := s.db.Exec(
		`UPDATE messages SET acked_at = COALESCE(acked_at, ?)
		 WHERE id = ? AND recipient = ?`,
		iso(s.now()), body.ID, member,
	)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if changed, _ := updated.RowsAffected(); changed == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": body.ID, "acked": true})
}

// --- WebSocket push -------------------------------------------------

// pushEvent is one server→client WebSocket frame. "hello" greets a
// fresh connection; "mail" announces queued mail (id/sender for a
// fresh send, pending count on connect). The frame is a wake-up
// hint only: the client still pulls /inbox and acks through the
// durable path, so a dropped or duplicated frame loses nothing.
type pushEvent struct {
	Type    string `json:"type"`
	Member  string `json:"member,omitempty"`
	ID      string `json:"id,omitempty"`
	Sender  string `json:"sender,omitempty"`
	Pending int    `json:"pending,omitempty"`
}

// hub tracks live WebSocket connections per member. notify is
// non-blocking: a slow or stuck connection drops frames (its
// client re-pulls on reconnect and on the rare fallback poll).
// add reserves a slot atomically against the per-member and
// total caps, so concurrent upgrades cannot overshoot either.
type hub struct {
	mu    sync.Mutex
	conns map[string]map[chan pushEvent]struct{}
	total int
}

func newHub() *hub {
	return &hub{conns: map[string]map[chan pushEvent]struct{}{}}
}

// add reserves a connection slot for member, or reports false
// when the per-member or total cap is already reached. The
// reservation is released by remove on every exit path.
func (h *hub) add(member string, maxPerMember, maxTotal int) (chan pushEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.conns[member]) >= maxPerMember || h.total >= maxTotal {
		return nil, false
	}
	ch := make(chan pushEvent, 16)
	if h.conns[member] == nil {
		h.conns[member] = map[chan pushEvent]struct{}{}
	}
	h.conns[member][ch] = struct{}{}
	h.total++
	return ch, true
}

func (h *hub) remove(member string, ch chan pushEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.conns[member][ch]; !ok {
		return
	}
	delete(h.conns[member], ch)
	h.total--
	if len(h.conns[member]) == 0 {
		delete(h.conns, member)
	}
}

func (h *hub) notify(member, id, sender string) {
	h.mu.Lock()
	targets := make([]chan pushEvent, 0, len(h.conns[member]))
	for ch := range h.conns[member] {
		targets = append(targets, ch)
	}
	h.mu.Unlock()
	ev := pushEvent{Type: "mail", ID: id, Sender: sender}
	for _, ch := range targets {
		select {
		case ch <- ev:
		default: // full: one pending wake-up is already queued
		}
	}
}

// Connected reports how many push connections a member holds
// (tests and operations; not an HTTP endpoint).
func (s *Server) Connected(member string) int {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	return len(s.hub.conns[member])
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request, member, tokenHash string) {
	// Reserve a capped slot BEFORE the upgrade, so excess
	// connections are a plain 429 and never pin a socket.
	ch, ok := s.hub.add(member, s.opts.MaxWSPerMember, s.opts.MaxWSTotal)
	if !ok {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too_many_connections"})
		return
	}
	defer s.hub.remove(member, ch)
	// Default coder/websocket origin checking stays on: browser
	// cross-origin upgrades are not accepted, non-browser clients (no
	// Origin header) pass. Auth already happened above.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.logger.Warn("relay ws accept", "member", member, "error", err)
		return
	}
	defer conn.CloseNow()
	s.wsMu.Lock()
	s.ws[conn] = struct{}{}
	s.wsMu.Unlock()
	defer func() {
		s.wsMu.Lock()
		delete(s.ws, conn)
		s.wsMu.Unlock()
	}()
	conn.SetReadLimit(1024) // clients send nothing but pongs
	ctx := r.Context()
	s.logger.Info("relay push connected", "member", member)
	defer s.logger.Info("relay push disconnected", "member", member)

	write := func(ev pushEvent) error {
		raw, _ := json.Marshal(ev)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, raw)
	}
	if err := write(pushEvent{Type: "hello", Member: member}); err != nil {
		return
	}
	// Catch-up hint: mail queued while disconnected wakes the
	// client immediately instead of waiting for a fallback poll.
	var pending int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE recipient = ? AND acked_at IS NULL`, member,
	).Scan(&pending); err == nil && pending > 0 {
		if err := write(pushEvent{Type: "mail", Pending: pending}); err != nil {
			return
		}
	}

	// Read loop: processes pongs (coder/websocket answers pings
	// during Read) and detects a dead peer. Client payloads are
	// ignored by design — the socket is server→client only.
	readDone := make(chan error, 1)
	go func() {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				readDone <- err
				return
			}
		}
	}()
	ping := time.NewTicker(s.opts.PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-readDone:
			return
		case ev := <-ch:
			// Same revalidation before a mail hint leaves: no
			// sender/id metadata to a just-revoked socket while
			// waiting for the next ping tick.
			if !s.memberTokenActive(member, tokenHash) {
				s.logger.Info("relay push closed: member/token no longer active",
					"member", member)
				_ = conn.Close(websocket.StatusPolicyViolation, "member revoked or renamed")
				return
			}
			if err := write(ev); err != nil {
				return
			}
		case <-ping.C:
			// Revalidate BEFORE pinging: authentication at upgrade
			// time is not enough for a long-lived socket. A member
			// revoked, renamed, or re-joined (token rotated) since
			// connect — by this process or an operator command on
			// the same database — loses the socket within one ping
			// interval, and receives no further mail hints.
			if !s.memberTokenActive(member, tokenHash) {
				s.logger.Info("relay push closed: member/token no longer active",
					"member", member)
				_ = conn.Close(websocket.StatusPolicyViolation, "member revoked or renamed")
				return
			}
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// --- Retention (ADR-0013) -------------------------------------------

func (s *Server) ackedRetentionDays() int {
	days := s.opts.AckedRetentionDays
	if days <= 0 {
		parsed, err := strconv.Atoi(os.Getenv("ACKED_MESSAGE_RETENTION_DAYS"))
		if err != nil {
			return ackedRetentionDefault
		}
		days = parsed
	}
	if days < ackedRetentionMin {
		return ackedRetentionMin
	}
	if days > ackedRetentionMax {
		return ackedRetentionMax
	}
	return days
}

// Cleanup deletes expired relay copies: acked bodies past the
// retention window, auth-log rows and dead invites past 90 days.
// Unacked mail, live invites, and members are never touched.
func (s *Server) Cleanup() error {
	now := s.now()
	ackedBefore := iso(now.AddDate(0, 0, -s.ackedRetentionDays()))
	deadBefore := iso(now.AddDate(0, 0, -authLogRetentionDays))
	inviteBefore := iso(now.AddDate(0, 0, -deadInviteRetentionDays))
	for _, stmt := range []struct {
		sql string
		arg string
	}{
		{`DELETE FROM messages WHERE acked_at IS NOT NULL AND acked_at < ?`, ackedBefore},
		{`DELETE FROM auth_log WHERE ts < ?`, deadBefore},
		{`DELETE FROM invites WHERE (used_at IS NOT NULL AND used_at < ?)
		   OR (used_at IS NULL AND expires_at < ?)`, inviteBefore},
	} {
		var err error
		if strings.Count(stmt.sql, "?") == 2 {
			_, err = s.db.Exec(stmt.sql, stmt.arg, stmt.arg)
		} else {
			_, err = s.db.Exec(stmt.sql, stmt.arg)
		}
		if err != nil {
			return fmt.Errorf("relay: cleanup: %w", err)
		}
	}
	return nil
}

func (s *Server) maybeCleanup() {
	// Re-tighten DB/WAL/SHM modes on authenticated traffic: a
	// sidecar recreated after a checkpoint (or widened by an
	// operator/import) returns to 0600 without waiting for a
	// restart. Stat-only when already correct.
	if err := enforceDBPerms(s.opts.DBPath); err != nil {
		s.logger.Warn("relay db perms", "error", err)
	}
	s.cleanupMu.Lock()
	if s.now().Sub(s.lastCleanup) < time.Hour {
		s.cleanupMu.Unlock()
		return
	}
	s.lastCleanup = s.now()
	s.cleanupMu.Unlock()
	if err := s.Cleanup(); err != nil {
		// Retention failure must not break mail flow; the hourly
		// pass and the cmd/relay ticker retry it.
		s.logger.Warn("relay cleanup", "error", err)
	}
}

// --- Operator operations (cmd/relay subcommands) --------------------

// SeedInvite creates a one-time mailbox invite for member and
// returns the secret (printed once by the operator command; only
// its hash is stored). This replaces seeding D1 by hand. Any
// earlier unused invite for the same member is deleted in the
// same transaction: re-seeding is how a leaked or stale invite
// is replaced, and only the newest secret may join.
func (s *Server) SeedInvite(member string, ttl time.Duration) (string, error) {
	if !protocol.ValidMemberName(member) {
		return "", fmt.Errorf("relay: invalid member name %q", member)
	}
	if ttl <= 0 {
		return "", errors.New("relay: invite ttl must be positive")
	}
	secret, err := randomToken()
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`DELETE FROM invites WHERE member_id = ? AND used_at IS NULL`, member,
	); err != nil {
		return "", fmt.Errorf("relay: seed invite: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO invites (invite_hash, member_id, expires_at, used_at)
		 VALUES (?, ?, ?, NULL)`,
		sha256hex(secret), member, iso(s.now().Add(ttl)),
	); err != nil {
		return "", fmt.Errorf("relay: seed invite: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("relay: seed invite: %w", err)
	}
	return secret, nil
}

// RevokeMember revokes a member's token (auth fails from then on,
// live push sockets close at the next revalidation; queued mail
// is kept for a later re-join under the same name). Unused
// invites for the member are deleted in the same transaction, so
// a previously seeded invite cannot resurrect a revoked member.
func (s *Server) RevokeMember(member string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(
		`UPDATE members SET revoked_at = ? WHERE member_id = ? AND revoked_at IS NULL`,
		iso(s.now()), member,
	)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return fmt.Errorf("relay: no active member %q", member)
	}
	if _, err := tx.Exec(
		`DELETE FROM invites WHERE member_id = ? AND used_at IS NULL`, member,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameMember is the relay half of ADR-0011, replacing
// mailbox/rename-member.sql: the token hash is untouched, unacked
// mail moves to the new name, unused invites bound to either name
// are deleted. Does not accept unless the old row exists and the new name
// is free.
func (s *Server) RenameMember(from, to string) error {
	if !protocol.ValidMemberName(from) || !protocol.ValidMemberName(to) || from == to {
		return fmt.Errorf("relay: invalid rename %q -> %q", from, to)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldCount, newCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM members WHERE member_id = ?`, from).Scan(&oldCount); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM members WHERE member_id = ?`, to).Scan(&newCount); err != nil {
		return err
	}
	if oldCount != 1 || newCount != 0 {
		return fmt.Errorf("relay: rename refused: old exists=%v new free=%v", oldCount == 1, newCount == 0)
	}
	stmts := []struct {
		sql  string
		args []any
	}{
		{`UPDATE members SET member_id = ? WHERE member_id = ?`, []any{to, from}},
		{`UPDATE messages SET recipient = ? WHERE recipient = ? AND acked_at IS NULL`, []any{to, from}},
		{`UPDATE messages SET sender = ? WHERE sender = ? AND acked_at IS NULL`, []any{to, from}},
		{`DELETE FROM invites WHERE used_at IS NULL AND member_id IN (?, ?)`, []any{from, to}},
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt.sql, stmt.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
