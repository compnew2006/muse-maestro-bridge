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
// consumed while limited), 30 failed authentications per client
// IP (stored only as a hash) in 10 minutes, 300 sends per sender
// per minute. Retention mirrors ADR-0013: acked bodies deleted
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

// Limits mirror mailbox/worker.js LIMITS exactly.
const (
	JoinFailuresPerMember   = 10
	JoinWindowMinutes       = 10
	AuthFailuresPerIP       = 30
	AuthWindowMinutes       = 10
	SendsPerSenderPerMinute = 300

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
	// must exist; the file is created 0600 by SQLite's umask rules
	// of the process — run under a dedicated user (deploy/).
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
	// (default 30s). A failed ping closes the connection; the
	// client reconnects with backoff and re-pulls its inbox.
	PingInterval time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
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

	// Live WebSocket connections: hijacked from net/http, so the
	// HTTP server's Shutdown/Close does not touch them. Close()
	// closes them explicitly so clients see the drop and
	// reconnect instead of waiting on a dead socket.
	wsMu sync.Mutex
	ws   map[*websocket.Conn]struct{}
}

// Open creates (or opens) the relay database at opts.DBPath in WAL
// mode and applies the schema. The database is the queue: keep it
// on durable disk and back it up like any other store.
func Open(opts Options) (*Server, error) {
	if opts.DBPath == "" {
		return nil, errors.New("relay: DBPath is required")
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
		member, rateLimited, err := s.authenticate(r, r.URL.Path)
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
			s.handleWS(w, r, member)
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
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(raw) > maxRequestBytes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return false
	}
	if err := json.Unmarshal(raw, out); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return false
	}
	return true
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

