package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"muse-maestro-bridge/internal/protocol"
)

// --- Invites (hash-only, one-time) ---

// IssueInvite creates a one-time join invite bound to a member name
// and role, revoking any previous live invite for that member. The
// secret is returned exactly once for the owner to hand over; only
// its SHA-256 hash is stored and the audit entry carries no secret.
func (s *Store) IssueInvite(member string, role protocol.Role, ttl time.Duration, now time.Time) (protocol.IssuedInvite, error) {
	if !role.Valid() {
		return protocol.IssuedInvite{}, fmt.Errorf("store: invalid role %q", role)
	}
	if role == protocol.RoleMaestro {
		// The maestro identity is created by init and pinned by the
		// owner; an invite must never mint a second maestro.
		return protocol.IssuedInvite{}, fmt.Errorf("store: invites cannot grant the maestro role")
	}
	if err := requireNow(now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	if ttl <= 0 || ttl > protocol.MaxInviteTTL {
		return protocol.IssuedInvite{}, fmt.Errorf("store: invite ttl %s outside (0, %s]", ttl, protocol.MaxInviteTTL)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return protocol.IssuedInvite{}, fmt.Errorf("store: generate invite secret: %w", err)
	}
	secret := "mbr_invite_" + base64.RawURLEncoding.EncodeToString(raw)
	expiresAt := now.UTC().Add(ttl)
	err := s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`UPDATE invites SET revoked = 1
			 WHERE member = ? AND consumed_at IS NULL AND revoked = 0`, member); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO invites (hash, member, role, expires_at) VALUES (?, ?, ?, ?)`,
			protocol.HashInviteSecret(secret), member, role, nanos(expiresAt)); err != nil {
			return err
		}
		_, err := appendAuditTx(tx, "maestro", "invite.issued", member,
			map[string]any{"role": string(role),
				"expires_at": expiresAt.Format(time.RFC3339)}, now)
		return err
	})
	if err != nil {
		return protocol.IssuedInvite{}, err
	}
	return protocol.IssuedInvite{
		Secret: secret, Member: member, Role: role, ExpiresAt: expiresAt,
	}, nil
}

// RedeemInvite consumes an invite secret atomically: concurrent
// redemptions succeed exactly once, reuse/expiry/revocation are
// refused, and every outcome is audited by reason class only — the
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

// RevokeInvite revokes the member's live invite, if any.
func (s *Store) RevokeInvite(member, actor string, now time.Time) (bool, error) {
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
		_, err = appendAuditTx(tx, actor, "invite.revoked", member, nil, now)
		return err
	})
	return revoked, err
}

// --- Durable queue + dedup ---

// Queue statuses: queued (durable, not yet relayed to the mailbox),
// forwarded (relayed, awaiting recipient ack), local (addressed to
// the maestro itself, awaiting the maestro agent's ack), acked.
const (
	QueueQueued    = "queued"
	QueueForwarded = "forwarded"
	QueueLocal     = "local"
	QueueAcked     = "acked"
)

// QueueItem is one durable queued envelope in delivery order.
type QueueItem struct {
	Seq         int64
	Envelope    protocol.Envelope
	Wire        []byte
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
}

func messageDetail(env protocol.Envelope) map[string]any {
	return map[string]any{
		"id": env.ID, "from": env.From, "to": env.To,
		"type": string(env.Type), "task_id": env.TaskID,
		"scope": string(env.Scope), "encrypted": env.Encrypted,
	}
}

// AcceptEnvelope is the inbound gate and the durable enqueue in one
// transaction: sender must be registered, unrevoked, and correctly
// signed (owner.override only from the maestro role); recipient must
// be a live roster member; idempotency dedup distinguishes an
// identical redelivery (Duplicate) from key reuse with different
// content (conflict). Rejected mail is audited and never burns an
// idempotency key. When queue is set the envelope is durably queued
// for its recipient before this returns — a crash after acceptance
// loses nothing — with relay marking whether it still needs
// forwarding through the mailbox (false for the maestro's own
// inbox). Payload content is never audited, only metadata.
func (s *Store) AcceptEnvelope(env protocol.Envelope, wire []byte, queue, relay bool, now time.Time) (AcceptResult, error) {
	if err := requireNow(now); err != nil {
		return AcceptResult{}, err
	}
	if len(wire) == 0 || len(wire) > protocol.MaxEnvelopeBytes {
		return AcceptResult{}, fmt.Errorf("store: wire form %d bytes out of bounds", len(wire))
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
		sender, ok, err := getMemberTx(tx, env.From)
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
		if err := env.Verify(sender.PublicIdentity()); err != nil {
			return reject("bad_signature", err)
		}
		recipient, ok, err := getMemberTx(tx, env.To)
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
		wireHash := sha256.Sum256(wire)
		var seenHash []byte
		var seenID string
		err = tx.QueryRow(
			`SELECT envelope_id, wire_hash FROM dedup
			 WHERE from_member = ? AND idempotency_key = ?`,
			env.From, env.IdempotencyKey).Scan(&seenID, &seenHash)
		if err == nil {
			if bytes.Equal(seenHash, wireHash[:]) {
				if _, err := appendAuditTx(tx, "maestro", "message.duplicate",
					env.From, messageDetail(env), now); err != nil {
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
			env.From, env.ID).Scan(&idCount); err != nil {
			return err
		}
		if idCount > 0 {
			return reject("envelope_id_conflict", protocol.ErrIdempotencyConflict)
		}
		if _, err := tx.Exec(
			`INSERT INTO dedup (from_member, idempotency_key, envelope_id, wire_hash, seen_at)
			 VALUES (?, ?, ?, ?, ?)`,
			env.From, env.IdempotencyKey, env.ID, wireHash[:], nanos(now)); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, env.From, "message.received", env.To,
			messageDetail(env), now); err != nil {
			return err
		}
		if queue {
			status := QueueLocal
			if relay {
				status = QueueQueued
			}
			res, err := tx.Exec(
				`INSERT INTO queue (envelope_id, from_member, to_member, type, task_id, wire, status, enqueued_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				env.ID, env.From, env.To, string(env.Type), env.TaskID, wire, status, nanos(now))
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
	if err := rows.Scan(&item.Seq, &item.Wire, &item.Status, &enqueued,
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

const queueColumns = `seq, wire, status, enqueued_at, forwarded_at, acked_at, attempts, last_error`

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

// PendingFor returns the member's unacknowledged queue in order —
// what redelivery on reconnect must offer again.
func (s *Store) PendingFor(member string, limit int) ([]QueueItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue
		 WHERE to_member = ? AND acked_at IS NULL ORDER BY seq LIMIT ?`,
		member, limit)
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
// is safe because the mailbox dedups by envelope ID.
func (s *Store) MarkForwarded(seq int64, now time.Time) error {
	return s.withTx(func(tx *sql.Tx) error {
		var envelopeID, to string
		err := tx.QueryRow(`SELECT envelope_id, to_member FROM queue WHERE seq = ?`, seq).
			Scan(&envelopeID, &to)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: queue item %d not found", seq)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE queue SET status = ?, forwarded_at = COALESCE(forwarded_at, ?),
				attempts = attempts + 1, last_error = ''
			 WHERE seq = ? AND acked_at IS NULL`,
			QueueForwarded, nanos(now), seq); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, "maestro", "message.forwarded", to,
			map[string]any{"id": envelopeID}, now)
		return err
	})
}

