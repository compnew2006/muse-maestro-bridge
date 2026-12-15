// Package client is the member client (Task 4): the persistent
// daemon on a worker/reviewer account. It joins the maestro with a
// one-time invite, announces identity/role/capabilities/skill
// version, heartbeats with durable-receipt acks, pulls mail from
// the owner-owned mailbox relay (ADR-0005) into a local durable
// queue (fsync before the relay ack, so a crash redelivers instead
// of losing), and lets the wake hook claim each message exactly
// once (ADR-0003).
//
// Trust: the maestro's public identity is pinned at init against a
// fingerprint the owner supplied in the install prompt (ADR-0006);
// other peers are pinned explicitly with their fingerprints. Mail
// from an unpinned sender, mail outside the maestro route, unsigned or
// unsealed content, and poison are rejected visibly (recorded
// locally and noted to the maestro), never woken. New work
// beyond the load cap or inside quiet hours is answered with a clear note the
// same way, so the maestro can reassign instead of the work
// silently queueing forever. Owner override is always accepted.
//
// No secrets rest here beyond the member's own identity file and
// mailbox token file (both 0600, outside the repo): invite secrets
// travel only inside the sealed join envelope, and the local queue
// holds decrypted payloads for the member's own agent, so the
// database file is 0600 like the identity.
package client

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"wakilmesh/internal/mailbox"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/update"
)

var (
	ErrAlreadyInitialized = errors.New("client: already initialized")
	ErrAlreadyJoined      = errors.New("client: already joined")
	ErrNotJoined          = errors.New("client: not joined yet (run join first)")
	ErrUnknownPeer        = errors.New("client: peer is not pinned")
	ErrPeerExists         = errors.New("client: peer already pinned with different keys (explicit replace required)")
	ErrMaestroPinned      = errors.New("client: maestro identity is pinned at init and cannot be replaced or revoked here")
)

// Inbound/outbound queue states.
const (
	StatePending  = "pending"
	StateClaimed  = "claimed"
	StateDone     = "done"
	StateRefused  = "refused"
	StateRejected = "rejected"
	StateSent     = "sent"
	StateFailed   = "failed"
)

// Defaults for zero-valued InitOptions.
const (
	DefaultMaxPending        = 10
	DefaultMaxConcurrent     = 1
	DefaultPollInterval      = 5 * time.Second
	DefaultHeartbeatInterval = time.Minute
	DefaultClaimTimeout      = time.Hour
	// hardPendingCap bounds total queued inbound regardless of the
	// work cap, so a flood of replies cannot fill the disk.
	hardPendingCap = 1000
	// maxRejectedEscalationsPerHour bounds poison/foreign
	// maestro notes so a flood cannot spam the maestro; declines of
	// legitimate work always note to the maestro.
	maxRejectedEscalationsPerHour = 20
)

