package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/evidence"
	"wakilmesh/internal/protocol"
)

// --- Invites (hash-only, one-time) ---

// issueInviteTx creates a one-time join invite bound to a member
// name and role inside a transaction, revoking any previous live
// invite for that member. Inviting is a sensitive action
// (ADR-0006): the only path here is IssueApprovedInvite spending
// a recorded owner approval. The secret is returned exactly once
// for the owner to hand over; only its SHA-256 hash is stored and
// the audit entry carries no secret.
func issueInviteTx(tx *sql.Tx, member string, role protocol.Role, ttl time.Duration, instant bool, actor string, now time.Time) (protocol.IssuedInvite, error) {
	// A reserved renamed-away name cannot be invited until the
	// owner releases it (ADR-0011); re-checked here because an
	// alias may have appeared after the approval was requested.
	if err := guardReservedNameTx(tx, member); err != nil {
		return protocol.IssuedInvite{}, &rejection{err}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return protocol.IssuedInvite{}, fmt.Errorf("store: generate invite secret: %w", err)
	}
	secret := "mbr_invite_" + base64.RawURLEncoding.EncodeToString(raw)
	expiresAt := now.UTC().Add(ttl)
	if _, err := tx.Exec(
		`UPDATE invites SET revoked = 1
		 WHERE member = ? AND consumed_at IS NULL AND revoked = 0`, member); err != nil {
		return protocol.IssuedInvite{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO invites (hash, member, role, expires_at, instant) VALUES (?, ?, ?, ?, ?)`,
		protocol.HashInviteSecret(secret), member, role, nanos(expiresAt), boolInt(instant)); err != nil {
		return protocol.IssuedInvite{}, err
	}
	if _, err := appendAuditTx(tx, actor, "invite.issued", member,
		map[string]any{"role": string(role), "instant": instant,
			"expires_at": expiresAt.Format(time.RFC3339)}, now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	return protocol.IssuedInvite{
		Secret: secret, Member: member, Role: role, ExpiresAt: expiresAt,
	}, nil
}

// RedeemInvite consumes an invite secret atomically: concurrent
// redemptions succeed exactly once, reuse/expiry/revocation are
// not accepted, and every outcome is audited by reason class only — the
// secret itself never reaches the log.
func (s *Store) RedeemInvite(secret string, now time.Time) (protocol.InviteClaim, error) {
	if secret == "" {
		return protocol.InviteClaim{}, protocol.ErrInviteInvalid
	}
	if err := requireNow(now); err != nil {
		return protocol.InviteClaim{}, err
	}
	var claim protocol.InviteClaim
	err := s.withTxAudited(func(tx *sql.Tx) error {
		hash := protocol.HashInviteSecret(secret)
		var member string
		var role protocol.Role
		var expiresAt int64
		var consumedAt sql.NullInt64
		var revoked int
		err := tx.QueryRow(
			`SELECT member, role, expires_at, consumed_at, revoked
			 FROM invites WHERE hash = ?`, hash).
			Scan(&member, &role, &expiresAt, &consumedAt, &revoked)
		reject := func(reason string, sentinel error) error {
			if _, err := appendAuditTx(tx, "maestro", "invite.rejected", memberOrUnknown(member),
				map[string]any{"reason": reason}, now); err != nil {
				return err
			}
			return &rejection{sentinel}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return reject("invalid", protocol.ErrInviteInvalid)
		}
		if err != nil {
			return err
		}
		switch {
		case revoked != 0:
			return reject("revoked", protocol.ErrInviteRevoked)
		case consumedAt.Valid:
			return reject("used", protocol.ErrInviteUsed)
		case !now.UTC().Before(fromNanos(expiresAt)):
			return reject("expired", protocol.ErrInviteExpired)
		}
		res, err := tx.Exec(
			`UPDATE invites SET consumed_at = ?
			 WHERE hash = ? AND consumed_at IS NULL AND revoked = 0`,
			nanos(now), hash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return reject("used", protocol.ErrInviteUsed)
		}
		claim = protocol.InviteClaim{
			Member: member, Role: role, ExpiresAt: fromNanos(expiresAt),
		}
		_, err = appendAuditTx(tx, "maestro", "invite.redeemed", member,
			map[string]any{"role": string(role)}, now)
		return err
	})
	return claim, err
}

func memberOrUnknown(member string) string {
	if member == "" {
		return "unknown"
	}
	return member
}

// RevokeInvite revokes the member's live invite, if any. The
// reason is required and audited with the revocation, like
// RevokeMember: an unexplained revocation is not a record the
// owner can act on later.
func (s *Store) RevokeInvite(member, actor, reason string, now time.Time) (bool, error) {
	if strings.TrimSpace(reason) == "" {
		return false, errors.New("store: invite revocation requires a reason")
	}
	if len(reason) > 512 {
		return false, errors.New("store: invite revocation reason too long")
	}
	revoked := false
	err := s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE invites SET revoked = 1
			 WHERE member = ? AND consumed_at IS NULL AND revoked = 0`, member)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		revoked = n > 0
		if !revoked {
			return nil
		}
		_, err = appendAuditTx(tx, actor, "invite.revoked", member,
			map[string]any{"reason": reason}, now)
		return err
	})
	return revoked, err
}