func (s *Server) failureCount(claimed string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM auth_log WHERE claimed_member = ? AND ts > ?`,
		claimed, iso(since),
	).Scan(&n)
	return n, err
}

// authenticate resolves the Bearer token to a member, mirroring
// the Worker: per-IP failure rate limit first, then hash lookup.
// Failures are logged with the IP marker only — never the token.
func (s *Server) authenticate(r *http.Request, path string) (member string, rateLimited bool, err error) {
	marker := s.clientIPMarker(r)
	if marker != "" {
		n, err := s.failureCount(marker, s.now().Add(-AuthWindowMinutes*time.Minute))
		if err != nil {
			return "", false, err
		}
		if n >= AuthFailuresPerIP {
			return "", true, nil
		}
	}
	match := bearerRE.FindStringSubmatch(r.Header.Get("Authorization"))
	if match == nil {
		s.logAuthFailure(path, marker, "missing_or_malformed_bearer")
		return "", false, nil
	}
	err = s.db.QueryRow(
		`SELECT member_id FROM members WHERE token_hash = ? AND revoked_at IS NULL`,
		sha256hex(match[1]),
	).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		s.logAuthFailure(path, marker, "unknown_or_revoked_token")
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return member, false, nil
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Member string `json:"member"`
		Invite string `json:"invite"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !protocol.ValidMemberName(body.Member) || body.Invite == "" {
		claimed := ""
		if protocol.ValidMemberName(body.Member) {
			claimed = body.Member
		}
		s.logAuthFailure("/join", claimed, "bad_join_shape")
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_join_shape"})
		return
	}
	// Rate limit before consuming: a burst of guesses pauses joins
	// for this member without burning the real invite.
	n, err := s.failureCount(body.Member, s.now().Add(-JoinWindowMinutes*time.Minute))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if n >= JoinFailuresPerMember {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limited"})
		return
	}
	now := iso(s.now())
	consumed, err := s.db.Exec(
		`UPDATE invites SET used_at = ?
		 WHERE invite_hash = ? AND member_id = ? AND used_at IS NULL
		   AND datetime(expires_at) > datetime(?)`,
		now, sha256hex(body.Invite), body.Member, now,
	)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	changed, _ := consumed.RowsAffected()
	if changed == 0 {
		s.logAuthFailure("/join", body.Member, "invite_invalid_used_or_expired")
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invite_invalid_used_or_expired"})
		return
	}
	token, err := randomToken()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if _, err := s.db.Exec(
		`INSERT INTO members (member_id, token_hash, joined_at, revoked_at)
		 VALUES (?, ?, ?, NULL)
		 ON CONFLICT(member_id) DO UPDATE SET token_hash = excluded.token_hash,
		   joined_at = excluded.joined_at, revoked_at = NULL`,
		body.Member, sha256hex(token), now,
	); err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"member": body.Member, "token": token})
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
	var recent int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE sender = ? AND created_at > ?`,
		sender, iso(s.now().Add(-time.Minute)),
	).Scan(&recent); err != nil {
		s.serverError(w, r, err)
		return
	}
	if recent >= SendsPerSenderPerMinute {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limited"})
		return
	}
	inserted, err := s.db.Exec(
		`INSERT OR IGNORE INTO messages (id, sender, recipient, body, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		body.ID, sender, body.To, body.Body, iso(s.now()),
	)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if changed, _ := inserted.RowsAffected(); changed > 0 {
		// Push after the durable insert: a notification must never
		// announce mail that a crash could still lose.
		s.hub.notify(body.To, body.ID, sender)
		writeJSON(w, http.StatusOK, map[string]any{"id": body.ID, "queued": true})
		return
	}
	var exSender, exRecipient, exBody string
	err = s.db.QueryRow(
		`SELECT sender, recipient, body FROM messages WHERE id = ?`, body.ID,
	).Scan(&exSender, &exRecipient, &exBody)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.serverError(w, r, err)
		return
	}
	if err == nil && exSender == sender && exRecipient == body.To && exBody == body.Body {
		writeJSON(w, http.StatusOK, map[string]any{"id": body.ID, "queued": true, "duplicate": true})
		return
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": "id_conflict"})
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
	// Mark delivered (first delivery only), like the Worker.
	now := iso(s.now())
	for _, m := range messages {
		if _, err := s.db.Exec(
			`UPDATE messages SET delivered_at = COALESCE(delivered_at, ?) WHERE id = ?`,
			now, m.ID,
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
type hub struct {
	mu    sync.Mutex
	conns map[string]map[chan pushEvent]struct{}
}

func newHub() *hub {
	return &hub{conns: map[string]map[chan pushEvent]struct{}{}}
}

func (h *hub) add(member string) chan pushEvent {
	ch := make(chan pushEvent, 16)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[member] == nil {
		h.conns[member] = map[chan pushEvent]struct{}{}
	}
	h.conns[member][ch] = struct{}{}
	return ch
}

func (h *hub) remove(member string, ch chan pushEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns[member], ch)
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

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request, member string) {
	// Default coder/websocket origin checking stays on: browser
	// cross-origin upgrades are refused, non-browser clients (no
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
	ch := s.hub.add(member)
	defer s.hub.remove(member, ch)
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
			if err := write(ev); err != nil {
				return
			}
		case <-ping.C:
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
// its hash is stored). This replaces seeding D1 by hand.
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
	if _, err := s.db.Exec(
		`INSERT INTO invites (invite_hash, member_id, expires_at, used_at)
		 VALUES (?, ?, ?, NULL)`,
		sha256hex(secret), member, iso(s.now().Add(ttl)),
	); err != nil {
		return "", fmt.Errorf("relay: seed invite: %w", err)
	}
	return secret, nil
}

// RevokeMember revokes a member's token (auth fails from then on;
// queued mail is kept for a later re-join under the same name).
func (s *Server) RevokeMember(member string) error {
	res, err := s.db.Exec(
		`UPDATE members SET revoked_at = ? WHERE member_id = ? AND revoked_at IS NULL`,
		iso(s.now()), member,
	)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return fmt.Errorf("relay: no active member %q", member)
	}
	return nil
}

// RenameMember is the relay half of ADR-0011, replacing
// mailbox/rename-member.sql: the token hash is untouched, unacked
// mail moves to the new name, unused invites bound to either name
// are deleted. Refuses unless the old row exists and the new name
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