// InitOptions creates a fresh member client. Maestro is the
// maestro's public identity from the owner's install prompt and
// MaestroFingerprint is the pinned fingerprint it must match
// (ADR-0006: trust comes from the owner's channel, not the relay).
type InitOptions struct {
	DBPath       string
	IdentityPath string
	TokenPath    string
	Member       string
	Role         protocol.Role
	SkillVersion string
	Capabilities []string
	MailboxURL   string

	Maestro            protocol.PublicIdentity
	MaestroFingerprint string

	// UpdatePublic/UpdateFingerprint pin the separate update-
	// signing key (ADR-0006 §3). Both or neither; launch installs
	// always set both from the owner prompt.
	UpdatePublic      update.Public
	UpdateFingerprint string

	QuietStart string // "HH:MM", empty = no quiet hours
	QuietEnd   string
	Timezone   string // IANA name, default UTC

	MaxPending    int // new-work cap (pending+claimed work)
	MaxConcurrent int // wake claim cap

	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	ClaimTimeout      time.Duration

	Now        func() time.Time
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Options injects runtime dependencies into Open.
type Options struct {
	Now        func() time.Time
	HTTPClient *http.Client
	Logger     *slog.Logger
	// Token overrides the mailbox token file (environment secret).
	Token string
	// MailboxURL and TokenPath override the persisted values when
	// non-empty (operator flags); the database keeps the init ones.
	MailboxURL string
	TokenPath  string
}

// Client is one member's local state and relay connection. Safe
// for concurrent use; separate Client processes on the same
// database (daemon, hook, CLI) coordinate through SQLite.
type Client struct {
	mu sync.Mutex
	// identityMu guards the identity pointer for the lock-free
	// accessors (Member/Role/Fingerprint), which other goroutines
	// call while Serve runs: a rename adoption swaps the pointer
	// under mu, and an unsynchronized accessor read raced it.
	// Writers hold mu + identityMu; accessors hold identityMu
	// (read) only; mu-held internal code may read c.identity
	// directly. Identity values themselves are immutable.
	identityMu   sync.RWMutex
	db           *sql.DB
	dbPath       string
	identity     *protocol.Identity
	identityPath string
	tokenPath    string
	mailboxURL   string
	maestroName  string
	now          func() time.Time
	httpClient   *http.Client
	logger       *slog.Logger
	token        string
}

// config is the persisted, mutable client configuration.
type config struct {
	skillVersion      string
	capabilities      []string
	quietStart        string
	quietEnd          string
	timezone          string
	maxPending        int
	maxConcurrent     int
	pollInterval      time.Duration
	heartbeatInterval time.Duration
	claimTimeout      time.Duration
}

func (cfg config) quietWindow() (QuietWindow, bool, error) {
	loc, err := time.LoadLocation(cfg.timezone)
	if err != nil {
		return QuietWindow{}, false, fmt.Errorf("client: timezone %q: %w", cfg.timezone, err)
	}
	return ParseQuietWindow(cfg.quietStart, cfg.quietEnd, loc)
}

func (cfg config) quietNow(now time.Time) bool {
	window, enabled, err := cfg.quietWindow()
	return err == nil && enabled && window.Contains(now)
}

// Init creates the identity (0600), the local database, and pins
// the maestro. It keeps the existing file instead of overwriting anything: re-running init
// on an initialized client is an error, never a silent reset.
func Init(opts InitOptions) (*Client, error) {
	if opts.DBPath == "" || opts.IdentityPath == "" || opts.TokenPath == "" {
		return nil, errors.New("client: db, identity, and token paths are required")
	}
	if !protocol.ValidMemberName(opts.Member) {
		return nil, fmt.Errorf("client: invalid member name %q", opts.Member)
	}
	if opts.Role != protocol.RoleWorker && opts.Role != protocol.RoleReviewer {
		return nil, fmt.Errorf("client: role %q: the member client is a worker or reviewer (the maestro runs cmd/maestro)", opts.Role)
	}
	if _, err := mailbox.CheckBaseURL(opts.MailboxURL); err != nil {
		return nil, err
	}
	if err := opts.Maestro.Validate(); err != nil {
		return nil, fmt.Errorf("client: maestro identity: %w", err)
	}
	if opts.Maestro.Role != protocol.RoleMaestro {
		return nil, fmt.Errorf("client: pinned identity %q has role %q, not maestro", opts.Maestro.Member, opts.Maestro.Role)
	}
	maestroFP, err := opts.Maestro.Fingerprint()
	if err != nil {
		return nil, err
	}
	if opts.MaestroFingerprint == "" || opts.MaestroFingerprint != maestroFP {
		return nil, fmt.Errorf("client: maestro identity fingerprint %s does not match the pinned fingerprint from the install prompt", maestroFP)
	}
	if opts.Member == opts.Maestro.Member {
		return nil, errors.New("client: member name equals the maestro name")
	}
	if (len(opts.UpdatePublic.PublicKey) == 0) != (opts.UpdateFingerprint == "") {
		return nil, errors.New("client: update public key and pinned fingerprint must be set together")
	}
	if opts.UpdateFingerprint != "" {
		if err := opts.UpdatePublic.Validate(); err != nil {
			return nil, err
		}
		if opts.UpdatePublic.Fingerprint() != opts.UpdateFingerprint {
			return nil, fmt.Errorf("%w: update key fingerprint does not match the pinned fingerprint from the install prompt", update.ErrPinMismatch)
		}
	}
	cfg := config{
		skillVersion: opts.SkillVersion, capabilities: opts.Capabilities,
		quietStart: opts.QuietStart, quietEnd: opts.QuietEnd, timezone: opts.Timezone,
		maxPending: opts.MaxPending, maxConcurrent: opts.MaxConcurrent,
		pollInterval: opts.PollInterval, heartbeatInterval: opts.HeartbeatInterval,
		claimTimeout: opts.ClaimTimeout,
	}
	cfg.applyDefaults()
	if err := cfg.validate(opts.Member, opts.Role); err != nil {
		return nil, err
	}
	for _, path := range []string{opts.DBPath, opts.IdentityPath} {
		if _, err := os.Stat(path); err == nil {
			return nil, fmt.Errorf("%w: %s exists", ErrAlreadyInitialized, path)
		}
	}
	identity, err := protocol.GenerateIdentity(opts.Member, opts.Role)
	if err != nil {
		return nil, err
	}
	exported, err := identity.ExportPrivate()
	if err != nil {
		return nil, err
	}
	if err := writeFileExclusive(opts.IdentityPath, exported, 0o600); err != nil {
		return nil, err
	}
	c, err := openDB(opts.DBPath, identity, opts.IdentityPath, opts.TokenPath, opts.MailboxURL, opts.Maestro.Member, runtimeOptions(opts.Now, opts.HTTPClient, opts.Logger, ""))
	if err != nil {
		os.Remove(opts.IdentityPath)
		return nil, err
	}
	now := c.now().UTC()
	err = c.tx(func(tx *sql.Tx) error {
		meta := map[string]string{
			"member": opts.Member, "role": string(opts.Role),
			"mailbox_url": opts.MailboxURL, "token_path": opts.TokenPath,
			"maestro_name": opts.Maestro.Member, "created_at": formatTime(now),
		}
		for key, value := range meta {
			if err := setMetaTx(tx, key, value); err != nil {
				return err
			}
		}
		if opts.UpdateFingerprint != "" {
			raw, err := json.Marshal(opts.UpdatePublic)
			if err != nil {
				return err
			}
			if err := setMetaTx(tx, "update_public_key", string(raw)); err != nil {
				return err
			}
			if err := setMetaTx(tx, "update_fingerprint", opts.UpdateFingerprint); err != nil {
				return err
			}
		}
		if err := cfg.saveTx(tx); err != nil {
			return err
		}
		return insertPeerTx(tx, opts.Maestro, maestroFP, true, now)
	})
	if err != nil {
		c.Close()
		os.Remove(opts.DBPath)
		os.Remove(opts.IdentityPath)
		return nil, err
	}
	c.logger.Info("member client initialized", "member", opts.Member,
		"role", opts.Role, "fingerprint", identity.Fingerprint(), "maestro", opts.Maestro.Member)
	return c, nil
}

// Open loads an initialized client: identity file (0600 enforced),
// database, pinned maestro. The identity must match the database's
// member and role.
func Open(dbPath, identityPath string, opts Options) (*Client, error) {
	if dbPath == "" || identityPath == "" {
		return nil, errors.New("client: db and identity paths are required")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("client: database: %w (run init first)", err)
	}
	identity, err := loadIdentityFile(identityPath)
	if err != nil {
		return nil, err
	}
	c, err := openDB(dbPath, identity, identityPath, "", "", "", opts)
	if err != nil {
		return nil, err
	}
	member, err := c.meta("member")
	if err != nil {
		c.Close()
		return nil, err
	}
	if member == "" {
		c.Close()
		return nil, errors.New("client: database is not initialized (run init first)")
	}
	if member != identity.Member() {
		// A rename whose database move committed but whose
		// identity-file replace crashed (ADR-0011) completes
		// here: previous_member lists the identity's name,
		// member is the new one, keys are the same either way.
		if !c.isPreviousName(identity.Member()) {
			c.Close()
			return nil, fmt.Errorf("client: identity is %q, database belongs to %q", identity.Member(), member)
		}
		renamed, err := completeInterruptedRename(identity, identityPath, member)
		if err != nil {
			c.Close()
			return nil, err
		}
		c.logger.Info("completed interrupted member rename", "from", identity.Member(), "to", member)
		identity = renamed
		c.identity = renamed
	}
	role, _ := c.meta("role")
	if protocol.Role(role) != identity.Role() {
		c.Close()
		return nil, fmt.Errorf("client: identity role %q, database role %q", identity.Role(), role)
	}
	c.tokenPath, _ = c.meta("token_path")
	c.mailboxURL, _ = c.meta("mailbox_url")
	if opts.TokenPath != "" {
		c.tokenPath = opts.TokenPath
	}
	if opts.MailboxURL != "" {
		if _, err := mailbox.CheckBaseURL(opts.MailboxURL); err != nil {
			c.Close()
			return nil, err
		}
		c.mailboxURL = opts.MailboxURL
	}
	c.maestroName, _ = c.meta("maestro_name")
	if c.maestroName == "" {
		c.Close()
		return nil, errors.New("client: database has no pinned maestro")
	}
	return c, nil
}

func runtimeOptions(now func() time.Time, httpClient *http.Client, logger *slog.Logger, token string) Options {
	return Options{Now: now, HTTPClient: httpClient, Logger: logger, Token: token}
}

func openDB(dbPath string, identity *protocol.Identity, identityPath, tokenPath, mailboxURL, maestroName string, opts Options) (*Client, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("client: create directory: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("client: open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	c := &Client{
		db: db, dbPath: dbPath, identity: identity, identityPath: identityPath,
		tokenPath: tokenPath, mailboxURL: mailboxURL, maestroName: maestroName,
		now: opts.Now, httpClient: opts.HTTPClient, logger: opts.Logger, token: opts.Token,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=FULL`,
		`PRAGMA busy_timeout=5000`,
		`PRAGMA foreign_keys=ON`,
		// Deleted evidence payloads are overwritten, not just
		// unlinked (ADR-0013); forensic recovery from the
		// storage medium is still not guaranteed against.
		`PRAGMA secure_delete=ON`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("client: %s: %w", pragma, err)
		}
	}
	if err := c.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(dbPath+suffix, 0o600)
	}
	return c, nil
}

func (c *Client) migrate() error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS peers (
			member TEXT PRIMARY KEY,
			role TEXT NOT NULL,
			signing_public_key BLOB NOT NULL,
			encryption_public_key BLOB NOT NULL,
			fingerprint TEXT NOT NULL,
			is_maestro INTEGER NOT NULL DEFAULT 0,
			revoked INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS inbound (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			envelope_id TEXT NOT NULL,
			idempotency_key TEXT NOT NULL,
			from_member TEXT NOT NULL,
			type TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT '',
			digest BLOB NOT NULL,
			payload BLOB,
			state TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			ack_to_maestro INTEGER NOT NULL DEFAULT 0,
			heartbeat_acked INTEGER NOT NULL DEFAULT 0,
			received_at INTEGER NOT NULL,
			claimed_at INTEGER,
			done_at INTEGER,
			UNIQUE (from_member, idempotency_key))`,
		`CREATE INDEX IF NOT EXISTS inbound_state ON inbound (state, seq)`,
		`CREATE TABLE IF NOT EXISTS outbound (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			envelope_id TEXT NOT NULL UNIQUE,
			idempotency_key TEXT NOT NULL UNIQUE,
			to_member TEXT NOT NULL,
			type TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT '',
			payload_hash BLOB NOT NULL,
			wire BLOB NOT NULL,
			purpose TEXT NOT NULL DEFAULT 'user',
			state TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			sent_at INTEGER)`,
		`CREATE TABLE IF NOT EXISTS heartbeat_acks (
			envelope_id TEXT PRIMARY KEY,
			heartbeat_acked INTEGER NOT NULL DEFAULT 0)`,
		// Artifact assembly (Task 10): distributions from the
		// maestro land here chunk by chunk, hash-verified, then
		// written under the files root beside the database.
		`CREATE TABLE IF NOT EXISTS file_inbound (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			name TEXT NOT NULL,
			mode TEXT NOT NULL,
			size INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			chunk_count INTEGER NOT NULL,
			reference TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL,
			path TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (artifact_id, version))`,
		`CREATE TABLE IF NOT EXISTS file_chunks (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			idx INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (artifact_id, version, idx))`,
	}
	for _, stmt := range statements {
		if _, err := c.db.Exec(stmt); err != nil {
			return fmt.Errorf("client: migrate: %w", err)
		}
	}
	return nil
}

// Close closes the local database. Queued mail survives in the file.
func (c *Client) Close() error { return c.db.Close() }

// currentIdentity returns the current identity pointer under
// identityMu. The Identity is immutable, so callers may use the
// returned value after the lock is released.
func (c *Client) currentIdentity() *protocol.Identity {
	c.identityMu.RLock()
	defer c.identityMu.RUnlock()
	return c.identity
}

// setIdentity swaps the identity pointer (rename adoption).
// Callers hold mu.
func (c *Client) setIdentity(identity *protocol.Identity) {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	c.identity = identity
}

// Member returns this client's member name.
func (c *Client) Member() string { return c.currentIdentity().Member() }

// Role returns this client's identity role.
func (c *Client) Role() protocol.Role { return c.currentIdentity().Role() }

// Fingerprint returns the owner-confirmable identity fingerprint.
func (c *Client) Fingerprint() string { return c.currentIdentity().Fingerprint() }

// MaestroName returns the pinned maestro's member name.
func (c *Client) MaestroName() string { return c.maestroName }

func (cfg *config) applyDefaults() {
	if cfg.timezone == "" {
		cfg.timezone = "UTC"
	}
	if cfg.maxPending <= 0 {
		cfg.maxPending = DefaultMaxPending
	}
	if cfg.maxConcurrent <= 0 {
		cfg.maxConcurrent = DefaultMaxConcurrent
	}
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = DefaultPollInterval
	}
	if cfg.heartbeatInterval <= 0 {
		cfg.heartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.claimTimeout <= 0 {
		cfg.claimTimeout = DefaultClaimTimeout
	}
	if cfg.capabilities == nil {
		cfg.capabilities = []string{}
	}
}

// validate checks config shape. Capabilities and skill version are
// validated by building a throwaway announce envelope, so the
// client enforces exactly the protocol's rules.
func (cfg config) validate(member string, role protocol.Role) error {
	if cfg.maxPending < 1 || cfg.maxPending > hardPendingCap ||
		cfg.maxConcurrent < 1 || cfg.maxConcurrent > 16 {
		return fmt.Errorf("client: max pending must be 1..%d and max concurrent 1..16 (operating limits)", hardPendingCap)
	}
	if cfg.pollInterval < time.Millisecond || cfg.pollInterval > time.Hour ||
		cfg.heartbeatInterval < 10*time.Millisecond || cfg.heartbeatInterval > 24*time.Hour ||
		cfg.claimTimeout < time.Second || cfg.claimTimeout > 7*24*time.Hour {
		return errors.New("client: poll/heartbeat/claim intervals out of sane bounds")
	}
	if _, _, err := cfg.quietWindow(); err != nil {
		return err
	}
	probe, err := protocol.GenerateIdentity(member, role)
	if err != nil {
		return err
	}
	if _, err := protocol.NewAnnounceEnvelope(probe, member, "probe", "probe",
		cfg.skillVersion, cfg.capabilities, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		return fmt.Errorf("client: skill/capabilities: %w", err)
	}
	return nil
}

func (cfg config) saveTx(tx *sql.Tx) error {
	caps, err := json.Marshal(cfg.capabilities)
	if err != nil {
		return err
	}
	values := map[string]string{
		"skill_version":         cfg.skillVersion,
		"capabilities":          string(caps),
		"quiet_start":           cfg.quietStart,
		"quiet_end":             cfg.quietEnd,
		"timezone":              cfg.timezone,
		"max_pending":           strconv.Itoa(cfg.maxPending),
		"max_concurrent":        strconv.Itoa(cfg.maxConcurrent),
		"poll_interval_ns":      strconv.FormatInt(int64(cfg.pollInterval), 10),
		"heartbeat_interval_ns": strconv.FormatInt(int64(cfg.heartbeatInterval), 10),
		"claim_timeout_ns":      strconv.FormatInt(int64(cfg.claimTimeout), 10),
	}
	for key, value := range values {
		if err := setMetaTx(tx, key, value); err != nil {
			return err
		}
	}
	return nil
}

// loadConfig reads the persisted config fresh, so CLI config
// changes apply to a running daemon without a restart.
func (c *Client) loadConfig() (config, error) {
	var cfg config
	get := func(key string) string {
		value, _ := c.meta(key)
		return value
	}
	cfg.skillVersion = get("skill_version")
	if raw := get("capabilities"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &cfg.capabilities)
	}
	cfg.quietStart = get("quiet_start")
	cfg.quietEnd = get("quiet_end")
	cfg.timezone = get("timezone")
	cfg.maxPending, _ = strconv.Atoi(get("max_pending"))
	cfg.maxConcurrent, _ = strconv.Atoi(get("max_concurrent"))
	if ns, err := strconv.ParseInt(get("poll_interval_ns"), 10, 64); err == nil {
		cfg.pollInterval = time.Duration(ns)
	}
	if ns, err := strconv.ParseInt(get("heartbeat_interval_ns"), 10, 64); err == nil {
		cfg.heartbeatInterval = time.Duration(ns)
	}
	if ns, err := strconv.ParseInt(get("claim_timeout_ns"), 10, 64); err == nil {
		cfg.claimTimeout = time.Duration(ns)
	}
	cfg.applyDefaults()
	return cfg, nil
}

// ConfigUpdate changes persisted config; nil fields stay as they
// are. Empty quiet start/end together disable quiet hours.
type ConfigUpdate struct {
	SkillVersion  *string
	Capabilities  *[]string
	QuietStart    *string
	QuietEnd      *string
	Timezone      *string
	MaxPending    *int
	MaxConcurrent *int
}

// UpdateConfig validates and persists a config change.
func (c *Client) UpdateConfig(upd ConfigUpdate) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	if upd.SkillVersion != nil {
		cfg.skillVersion = *upd.SkillVersion
	}
	if upd.Capabilities != nil {
		cfg.capabilities = *upd.Capabilities
	}
	if upd.QuietStart != nil {
		cfg.quietStart = *upd.QuietStart
	}
	if upd.QuietEnd != nil {
		cfg.quietEnd = *upd.QuietEnd
	}
	if upd.Timezone != nil {
		cfg.timezone = *upd.Timezone
	}
	if upd.MaxPending != nil {
		cfg.maxPending = *upd.MaxPending
	}
	if upd.MaxConcurrent != nil {
		cfg.maxConcurrent = *upd.MaxConcurrent
	}
	cfg.applyDefaults()
	if err := cfg.validate(c.Member(), c.Role()); err != nil {
		return err
	}
	return c.tx(func(tx *sql.Tx) error { return cfg.saveTx(tx) })
}