// ExpectInstantFingerprint records, on the member's live instant
// invite, the fingerprint the member reported in its own reply in
// the owner's chat (ADR-0015). Recorded before joining, it is the
// expectation the join announcement must match for auto-confirm.
// Refused visibly when no live instant invite exists or it already
// expired; audited either way by class.
func (s *Store) ExpectInstantFingerprint(member, fingerprint, actor string, now time.Time) error {
	if err := requireNow(now); err != nil {
		return err
	}
	normalized := NormalizeFingerprint(fingerprint)
	if len(normalized) != 64 {
		return errors.New("store: expected fingerprint must be 64 hex characters (16 groups of 4)")
	}
	for _, c := range normalized {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
			return errors.New("store: expected fingerprint must be hexadecimal")
		}
	}
	return s.withTxAudited(func(tx *sql.Tx) error {
		var expiresAt int64
		err := tx.QueryRow(
			`SELECT expires_at FROM invites
			 WHERE member = ? AND instant = 1 AND consumed_at IS NULL AND revoked = 0
			 ORDER BY expires_at DESC LIMIT 1`, member).Scan(&expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			if _, aerr := appendAuditTx(tx, actor, "invite.expect_rejected", member,
				map[string]any{"reason": "no_live_instant_invite"}, now); aerr != nil {
				return aerr
			}
			return &rejection{fmt.Errorf("%w: no live instant invite for %s", ErrJoinRejected, member)}
		}
		if err != nil {
			return err
		}
		if !now.UTC().Before(fromNanos(expiresAt)) {
			if _, aerr := appendAuditTx(tx, actor, "invite.expect_rejected", member,
				map[string]any{"reason": "invite_expired"}, now); aerr != nil {
				return aerr
			}
			return &rejection{protocol.ErrInviteExpired}
		}
		if _, err := tx.Exec(
			`UPDATE invites SET expected_fingerprint = ?
			 WHERE member = ? AND instant = 1 AND consumed_at IS NULL AND revoked = 0`,
			normalized, member); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "invite.expected_fingerprint_recorded", member,
			map[string]any{"fingerprint": normalized}, now)
		return err
	})
}

// --- Durable queue + dedup ---

// Queue statuses: queued (durable, not yet relayed to the mailbox),
// forwarded (relayed, awaiting recipient ack), local (addressed to
// the maestro itself, awaiting the maestro agent's ack), failed
// (permanent relay failure: terminal, never retried, still visible
// in PendingFor with its error until the recipient acks it), acked.
const (
	QueueQueued    = "queued"
	QueueForwarded = "forwarded"
	QueueLocal     = "local"
	QueueFailed    = "failed"
	QueueAcked     = "acked"
)