// MarkForwardFailed records a relay failure; the item stays queued
// for the next attempt and the failure is audited.
func (s *Store) MarkForwardFailed(seq int64, errText string, now time.Time) error {
	if len(errText) > 512 {
		errText = errText[:512]
	}
	return s.withTx(func(tx *sql.Tx) error {
		var envelopeID, to string
		err := tx.QueryRow(`SELECT envelope_id, to_member FROM queue WHERE seq = ?`, seq).
			Scan(&envelopeID, &to)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: queue item %d not found", seq)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE queue SET attempts = attempts + 1, last_error = ? WHERE seq = ?`,
			errText, seq); err != nil {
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
// were newly acked.
func (s *Store) AckQueue(member string, envelopeIDs []string, now time.Time) (int, error) {
	if len(envelopeIDs) == 0 {
		return 0, nil
	}
	acked := 0
	err := s.withTx(func(tx *sql.Tx) error {
		for _, id := range envelopeIDs {
			res, err := tx.Exec(
				`UPDATE queue SET status = ?, acked_at = ?
				 WHERE to_member = ? AND envelope_id = ? AND acked_at IS NULL`,
				QueueAcked, nanos(now), member, id)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			acked += int(n)
		}
		if acked == 0 {
			return nil
		}
		_, err := appendAuditTx(tx, member, "queue.acked", member,
			map[string]any{"count": acked, "ids": envelopeIDs}, now)
		return err
	})
	return acked, err
}

// QueueDepths returns unacknowledged counts per recipient and total,
// for queue-depth alerting.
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