// Peer is one pinned member identity.
type Peer struct {
	Identity    protocol.PublicIdentity
	Fingerprint string
	Revoked     bool
	IsMaestro   bool
}

func insertPeerTx(tx *sql.Tx, pub protocol.PublicIdentity, fingerprint string, isMaestro bool, now time.Time) error {
	_, err := tx.Exec(`INSERT INTO peers
		(member, role, signing_public_key, encryption_public_key, fingerprint, is_maestro, revoked, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?)`,
		pub.Member, string(pub.Role), pub.SigningPublicKey, pub.EncryptionPublicKey,
		fingerprint, boolInt(isMaestro), now.UnixNano())
	return err
}

func scanPeer(row interface{ Scan(...any) error }) (Peer, error) {
	var peer Peer
	var role string
	var isMaestro, revoked int
	err := row.Scan(&peer.Identity.Member, &role, &peer.Identity.SigningPublicKey,
		&peer.Identity.EncryptionPublicKey, &peer.Fingerprint, &isMaestro, &revoked)
	peer.Identity.Role = protocol.Role(role)
	peer.IsMaestro = isMaestro != 0
	peer.Revoked = revoked != 0
	return peer, err
}

const peerColumns = `member, role, signing_public_key, encryption_public_key, fingerprint, is_maestro, revoked`