// QueueItem is one durable queued envelope in delivery order.
type QueueItem struct {
	Seq      int64
	Envelope protocol.Envelope
	Wire     []byte
	// FromMember/ToMember are the routing columns: the current
	// roster names, which differ from Envelope.From/To when the
	// envelope was signed/sealed under a since-renamed name
	// (ADR-0011). Forwarding addresses ToMember; the wire itself
	// is never rewritten.
	FromMember  string
	ToMember    string
	Status      string
	EnqueuedAt  time.Time
	ForwardedAt *time.Time
	AckedAt     *time.Time
	Attempts    int
	LastError   string
}

// AcceptResult reports an accepted envelope: Duplicate means the
// identical delivery was already recorded and must not execute or
// queue again.
type AcceptResult struct {
	Duplicate bool
	QueueSeq  int64
	// TaskOutcome is set when a task lifecycle event was applied
	// in the accept transaction (AcceptOptions.TaskEvent).
	TaskOutcome *TaskOutcome
	// FileOutcome is set when a file manifest/chunk was applied
	// in the accept transaction (AcceptOptions.FileEvent).
	FileOutcome *FileOutcome
	// EffectOutcome is set when an effect proposal/confirmation
	// was decided in the accept transaction
	// (AcceptOptions.EffectEvent).
	EffectOutcome *EffectOutcome
}

func messageDetail(env protocol.Envelope) map[string]any {
	return map[string]any{
		"id": env.ID, "from": env.From, "to": env.To,
		"type": string(env.Type), "task_id": env.TaskID,
		"scope": string(env.Scope), "encrypted": env.Encrypted,
	}
}

// AcceptOptions carries the RoMem-lite side effects the maestro
// read out of a local result/verdict payload, to be recorded in
// the accept transaction itself: Citations become memory.cited
// traces, CitationInvalid becomes one memory.citation_invalid
// audit. They are mutually exclusive (a malformed list records no
// citation). Recording them here, after signature verification
// and dedup, is what makes them exactly-once: an unauthenticated
// or duplicate delivery records neither, and a failure anywhere
// in the transaction rolls the acceptance back with them, so
// redelivery retries the whole unit instead of finding a burned
// idempotency key with its traces lost.
type AcceptOptions struct {
	Citations       []string
	CitationInvalid bool
	// TaskEvent is the parsed task lifecycle content of an
	// accept/progress/result envelope addressed to the maestro.
	// It is applied in this transaction, after authentication and
	// dedup, for the same reason citations are: exactly once, and
	// a failure rolls the acceptance back so redelivery redoes
	// the whole unit instead of finding a burned idempotency key
	// with its transition lost.
	TaskEvent *TaskEvent
	// FileEvent is the parsed file.manifest/file.chunk content of
	// an envelope addressed to the maestro, applied in this
	// transaction for the same exactly-once reason: a version is
	// allocated and a chunk stored only for an authenticated,
	// non-duplicate envelope, and a failure rolls the acceptance
	// back so redelivery redoes the whole unit.
	FileEvent *FileEvent
	// EffectEvent is the parsed effect.propose/effect.confirm
	// content of an envelope addressed to the maestro, decided
	// and recorded in this transaction for the same exactly-once
	// reason (ADR-0009).
	EffectEvent *EffectEvent
	// EvidenceDeleted is the parsed evidence.deleted
	// acknowledgement addressed to the maestro, recorded in
	// this transaction for the same exactly-once reason
	// (ADR-0013).
	EvidenceDeleted *evidence.Deleted
}

// AcceptEnvelope is AcceptEnvelopeWithOptions with no side effects.
func (s *Store) AcceptEnvelope(env protocol.Envelope, wire []byte, queue, relay bool, now time.Time) (AcceptResult, error) {
	return s.AcceptEnvelopeWithOptions(env, wire, queue, relay, AcceptOptions{}, now)
}

// AcceptEnvelopeWithOptions is the inbound gate and the durable
// enqueue in one transaction: sender must be registered, unrevoked,
// and correctly signed (owner.override only from the maestro role);
// recipient must be a live roster member; idempotency dedup
// distinguishes an identical redelivery (Duplicate) from key reuse
// with different content (conflict). Rejected mail is audited and
// never burns an idempotency key. When queue is set the envelope is
// durably queued for its recipient before this returns — a crash
// after acceptance loses nothing — with relay marking whether it
// still needs forwarding through the mailbox (false for the
// maestro's own inbox). Payload content is never audited, only
// metadata.
func (s *Store) AcceptEnvelopeWithOptions(env protocol.Envelope, wire []byte, queue, relay bool, opts AcceptOptions, now time.Time) (AcceptResult, error) {
	if err := requireNow(now); err != nil {
		return AcceptResult{}, err
	}
	if len(wire) == 0 || len(wire) > protocol.MaxEnvelopeBytes {
		return AcceptResult{}, fmt.Errorf("store: wire form %d bytes out of bounds", len(wire))
	}
	if opts.CitationInvalid && len(opts.Citations) > 0 {
		return AcceptResult{}, fmt.Errorf("store: citation_invalid with citations is contradictory")
	}
	for _, ref := range opts.Citations {
		if ref == "" {
			return AcceptResult{}, fmt.Errorf("store: citation needs a cited answer id")
		}
	}
	var result AcceptResult
	err := s.withTxAudited(func(tx *sql.Tx) error {
		reject := func(reason string, sentinel error) error {
			detail := messageDetail(env)
			detail["reason"] = reason
			if _, err := appendAuditTx(tx, "maestro", "message.rejected",
				memberOrUnknown(env.From), detail, now); err != nil {
				return err
			}
			return &rejection{sentinel}
		}
		// Rename aliases (ADR-0011): an envelope signed/sealed
		// under a since-renamed name still verifies against the
		// same keys and routes to the current name. Verification
		// uses the identity expressed under the envelope's own
		// From (the signature binds it); everything recorded —
		// dedup, audit, traces, task/file/effect events, queue
		// routing columns — uses the normalized current names,
		// with the alias names kept in the audit detail. The
		// stored wire bytes are the original, never rewritten.
		senderName, _, err := resolveNameTx(tx, env.From)
		if err != nil {
			return err
		}
		sender, ok, err := getMemberTx(tx, senderName)
		if err != nil {
			return err
		}
		if !ok {
			return reject("unknown_sender", fmt.Errorf("%w: %s", protocol.ErrUnknownMember, env.From))
		}
		if sender.Revoked {
			return reject("revoked_sender", fmt.Errorf("%w: %s", protocol.ErrRevokedMember, env.From))
		}
		if env.Type == protocol.MessageOwnerOverride && sender.CurrentRole != protocol.RoleMaestro {
			return reject("override_not_maestro",
				fmt.Errorf("store: owner.override from non-maestro %q refused", env.From))
		}
		senderPub := sender.PublicIdentity()
		senderPub.Member = env.From
		if err := env.Verify(senderPub); err != nil {
			return reject("bad_signature", err)
		}
		recipientName, _, err := resolveNameTx(tx, env.To)
		if err != nil {
			return err
		}
		recipient, ok, err := getMemberTx(tx, recipientName)
		if err != nil {
			return err
		}
		if !ok {
			return reject("unknown_recipient",
				fmt.Errorf("%w: recipient %s", protocol.ErrUnknownMember, env.To))
		}
		if recipient.Revoked {
			return reject("revoked_recipient",
				fmt.Errorf("%w: recipient %s", protocol.ErrRevokedMember, env.To))
		}
		normalized := env
		normalized.From = senderName
		normalized.To = recipientName
		detail := func() map[string]any {
			d := messageDetail(normalized)
			if env.From != senderName {
				d["alias_from"] = env.From
			}
			if env.To != recipientName {
				d["alias_to"] = env.To
			}
			return d
		}
		wireHash := sha256.Sum256(wire)
		var seenHash []byte
		var seenID string
		err = tx.QueryRow(
			`SELECT envelope_id, wire_hash FROM dedup
			 WHERE from_member = ? AND idempotency_key = ?`,
			normalized.From, env.IdempotencyKey).Scan(&seenID, &seenHash)
		if err == nil {
			if bytes.Equal(seenHash, wireHash[:]) {
				if _, err := appendAuditTx(tx, "maestro", "message.duplicate",
					normalized.From, detail(), now); err != nil {
					return err
				}
				result.Duplicate = true
				return nil
			}
			return reject("idempotency_conflict", protocol.ErrIdempotencyConflict)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Same envelope ID under a different idempotency key would
		// collide in the mailbox relay, which dedups by ID.
		var idCount int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM dedup WHERE from_member = ? AND envelope_id = ?`,
			normalized.From, env.ID).Scan(&idCount); err != nil {
			return err
		}
		if idCount > 0 {
			return reject("envelope_id_conflict", protocol.ErrIdempotencyConflict)
		}
		// Operating limit (Task 13): a full recipient queue does not accept
		// new mail visibly instead of growing without bound.
		// Duplicates above still report duplicate, and
		// owner.override always passes — stopping work must never
		// be blocked by the queue it is stopping.
		if queue && env.Type != protocol.MessageOwnerOverride {
			limits, err := limitsTx(tx)
			if err != nil {
				return err
			}
			depth, err := countTx(tx,
				`SELECT COUNT(*) FROM queue WHERE to_member = ? AND acked_at IS NULL`, normalized.To)
			if err != nil {
				return err
			}
			if depth >= limits.MaxQueuedPerMember {
				return reject("queue_quota", fmt.Errorf("%w: max_queued_per_member cap %d for %s",
					ErrQuotaExceeded, limits.MaxQueuedPerMember, normalized.To))
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO dedup (from_member, idempotency_key, envelope_id, wire_hash, seen_at)
			 VALUES (?, ?, ?, ?, ?)`,
			normalized.From, env.IdempotencyKey, env.ID, wireHash[:], nanos(now)); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, normalized.From, "message.received", normalized.To,
			detail(), now); err != nil {
			return err
		}
		// RoMem-lite collaboration trace, same transaction:
		// memory exchanges and handoff/review edges, metadata
		// only (see traces.go).
		if err := insertTraceTx(tx, normalized, now); err != nil {
			return err
		}
		// Citation side effects, same transaction and only past
		// this point: the sender is authenticated and this is
		// not a duplicate, so the traces/audit are attributed
		// truthfully and recorded exactly once (see
		// AcceptOptions). Any failure rolls the acceptance
		// back too; redelivery then redoes the whole unit.
		for _, ref := range opts.Citations {
			if err := insertCitationTx(tx, normalized, ref, now); err != nil {
				return err
			}
		}
		if opts.CitationInvalid {
			if _, err := appendAuditTx(tx, normalized.From, "memory.citation_invalid", env.ID,
				map[string]any{"type": string(env.Type), "task_id": env.TaskID}, now); err != nil {
				return err
			}
		}
		if opts.TaskEvent != nil {
			outcome, err := applyTaskEventTx(tx, normalized, *opts.TaskEvent, now)
			if err != nil {
				return err
			}
			result.TaskOutcome = &outcome
		}
		if opts.FileEvent != nil {
			outcome, err := applyFileEventTx(tx, normalized, *opts.FileEvent, now)
			if err != nil {
				return err
			}
			result.FileOutcome = &outcome
		}
		if opts.EffectEvent != nil {
			outcome, err := applyEffectEventTx(tx, normalized, *opts.EffectEvent, now)
			if err != nil {
				return err
			}
			result.EffectOutcome = &outcome
		}
		if opts.EvidenceDeleted != nil {
			if err := recordEvidenceDeletedTx(tx, normalized.From, *opts.EvidenceDeleted, now); err != nil {
				return err
			}
		}
		if queue {
			status := QueueLocal
			if relay {
				status = QueueQueued
			}
			res, err := tx.Exec(
				`INSERT INTO queue (envelope_id, from_member, to_member, type, task_id, wire, status, enqueued_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				env.ID, normalized.From, normalized.To, string(env.Type), env.TaskID, wire, status, nanos(now))
			if err != nil {
				return err
			}
			result.QueueSeq, err = res.LastInsertId()
			if err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

// DedupRecord is what the dedup table remembers about one accepted
// (sender, idempotency key): the envelope ID it was accepted under,
// and the queued item while that item still exists. Item is nil
// after queue retention deletes the acked item; the dedup record
// itself is what keeps a late retry from queueing a second copy.
type DedupRecord struct {
	EnvelopeID string
	Item       *QueueItem
}

// LookupDedup reports the record for (from, idempotencyKey), if any.
// Maestro-originated retries check this before sealing: a re-sealed
// retry never matches the original wire hash, so AcceptEnvelope
// alone would report a conflict instead of a duplicate.
func (s *Store) LookupDedup(from, idempotencyKey string) (DedupRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var record DedupRecord
	err := s.db.QueryRow(
		`SELECT envelope_id FROM dedup
		 WHERE from_member = ? AND idempotency_key = ?`,
		from, idempotencyKey).Scan(&record.EnvelopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return DedupRecord{}, false, nil
	}
	if err != nil {
		return DedupRecord{}, false, err
	}
	item, err := scanQueueItem(s.db.QueryRow(
		`SELECT `+queueColumns+` FROM queue
		 WHERE from_member = ? AND envelope_id = ?`, from, record.EnvelopeID))
	if errors.Is(err, sql.ErrNoRows) {
		return record, true, nil
	}
	if err != nil {
		return DedupRecord{}, false, err
	}
	record.Item = &item
	return record, true, nil
}

// RecordDuplicate audits a retry that dedup absorbed without
// queueing a second copy, mirroring the message.duplicate entry
// AcceptEnvelope writes for an identical redelivery. Metadata only,
// never payload.
func (s *Store) RecordDuplicate(env protocol.Envelope, now time.Time) error {
	_, err := s.AppendAudit(env.From, "message.duplicate", env.From,
		messageDetail(env), now)
	return err
}

// RecordIdempotencyConflict audits a caller-keyed retry whose key
// was first used with different content, mirroring the
// message.rejected entry AcceptEnvelope writes for the same
// condition on the inbound path. Metadata only, never payload.
func (s *Store) RecordIdempotencyConflict(env protocol.Envelope, now time.Time) error {
	detail := messageDetail(env)
	detail["reason"] = "idempotency_conflict"
	_, err := s.AppendAudit("maestro", "message.rejected", env.From, detail, now)
	return err
}

// RejectUndecodable audits mail that could not even be decoded or
// whose claimed sender does not match the transport sender, so
// foreign traffic is visible without trusting its contents. Claimed
// strings are capped; nothing from the body is recorded.
func (s *Store) RejectUndecodable(claimedFrom, reason string, now time.Time) error {
	if len(claimedFrom) > 128 {
		claimedFrom = claimedFrom[:128]
	}
	if len(reason) > 256 {
		reason = reason[:256]
	}
	_, err := s.AppendAudit("maestro", "message.rejected", memberOrUnknown(claimedFrom),
		map[string]any{"reason": reason}, now)
	return err
}

func scanQueueItem(rows interface{ Scan(...any) error }) (QueueItem, error) {
	var item QueueItem
	var enqueued int64
	var forwarded, acked sql.NullInt64
	if err := rows.Scan(&item.Seq, &item.Wire, &item.FromMember, &item.ToMember,
		&item.Status, &enqueued,
		&forwarded, &acked, &item.Attempts, &item.LastError); err != nil {
		return QueueItem{}, err
	}
	env, err := protocol.Decode(item.Wire)
	if err != nil {
		return QueueItem{}, fmt.Errorf("store: queued envelope %d undecodable: %w", item.Seq, err)
	}
	item.Envelope = env
	item.EnqueuedAt = fromNanos(enqueued)
	item.ForwardedAt = nullNanos(forwarded)
	item.AckedAt = nullNanos(acked)
	return item, nil
}

const queueColumns = `seq, wire, from_member, to_member, status, enqueued_at, forwarded_at, acked_at, attempts, last_error`

func (s *Store) queueQuery(query string, args ...any) ([]QueueItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QueueItem
	for rows.Next() {
		item, err := scanQueueItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// QueueItemByEnvelope returns one queued envelope by sender and
// envelope ID, acked or not, while the queue record still exists.
// The review loop uses it to re-read a sealed result/verdict the
// maestro is entitled to open (manual dispatch after a restart,
// repair findings) without storing plaintext in the review record.
func (s *Store) QueueItemByEnvelope(from, envelopeID string) (QueueItem, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, err := scanQueueItem(s.db.QueryRow(
		`SELECT `+queueColumns+` FROM queue
		 WHERE from_member = ? AND envelope_id = ? ORDER BY seq LIMIT 1`,
		from, envelopeID))
	if errors.Is(err, sql.ErrNoRows) {
		return QueueItem{}, false, nil
	}
	if err != nil {
		return QueueItem{}, false, err
	}
	return item, true, nil
}

// PendingFor returns the member's unacknowledged queue in order,
// terminally failed items included: failed mail stays visible here
// (status and last error) until the recipient acks it, so a
// permanent relay failure is never silently dropped.
func (s *Store) PendingFor(member string, limit int) ([]QueueItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue
		 WHERE to_member = ? AND acked_at IS NULL ORDER BY seq LIMIT ?`,
		member, limit)
}

// LocalPendingFor returns the member's unacknowledged local mail
// only, filtered in SQL so other statuses never consume the window.
func (s *Store) LocalPendingFor(member string, limit int) ([]QueueItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue
		 WHERE to_member = ? AND status = ? AND acked_at IS NULL
		 ORDER BY seq LIMIT ?`,
		member, QueueLocal, limit)
}

// RedeliverableFor returns the member's unacknowledged mail that
// reconnect redelivery must offer again: queued or already
// forwarded items only. Local mail never relays and failed mail is
// terminal, and neither may occupy the redelivery window ahead of
// deliverable mail behind it.
func (s *Store) RedeliverableFor(member string, limit int) ([]QueueItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue
		 WHERE to_member = ? AND acked_at IS NULL AND status IN (?, ?)
		 ORDER BY seq LIMIT ?`,
		member, QueueQueued, QueueForwarded, limit)
}

// Unforwarded returns queued mail not yet relayed to the mailbox,
// oldest first, across recipients.
func (s *Store) Unforwarded(limit int) ([]QueueItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue
		 WHERE status = ? AND acked_at IS NULL ORDER BY seq LIMIT ?`,
		QueueQueued, limit)
}

// MarkForwarded records a successful mailbox relay. The item stays
// pending until the recipient acks; forwarding again after a crash
// is safe because the mailbox dedups by message ID. A terminally
// failed or already acked item is never resurrected or re-audited
// by a stale forwarding pass.
func (s *Store) MarkForwarded(seq int64, now time.Time) error {
	return s.withTx(func(tx *sql.Tx) error {
		var envelopeID, to, status string
		var ackedAt sql.NullInt64
		err := tx.QueryRow(
			`SELECT envelope_id, to_member, status, acked_at FROM queue WHERE seq = ?`, seq).
			Scan(&envelopeID, &to, &status, &ackedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: queue item %d not found", seq)
		}
		if err != nil {
			return err
		}
		if ackedAt.Valid || status == QueueFailed {
			return nil
		}
		if _, err := tx.Exec(
			`UPDATE queue SET status = ?, forwarded_at = COALESCE(forwarded_at, ?),
				attempts = attempts + 1, last_error = ''
			 WHERE seq = ? AND acked_at IS NULL AND status != ?`,
			QueueForwarded, nanos(now), seq, QueueFailed); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, "maestro", "message.forwarded", to,
			map[string]any{"id": envelopeID}, now)
		return err
	})
}

// MarkForwardFailed records a permanent relay failure (oversize,
// ID conflict, invalid mailbox shape): the item moves to the
// terminal failed state — excluded from Unforwarded and
// RedeliverableFor, never retried or re-audited — while staying
// visible in PendingFor with its error until the recipient acks
// it. The transition is audited exactly once; marking an already
// failed or acked item is a no-op. Transient failures never come
// here: they leave the item queued for the next pass.
func (s *Store) MarkForwardFailed(seq int64, errText string, now time.Time) error {
	if len(errText) > 512 {
		errText = errText[:512]
	}
	return s.withTx(func(tx *sql.Tx) error {
		var envelopeID, to, status string
		var ackedAt sql.NullInt64
		err := tx.QueryRow(
			`SELECT envelope_id, to_member, status, acked_at FROM queue WHERE seq = ?`, seq).
			Scan(&envelopeID, &to, &status, &ackedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: queue item %d not found", seq)
		}
		if err != nil {
			return err
		}
		if ackedAt.Valid || status == QueueFailed {
			return nil
		}
		if _, err := tx.Exec(
			`UPDATE queue SET status = ?, attempts = attempts + 1, last_error = ?
			 WHERE seq = ? AND acked_at IS NULL AND status != ?`,
			QueueFailed, errText, seq, QueueFailed); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, "maestro", "message.forward_failed", to,
			map[string]any{"id": envelopeID, "error": errText}, now)
		return err
	})
}

// AckQueue acknowledges the member's own queued envelopes by ID
// (recipient heartbeat acks, or the maestro agent draining its
// inbox). Another member's mail cannot be acked. Returns how many
// were newly acked. The audit detail carries the count and a hash
// of the newly acked IDs, never the ID list itself: a heartbeat may
// ack 500 envelopes, and listing them would exceed the audit detail
// cap and roll the whole ack back, wedging the poll on that
// heartbeat forever.
func (s *Store) AckQueue(member string, envelopeIDs []string, now time.Time) (int, error) {
	if len(envelopeIDs) == 0 {
		return 0, nil
	}
	acked := 0
	err := s.withTx(func(tx *sql.Tx) error {
		var newlyAcked []string
		for _, id := range envelopeIDs {
			res, err := tx.Exec(
				`UPDATE queue SET status = ?, acked_at = ?
				 WHERE to_member = ? AND envelope_id = ? AND acked_at IS NULL`,
				QueueAcked, nanos(now), member, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				acked += int(n)
				newlyAcked = append(newlyAcked, id)
			}
		}
		if acked == 0 {
			return nil
		}
		_, err := appendAuditTx(tx, member, "queue.acked", member,
			map[string]any{"count": acked, "ids_sha256": ackedIDsHash(newlyAcked)}, now)
		return err
	})
	return acked, err
}

// ackedIDsHash hashes acked envelope IDs in order, length-prefixed
// under a domain separator, so the audit entry commits to exactly
// which envelopes were acked without listing them.
func ackedIDsHash(ids []string) string {
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/queue-acked/v1\n"))
	var lenBuf [8]byte
	for _, id := range ids {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(id)))
		h.Write(lenBuf[:])
		h.Write([]byte(id))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// QueueDepths returns unacknowledged counts per recipient and total,
// for queue-depth alerting. Terminally failed mail counts until
// acked: it is undelivered mail the owner must see, not depth that
// silently disappears.
func (s *Store) QueueDepths() (map[string]int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT to_member, COUNT(*) FROM queue WHERE acked_at IS NULL GROUP BY to_member`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	depths := make(map[string]int)
	total := 0
	for rows.Next() {
		var member string
		var count int
		if err := rows.Scan(&member, &count); err != nil {
			return nil, 0, err
		}
		depths[member] = count
		total += count
	}
	return depths, total, rows.Err()
}