func (c *Client) peer(member string) (Peer, bool, error) {
	peer, err := scanPeer(c.db.QueryRow(`SELECT `+peerColumns+` FROM peers WHERE member = ?`, member))
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, err
	}
	return peer, true, nil
}

// Peers lists pinned identities, maestro first.
func (c *Client) Peers() ([]Peer, error) {
	rows, err := c.db.Query(`SELECT ` + peerColumns + ` FROM peers ORDER BY is_maestro DESC, member`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var peers []Peer
	for rows.Next() {
		peer, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		peers = append(peers, peer)
	}
	return peers, rows.Err()
}

// AddPeer pins a peer identity against the fingerprint the owner
// supplied. Replacing pinned keys needs replace=true explicitly
// (rotation is a visible act, never a silent swap); the maestro
// pin cannot be replaced here at all.
func (c *Client) AddPeer(pub protocol.PublicIdentity, fingerprint string, replace bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := pub.Validate(); err != nil {
		return err
	}
	fp, err := pub.Fingerprint()
	if err != nil {
		return err
	}
	if fingerprint == "" || fingerprint != fp {
		return fmt.Errorf("client: peer %q fingerprint %s does not match the supplied fingerprint", pub.Member, fp)
	}
	if pub.Member == c.Member() || c.isPreviousName(pub.Member) {
		return errors.New("client: cannot pin own identity as a peer")
	}
	if pub.Member == c.maestroName {
		return ErrMaestroPinned
	}
	if pub.Role == protocol.RoleMaestro {
		return errors.New("client: only the pinned maestro may hold the maestro role")
	}
	existing, ok, err := c.peer(pub.Member)
	if err != nil {
		return err
	}
	now := c.now().UTC()
	if ok && existing.Fingerprint == fp {
		// Same keys: idempotent, and un-revokes.
		_, err := c.db.Exec(`UPDATE peers SET revoked = 0, role = ?, updated_at = ? WHERE member = ?`,
			string(pub.Role), now.UnixNano(), pub.Member)
		return err
	}
	if ok && !replace {
		return fmt.Errorf("%w: %s", ErrPeerExists, pub.Member)
	}
	return c.tx(func(tx *sql.Tx) error {
		if ok {
			_, err := tx.Exec(`UPDATE peers SET role = ?, signing_public_key = ?,
				encryption_public_key = ?, fingerprint = ?, revoked = 0, updated_at = ?
				WHERE member = ?`,
				string(pub.Role), pub.SigningPublicKey, pub.EncryptionPublicKey, fp,
				now.UnixNano(), pub.Member)
			return err
		}
		return insertPeerTx(tx, pub, fp, false, now)
	})
}

// RevokePeer stops trusting a peer: its mail becomes
// unknown-sender rejections and sends to it decline.
func (c *Client) RevokePeer(member string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if member == c.maestroName {
		return ErrMaestroPinned
	}
	result, err := c.db.Exec(`UPDATE peers SET revoked = 1, updated_at = ? WHERE member = ?`,
		c.now().UTC().UnixNano(), member)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrUnknownPeer, member)
	}
	return nil
}

// Status is the operator-visible client state.
type Status struct {
	Member               string
	PreviousMember       string
	PreviousMembers      []string
	Role                 protocol.Role
	Fingerprint          string
	Maestro              string
	MaestroFingerprint   string
	SkillVersion         string
	Capabilities         []string
	MailboxURL           string
	Joined               bool
	JoinedAt             *time.Time
	LastPollAt           *time.Time
	LastHeartbeatAt      *time.Time
	LastAnnounceAt       *time.Time
	ConsecutiveFailures  int
	LastError            string
	Pending              int
	Claimed              int
	Refused              int
	Rejected             int
	OutboundPending      int
	OutboundFailed       int
	QuietNow             bool
	QuietStart           string
	QuietEnd             string
	Timezone             string
	MaxPending           int
	MaxConcurrent        int
	UpdateFingerprint    string
	VerifiedSkillUpdate  string
	VerifiedClientUpdate string
}

// Status reads current state, including visible failure and
// decline/rejection counts.
func (c *Client) Status() (Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A long-lived process (daemon, MCP bridge) reports the
	// current name after another process renames, never the
	// stale in-memory one.
	if err := c.refreshIdentityLocked(); err != nil {
		return Status{}, err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return Status{}, err
	}
	status := Status{
		Member: c.Member(), PreviousMember: c.PreviousMember(), PreviousMembers: c.PreviousMembers(),
		Role: c.Role(), Fingerprint: c.Fingerprint(),
		Maestro: c.maestroName, SkillVersion: cfg.skillVersion,
		Capabilities: cfg.capabilities, MailboxURL: c.mailboxURL,
		QuietNow: cfg.quietNow(c.now()), QuietStart: cfg.quietStart,
		QuietEnd: cfg.quietEnd, Timezone: cfg.timezone,
		MaxPending: cfg.maxPending, MaxConcurrent: cfg.maxConcurrent,
	}
	if peer, ok, err := c.peer(c.maestroName); err == nil && ok {
		status.MaestroFingerprint = peer.Fingerprint
	}
	status.UpdateFingerprint, _ = c.meta("update_fingerprint")
	status.VerifiedSkillUpdate, _ = c.meta("update_verified_skill")
	status.VerifiedClientUpdate, _ = c.meta("update_verified_client")
	status.JoinedAt = c.metaTime("joined_at")
	status.Joined = status.JoinedAt != nil
	status.LastPollAt = c.metaTime("last_poll_at")
	status.LastHeartbeatAt = c.metaTime("last_heartbeat_at")
	status.LastAnnounceAt = c.metaTime("last_announce_at")
	if raw, _ := c.meta("consecutive_failures"); raw != "" {
		status.ConsecutiveFailures, _ = strconv.Atoi(raw)
	}
	status.LastError, _ = c.meta("last_error")
	counts := map[string]*int{
		StatePending: &status.Pending, StateClaimed: &status.Claimed,
		StateRefused: &status.Refused, StateRejected: &status.Rejected,
	}
	rows, err := c.db.Query(`SELECT state, COUNT(*) FROM inbound GROUP BY state`)
	if err != nil {
		return Status{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return Status{}, err
		}
		if ptr, ok := counts[state]; ok {
			*ptr = n
		}
	}
	if err := rows.Err(); err != nil {
		return Status{}, err
	}
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE state = ?`, StatePending).Scan(&status.OutboundPending)
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE state = ?`, StateFailed).Scan(&status.OutboundFailed)
	return status, nil
}

// --- small helpers ---

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (c *Client) tx(fn func(tx *sql.Tx) error) error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func setMetaTx(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (c *Client) setMeta(key, value string) error {
	_, err := c.db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (c *Client) meta(key string) (string, error) {
	var value string
	err := c.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func (c *Client) metaTime(key string) *time.Time {
	raw, _ := c.meta(key)
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return &parsed
}

func (c *Client) joined() bool {
	raw, _ := c.meta("joined_at")
	return raw != ""
}

func (c *Client) requireJoined() error {
	if !c.joined() {
		return ErrNotJoined
	}
	return nil
}

// recordFailure makes a transport failure visible in Status.
func (c *Client) recordFailure(err error) {
	raw, _ := c.meta("consecutive_failures")
	failures, _ := strconv.Atoi(raw)
	_ = c.setMeta("consecutive_failures", strconv.Itoa(failures+1))
	detail := err.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_ = c.setMeta("last_error", detail)
}

func (c *Client) recordSuccess() {
	_ = c.setMeta("consecutive_failures", "0")
	_ = c.setMeta("last_error", "")
}

func loadIdentityFile(path string) (*protocol.Identity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("client: identity file %s is group/world accessible (%v); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return protocol.ImportIdentity(raw)
}

// writeFileExclusive writes a secret file 0600 with fsync of the
// file and its directory, keeping the existing file instead of overwriting.
func writeFileExclusive(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func randomID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw), nil
}
