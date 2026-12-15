package client

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"wakilmesh/internal/chat"
	"wakilmesh/internal/evidence"
	"wakilmesh/internal/files"
	"wakilmesh/internal/mailbox"
	"wakilmesh/internal/memory"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
	"wakilmesh/internal/teamboard"
)

// MailboxMessageID derives the relay message ID for a client-sent
// envelope: a hash of hop, sender, and envelope ID. Envelope IDs
// keep the wider protocol shape (task:1, or 128 bytes), which
// cannot appear verbatim in a relay ID; the hash always fits, is
// stable across redelivery (the relay dedups the re-offer), and
// namespaces by hop and sender so the client's copy never collides
// with the maestro's forwarded copy of the same envelope.
func MailboxMessageID(from, envelopeID string) string {
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/mailbox-client/v1\n"))
	for _, field := range []string{from, envelopeID} {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(field)))
		h.Write(lenBuf[:])
		h.Write([]byte(field))
	}
	return "client." + hex.EncodeToString(h.Sum(nil))
}

// Health checks the mailbox relay is reachable (no token needed).
func (c *Client) Health(ctx context.Context) error {
	client := &mailbox.Client{BaseURL: c.mailboxURL, Member: c.Member(), HTTP: c.httpClient}
	return client.Health(ctx)
}

func (c *Client) mailboxClient() (*mailbox.Client, error) {
	token := c.token
	if token == "" {
		raw, err := os.ReadFile(c.tokenPath)
		if err != nil {
			return nil, fmt.Errorf("client: mailbox token: %w (run join-mailbox first)", err)
		}
		token = strings.TrimSpace(string(raw))
	}
	if token == "" {
		return nil, errors.New("client: mailbox token is empty (run join-mailbox first)")
	}
	return &mailbox.Client{
		BaseURL: c.mailboxURL, Member: c.Member(), Token: token, HTTP: c.httpClient,
	}, nil
}

// JoinMailbox redeems the one-time mailbox invite for this
// member's relay token, written to the token file 0600. The token
// file is reserved before redeeming so a consumed invite can never
// strand the token.
func (c *Client) JoinMailbox(ctx context.Context, invite string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if invite == "" {
		return errors.New("client: mailbox invite is required")
	}
	if c.token != "" {
		return errors.New("client: mailbox token supplied by environment; join-mailbox would shadow it")
	}
	if _, err := os.Stat(c.tokenPath); err == nil {
		return fmt.Errorf("client: token file %s already exists; choosing not to redeem another invite", c.tokenPath)
	}
	if err := writeFileExclusive(c.tokenPath, nil, 0o600); err != nil {
		return err
	}
	token, err := mailbox.Join(ctx, c.mailboxURL, c.Member(), invite, c.httpClient)
	if err != nil {
		os.Remove(c.tokenPath)
		c.recordFailure(err)
		return err
	}
	// Write the token to a durable temp file, then rename over the
	// placeholder: a crash in between leaves the token recoverable
	// on disk instead of stranding a consumed invite.
	suffix, err := randomID("")
	if err != nil {
		return err
	}
	tmpPath := c.tokenPath + ".tmp-" + suffix
	if err := writeFileExclusive(tmpPath, []byte(token+"\n"), 0o600); err != nil {
		return fmt.Errorf("client: write token file: %w", err)
	}
	if err := os.Rename(tmpPath, c.tokenPath); err != nil {
		return fmt.Errorf("client: install token file (token preserved at %s): %w", tmpPath, err)
	}
	if err := syncDir(filepath.Dir(c.tokenPath)); err != nil {
		return err
	}
	c.recordSuccess()
	c.logger.Info("joined mailbox relay", "member", c.Member())
	return nil
}

// Join sends the sealed protocol join envelope (identity, role,
// capabilities, skill version, one-time invite secret) to the
// maestro through the relay. The envelope is durably queued
// outbound first, so a relay failure retries the same sealed
// envelope and the invite secret never rests in plaintext. The
// member stays pending owner fingerprint confirmation at the
// maestro until the owner confirms (ADR-0006).
func (c *Client) Join(ctx context.Context, inviteSecret string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.joined() {
		return ErrAlreadyJoined
	}
	// A previous attempt may already hold the sealed join envelope.
	var pending, failed int
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE purpose = 'join' AND state = ?`,
		StatePending).Scan(&pending)
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE purpose = 'join' AND state = ?`,
		StateFailed).Scan(&failed)
	if failed > 0 && pending == 0 {
		return errors.New("client: a previous join envelope failed permanently (see outbound); " +
			"the invite may already be consumed — ask the owner for a fresh invite and check outbound before retrying")
	}
	if pending == 0 {
		if inviteSecret == "" {
			return errors.New("client: invite secret is required to join")
		}
		maestro, ok, err := c.peer(c.maestroName)
		if err != nil || !ok {
			return fmt.Errorf("client: pinned maestro peer missing: %v", err)
		}
		cfg, err := c.loadConfig()
		if err != nil {
			return err
		}
		id, err := randomID("c-join-")
		if err != nil {
			return err
		}
		env, err := protocol.NewJoinEnvelope(c.identity, maestro.Identity, inviteSecret,
			cfg.skillVersion, cfg.capabilities, id, id, c.now().UTC())
		if err != nil {
			return err
		}
		if err := c.queueOutbound(env, "join", nil); err != nil {
			return err
		}
	}
	if _, err := c.flushOutboundLocked(ctx); err != nil {
		return err
	}
	var sent int
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE purpose = 'join' AND state = ?`,
		StateSent).Scan(&sent)
	if sent == 0 {
		return errors.New("client: join envelope queued but not yet accepted by the relay; retry join")
	}
	if err := c.setMeta("joined_at", formatTime(c.now())); err != nil {
		return err
	}
	c.logger.Info("join envelope sent to maestro, pending owner fingerprint confirmation",
		"member", c.Member(), "fingerprint", c.Fingerprint())
	return nil
}

// Announce sends the plaintext self-signed member.announce
// (identity, role, capabilities, skill version) to the maestro.
// On reconnect this also triggers redelivery of unacked mail.
func (c *Client) Announce(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.announceLocked(ctx)
}

func (c *Client) announceLocked(ctx context.Context) error {
	if err := c.refreshIdentityLocked(); err != nil {
		return err
	}
	if err := c.requireJoined(); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	id, err := randomID("c-announce-")
	if err != nil {
		return err
	}
	env, err := protocol.NewAnnounceEnvelope(c.identity, c.maestroName, id, id,
		cfg.skillVersion, cfg.capabilities, c.now().UTC())
	if err != nil {
		return err
	}
	if err := c.sendDirectLocked(ctx, env); err != nil {
		return err
	}
	_ = c.setMeta("last_announce_at", formatTime(c.now()))
	return nil
}

// Heartbeat sends a sealed heartbeat: skill version plus the
// envelope IDs durably received (accepted or visibly not accepted), so
// the maestro stops redelivering them. Unknown-sender rejections
// are deliberately not acked: pinning the peer plus a maestro
// redelivery must still deliver that mail.
func (c *Client) Heartbeat(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heartbeatLocked(ctx)
}

func (c *Client) heartbeatLocked(ctx context.Context) error {
	if err := c.refreshIdentityLocked(); err != nil {
		return err
	}
	if err := c.requireJoined(); err != nil {
		return err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	rows, err := c.db.Query(`SELECT envelope_id FROM (
			SELECT envelope_id, seq FROM inbound
				WHERE ack_to_maestro = 1 AND heartbeat_acked = 0
			UNION ALL
			SELECT envelope_id, 0 FROM heartbeat_acks WHERE heartbeat_acked = 0
		) ORDER BY seq LIMIT 500`)
	if err != nil {
		return err
	}
	var ackedIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ackedIDs = append(ackedIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	seen := map[string]bool{}
	deduped := ackedIDs[:0]
	for _, id := range ackedIDs {
		if !seen[id] {
			seen[id] = true
			deduped = append(deduped, id)
		}
	}
	ackedIDs = deduped
	maestro, ok, err := c.peer(c.maestroName)
	if err != nil || !ok {
		return fmt.Errorf("client: pinned maestro peer missing: %v", err)
	}
	id, err := randomID("c-heartbeat-")
	if err != nil {
		return err
	}
	env, err := protocol.NewHeartbeatEnvelope(c.identity, maestro.Identity,
		protocol.HeartbeatPayload{SkillVersion: cfg.skillVersion, AckedIDs: ackedIDs},
		id, id, c.now().UTC())
	if err != nil {
		return err
	}
	if err := c.sendDirectLocked(ctx, env); err != nil {
		return err
	}
	// The relay accepted the heartbeat durably; the maestro will
	// poll it. Mark exactly the IDs it carried.
	err = c.tx(func(tx *sql.Tx) error {
		for _, ackID := range ackedIDs {
			if _, err := tx.Exec(`UPDATE inbound SET heartbeat_acked = 1
				WHERE envelope_id = ? AND ack_to_maestro = 1`, ackID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE heartbeat_acks SET heartbeat_acked = 1
				WHERE envelope_id = ?`, ackID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_ = c.setMeta("last_heartbeat_at", formatTime(c.now()))
	return nil
}

// sendDirectLocked relays one envelope to the maestro mailbox
// without outbound queueing (announce/heartbeat: regenerated on
// retry, so durable queueing would only accumulate stale copies).
func (c *Client) sendDirectLocked(ctx context.Context, env protocol.Envelope) error {
	wire, err := protocol.Encode(env)
	if err != nil {
		return err
	}
	if len(wire) > mailbox.MaxBody {
		return fmt.Errorf("%w: %d bytes", mailbox.ErrTooLarge, len(wire))
	}
	client, err := c.mailboxClient()
	if err != nil {
		return err
	}
	if _, err := client.Send(ctx, MailboxMessageID(env.From, env.ID), c.maestroName, string(wire)); err != nil {
		c.recordFailure(err)
		return err
	}
	c.recordSuccess()
	return nil
}

// queueOutbound durably queues one sealed envelope for the relay.
// payload is the plaintext (for the idempotency content hash);
// pass nil for join/note to the maestro envelopes whose content hash is the
// wire itself.
func (c *Client) queueOutbound(env protocol.Envelope, purpose string, payload []byte) error {
	wire, err := protocol.Encode(env)
	if err != nil {
		return err
	}
	if len(wire) > mailbox.MaxBody {
		return fmt.Errorf("%w: envelope %d bytes exceeds relay limit %d (file chunking is Task 10)",
			mailbox.ErrTooLarge, len(wire), mailbox.MaxBody)
	}
	// Operating limit: pending outbound is hard-capped so a dead
	// relay cannot fill the disk; the decline is visible to the
	// sender instead of silent unbounded queueing. Join mail is
	// exempt (one envelope, needed to recover).
	if purpose != "join" {
		var pending int
		if err := c.db.QueryRow(`SELECT COUNT(*) FROM outbound WHERE state = ?`, StatePending).Scan(&pending); err != nil {
			return err
		}
		if pending >= hardPendingCap {
			return fmt.Errorf("client: outbound queue full (%d pending, cap %d); relay unreachable or member offline too long", pending, hardPendingCap)
		}
	}
	hashInput := payload
	if hashInput == nil {
		hashInput = wire
	}
	payloadHash := sha256.Sum256(hashInput)
	_, err = c.db.Exec(`INSERT INTO outbound
		(envelope_id, idempotency_key, to_member, type, task_id, scope, payload_hash, wire, purpose, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		env.ID, env.IdempotencyKey, env.To, string(env.Type), env.TaskID, string(env.Scope),
		payloadHash[:], wire, purpose, StatePending, c.now().UTC().UnixNano())
	return err
}

// SendParams is one outbound envelope to a pinned peer. It always
// travels via the maestro mailbox for routing and audit; the
// payload is sealed to the final recipient.
type SendParams struct {
	To             string
	Type           protocol.MessageType
	TaskID         string
	Scope          protocol.Scope
	Payload        []byte
	IdempotencyKey string // optional; same key+content dedups, same key+different content conflicts
}

// SendResult reports one Send.
type SendResult struct {
	Envelope  protocol.Envelope
	Sent      bool // relay accepted it now; false = durably queued for the daemon
	Duplicate bool
}

// Send seals, durably queues, and attempts to relay one envelope.
// A transient relay failure leaves it pending for FlushOutbound /
// the daemon; a permanent failure is reported as an error and the
// outbound record stays visible as failed.
func (c *Client) Send(ctx context.Context, params SendParams) (SendResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// MCP bridge and other long-lived processes sign as the
	// current name after another process renames.
	if err := c.refreshIdentityLocked(); err != nil {
		return SendResult{}, err
	}
	if err := c.requireJoined(); err != nil {
		return SendResult{}, err
	}
	if params.Type == protocol.MessageMemberAnnounce || params.Type == protocol.MessageHeartbeat {
		return SendResult{}, fmt.Errorf("client: %s has a dedicated command, not generic send", params.Type)
	}
	if params.Scope == "" {
		params.Scope = protocol.ScopePairwise
	}
	// RoMem-lite and task lifecycle payloads are validated before
	// sealing: a malformed payload never leaves this account.
	if err := memory.ValidatePayload(params.Type, params.Scope, params.Payload, c.now().UTC()); err != nil {
		return SendResult{}, err
	}
	if err := task.ValidatePayload(params.Type, params.Payload); err != nil {
		return SendResult{}, err
	}
	if err := files.ValidatePayload(params.Type, params.Payload); err != nil {
		return SendResult{}, err
	}
	if err := chat.ValidatePayload(params.Type, params.Payload); err != nil {
		return SendResult{}, err
	}
	if err := evidence.ValidatePayload(params.Type, params.Payload); err != nil {
		return SendResult{}, err
	}
	if err := teamboard.ValidatePayload(params.Type, params.Payload); err != nil {
		return SendResult{}, err
	}
	// Team board direction (ADR-0016): a member asks the maestro
	// for the board; the board itself comes only from the maestro.
	if params.Type == protocol.MessageTeamBoard {
		return SendResult{}, fmt.Errorf("client: team.board comes only from the maestro; ask with team.board_request (client team)")
	}
	if params.Type == protocol.MessageTeamBoardRequest && params.To != c.maestroName {
		return SendResult{}, fmt.Errorf("client: team.board_request goes to the maestro only, not %q", params.To)
	}
	// Evidence deletion direction (ADR-0013): orders come only
	// from the maestro, and the acknowledgement is generated by
	// executing an order, never sent manually.
	if evidence.IsEvidenceType(params.Type) {
		return SendResult{}, fmt.Errorf(
			"client: %s is not generic send; evidence.delete comes from the maestro and evidence.deleted is queued by executing it", params.Type)
	}
	// Side-chat direction: only the maestro asks for a chat, and
	// the opened/unavailable replies go to the maestro alone,
	// bound to the envelope task.
	if params.Type == protocol.MessageChatOpen {
		return SendResult{}, fmt.Errorf("client: chat.open comes only from the maestro")
	}
	if params.Type == protocol.MessageChatOpened || params.Type == protocol.MessageChatUnavailable {
		if params.To != c.maestroName {
			return SendResult{}, fmt.Errorf("client: %s goes to the maestro only, not %q", params.Type, params.To)
		}
		if bound := chat.TaskIDOf(params.Type, params.Payload); bound != params.TaskID {
			return SendResult{}, fmt.Errorf("client: %s envelope task %q != payload task %q",
				params.Type, params.TaskID, bound)
		}
	}
	// File direction (Task 10): uploads/requests to the maestro
	// canonical home only; distribution comes from the maestro.
	if (params.Type == protocol.MessageFileManifest || params.Type == protocol.MessageFileChunk ||
		params.Type == protocol.MessageFileRequest) && params.To != c.maestroName {
		return SendResult{}, fmt.Errorf("client: %s goes to the maestro only, not %q", params.Type, params.To)
	}
	// Review direction: only the maestro opens review, and
	// verdicts go to the maestro alone — a verdict to another
	// reviewer would break independence before they record theirs.
	if params.Type == protocol.MessageReviewRequest {
		return SendResult{}, fmt.Errorf("client: review.request comes only from the maestro")
	}
	if params.Type == protocol.MessageReviewVerdict && params.To != c.maestroName {
		return SendResult{}, fmt.Errorf("client: review.verdict goes to the maestro only, not %q", params.To)
	}
	// Owner intervention direction (Task 9): a member never sends
	// owner.override (relayed claims are maestro-originated and
	// recorded), never assigns, and owner-gate maestro notes go to
	// the maestro alone, bound to the envelope task.
	if params.Type == protocol.MessageOwnerOverride {
		return SendResult{}, fmt.Errorf("client: owner.override comes only from the maestro; report direct intervention with owner-direct-report")
	}
	if params.Type == protocol.MessageTaskAssign {
		return SendResult{}, fmt.Errorf("client: task.assign comes only from the maestro")
	}
	// Effects-monitor direction (ADR-0009): proposals and
	// confirmations go to the maestro only; decisions come only
	// from the maestro.
	if params.Type == protocol.MessageEffectDecision {
		return SendResult{}, fmt.Errorf("client: effect.decision comes only from the maestro")
	}
	if (params.Type == protocol.MessageEffectPropose || params.Type == protocol.MessageEffectConfirm) &&
		params.To != c.maestroName {
		return SendResult{}, fmt.Errorf("client: %s goes to the maestro only, not %q", params.Type, params.To)
	}
	if params.Type == protocol.MessageEscalate &&
		task.IsOwnerEscalateKind(task.EscalateKind(params.Payload)) {
		if params.To != c.maestroName {
			return SendResult{}, fmt.Errorf("client: owner-gate note to the maestro goes to the maestro only, not %q", params.To)
		}
		esc, err := task.ParseEscalate(params.Payload)
		if err != nil {
			return SendResult{}, err
		}
		if params.TaskID != esc.TaskID {
			return SendResult{}, fmt.Errorf("client: owner-gate note to the maestro envelope task %q != payload task %q",
				params.TaskID, esc.TaskID)
		}
	}
	peer, ok, err := c.peer(params.To)
	if err != nil {
		return SendResult{}, err
	}
	if !ok || peer.Revoked {
		return SendResult{}, fmt.Errorf("%w: %s", ErrUnknownPeer, params.To)
	}
	payloadHash := sha256.Sum256(params.Payload)
	if params.IdempotencyKey != "" {
		var envelopeID, to, typ, taskID, scope, state string
		var existingHash, wire []byte
		err := c.db.QueryRow(`SELECT envelope_id, to_member, type, task_id, scope, payload_hash, wire, state
			FROM outbound WHERE idempotency_key = ?`, params.IdempotencyKey).
			Scan(&envelopeID, &to, &typ, &taskID, &scope, &existingHash, &wire, &state)
		if err == nil {
			if to != params.To || protocol.MessageType(typ) != params.Type ||
				taskID != params.TaskID || protocol.Scope(scope) != params.Scope ||
				hex.EncodeToString(existingHash) != hex.EncodeToString(payloadHash[:]) {
				return SendResult{}, protocol.ErrIdempotencyConflict
			}
			env, err := protocol.Decode(wire)
			if err != nil {
				return SendResult{}, err
			}
			if state == StateFailed {
				return SendResult{Envelope: env, Duplicate: true},
					fmt.Errorf("client: envelope %s already failed permanently (see outbound)", envelopeID)
			}
			return SendResult{Envelope: env, Sent: state == StateSent, Duplicate: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return SendResult{}, err
		}
	}
	id, err := randomID("c-")
	if err != nil {
		return SendResult{}, err
	}
	idempotencyKey := params.IdempotencyKey
	if idempotencyKey == "" {
		idempotencyKey = id
	}
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: idempotencyKey, From: c.Member(), To: params.To,
		Type: params.Type, TaskID: params.TaskID, Scope: params.Scope,
		Payload: params.Payload, SentAt: c.now().UTC(),
	})
	if err != nil {
		return SendResult{}, err
	}
	if err := env.Seal(c.identity, peer.Identity); err != nil {
		return SendResult{}, err
	}
	if err := c.queueOutbound(env, "user", params.Payload); err != nil {
		return SendResult{}, err
	}
	_, flushErr := c.flushOutboundLocked(ctx)
	var state, lastError string
	_ = c.db.QueryRow(`SELECT state, last_error FROM outbound WHERE envelope_id = ?`, env.ID).
		Scan(&state, &lastError)
	if state == StateFailed {
		return SendResult{Envelope: env}, fmt.Errorf("client: envelope %s failed permanently: %s", env.ID, lastError)
	}
	_ = flushErr // transient: queued durably, daemon retries
	return SendResult{Envelope: env, Sent: state == StateSent}, nil
}

// FlushOutbound relays pending outbound envelopes oldest first.
// Permanent failures mark the item failed (visible, never retried)
// and later mail still flows; a transient failure stops the pass.
func (c *Client) FlushOutbound(ctx context.Context) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flushOutboundLocked(ctx)
}

func (c *Client) flushOutboundLocked(ctx context.Context) (int, error) {
	if err := c.refreshIdentityLocked(); err != nil {
		return 0, err
	}
	rows, err := c.db.Query(`SELECT seq, envelope_id, wire FROM outbound
		WHERE state = ? ORDER BY seq LIMIT 100`, StatePending)
	if err != nil {
		return 0, err
	}
	type item struct {
		seq        int64
		envelopeID string
		wire       []byte
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.seq, &it.envelopeID, &it.wire); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, nil
	}
	client, err := c.mailboxClient()
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, it := range items {
		// The relay ID derives from the envelope's own From, so
		// mail queued before a rename keeps its relay ID (and
		// dedup) when flushed after it (ADR-0011).
		from := c.Member()
		if queued, err := protocol.Decode(it.wire); err == nil {
			from = queued.From
		}
		_, err := client.Send(ctx, MailboxMessageID(from, it.envelopeID),
			c.maestroName, string(it.wire))
		if err == nil {
			if _, err := c.db.Exec(`UPDATE outbound SET state = ?, sent_at = ?, last_error = ''
				WHERE seq = ?`, StateSent, c.now().UTC().UnixNano(), it.seq); err != nil {
				return sent, err
			}
			sent++
			continue
		}
		if errors.Is(err, mailbox.ErrConflict) || errors.Is(err, mailbox.ErrTooLarge) ||
			errors.Is(err, mailbox.ErrInvalidShape) {
			_, _ = c.db.Exec(`UPDATE outbound SET state = ?, attempts = attempts + 1, last_error = ?
				WHERE seq = ?`, StateFailed, err.Error(), it.seq)
			c.logger.Warn("outbound envelope failed permanently",
				"envelope", it.envelopeID, "error", err)
			continue
		}
		_, _ = c.db.Exec(`UPDATE outbound SET attempts = attempts + 1, last_error = ?
			WHERE seq = ?`, err.Error(), it.seq)
		c.recordFailure(err)
		return sent, err
	}
	c.recordSuccess()
	return sent, nil
}

// PollResult counts one inbox poll pass.
type PollResult struct {
	Received   int
	Accepted   int
	Duplicates int
	Refused    int
	Rejected   int
	Escalated  int
}

// PollOnce pulls the relay inbox, durably queues accepted mail
// (fsync via synchronous=FULL commit) before acking each relay
// message, records refusals/rejections visibly, notes them to
// the maestro, and flushes outbound. A crash or ack failure
// redelivers; dedup absorbs the repeat without a second wake.
func (c *Client) PollOnce(ctx context.Context) (PollResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pollOnceLocked(ctx)
}

func (c *Client) pollOnceLocked(ctx context.Context) (PollResult, error) {
	var result PollResult
	// The daemon cycle adopts a rename another process
	// committed before pulling mail, so new-name mail is
	// accepted instead of dropped as wrong_recipient.
	if err := c.refreshIdentityLocked(); err != nil {
		return result, err
	}
	if err := c.requireJoined(); err != nil {
		return result, err
	}
	client, err := c.mailboxClient()
	if err != nil {
		return result, err
	}
	for page := 0; page < 20; page++ {
		messages, err := client.Inbox(ctx)
		if err != nil {
			c.recordFailure(err)
			return result, err
		}
		for _, msg := range messages {
			result.Received++
			outcome, err := c.processMessage(msg)
			if err != nil {
				return result, err
			}
			switch outcome.kind {
			case "accepted":
				result.Accepted++
			case "duplicate":
				result.Duplicates++
			case "refused":
				result.Refused++
			case "rejected":
				result.Rejected++
			}
			if outcome.escalated {
				result.Escalated++
			}
			if outcome.evidenceDeleted {
				// Truncate the WAL so deleted payloads do not
				// linger — only after an actual deletion, not
				// on every poll.
				c.checkpointWAL()
			}
			// Durable local record committed above; only now ack.
			if err := client.Ack(ctx, msg.ID); err != nil {
				c.recordFailure(err)
				return result, err
			}
		}
		if len(messages) < 100 {
			break
		}
	}
	if _, err := c.flushOutboundLocked(ctx); err != nil {
		return result, err
	}
	_ = c.setMeta("last_poll_at", formatTime(c.now()))
	c.recordSuccess()
	return result, nil
}

type processOutcome struct {
	kind      string // accepted | duplicate | refused | rejected
	escalated bool
	// evidenceDeleted marks a poll message that executed a
	// signed deletion order; only then is the WAL truncated.
	evidenceDeleted bool
}

// processMessage verifies and records one relay message in a
// single transaction. The caller acks the relay only after this
// commits.
func (c *Client) processMessage(msg mailbox.Message) (processOutcome, error) {
	now := c.now().UTC()
	cfg, err := c.loadConfig()
	if err != nil {
		return processOutcome{}, err
	}
	env, decodeErr := protocol.Decode([]byte(msg.Body))
	if decodeErr != nil {
		digest := sha256.Sum256([]byte(msg.Body))
		return c.recordRejected(rejectedRecord{
			envelopeID: "relay:" + msg.ID, idempotencyKey: "relay:" + msg.ID,
			from: msg.Sender, typ: "", digest: digest[:],
			reason: "undecodable", ackToMaestro: false, now: now,
		})
	}
	digest := envelopeDigest(env)
	reject := func(reason string, ackToMaestro bool) (processOutcome, error) {
		return c.recordRejected(rejectedRecord{
			envelopeID: env.ID, idempotencyKey: env.IdempotencyKey,
			from: env.From, typ: env.Type, taskID: env.TaskID, scope: env.Scope,
			digest: digest, reason: reason, ackToMaestro: ackToMaestro, now: now,
		})
	}
	// All legitimate mail arrives relayed by the maestro (routing +
	// audit). Direct peer mail outside the maestro route is foreign.
	if msg.Sender != c.maestroName {
		return reject("sender_mismatch", false)
	}
	// Mail sealed to any previous name (queued before a rename,
	// including a chain A->B->C) is still this member's: same
	// keys, opened below under the name it was addressed to
	// (ADR-0011). A rename committed by another process mid-poll
	// is adopted before refusing, so new-name mail never drops
	// as wrong_recipient from a stale daemon identity.
	if env.To != c.Member() && !c.isPreviousName(env.To) {
		if err := c.refreshIdentityLocked(); err != nil {
			return processOutcome{}, err
		}
	}
	if env.To != c.Member() && !c.isPreviousName(env.To) {
		return reject("wrong_recipient", true)
	}
	peer, ok, err := c.peer(env.From)
	if err != nil {
		return processOutcome{}, err
	}
	if !ok || peer.Revoked {
		return reject("unknown_sender", false)
	}
	if err := env.Verify(peer.Identity); err != nil {
		return reject("bad_signature", true)
	}
	if env.Type == protocol.MessageMemberAnnounce || env.Type == protocol.MessageHeartbeat {
		return reject("unexpected_type", true)
	}
	if !env.Encrypted {
		// Content travels sealed; a signed plaintext downgrade
		// would expose it to the relay.
		return reject("unsealed", true)
	}
	recipient := c.identity
	if env.To != c.Member() {
		renamed, err := c.identity.Renamed(env.To)
		if err != nil {
			return reject("wrong_recipient", true)
		}
		recipient = renamed
	}
	payload, err := env.OpenPayload(recipient)
	if err != nil {
		return reject("undecryptable", true)
	}
	// The recipient is the other end that can read a sealed memory
	// payload: a malformed or raw-carrying one is rejected visibly,
	// never queued as work.
	if err := memory.ValidatePayload(env.Type, env.Scope, payload, now); err != nil {
		return reject("invalid_memory_payload", true)
	}
	// Same for task lifecycle payloads, plus direction: only the
	// maestro assigns, and accept/progress/result belong to the
	// maestro's record — one addressed to a member is misdirected
	// and rejected visibly, never acted on off-record.
	if err := task.ValidatePayload(env.Type, payload); err != nil {
		return reject("invalid_task_payload", true)
	}
	if err := files.ValidatePayload(env.Type, payload); err != nil {
		return reject("invalid_file_payload", true)
	}
	if err := chat.ValidatePayload(env.Type, payload); err != nil {
		return reject("invalid_chat_payload", true)
	}
	if err := evidence.ValidatePayload(env.Type, payload); err != nil {
		return reject("invalid_evidence_payload", true)
	}
	if err := teamboard.ValidatePayload(env.Type, payload); err != nil {
		return reject("invalid_team_board_payload", true)
	}
	if env.Type == protocol.MessageTeamBoard && env.From != c.maestroName {
		return reject("team_board_not_maestro", true)
	}
	if env.Type == protocol.MessageTeamBoardRequest {
		return reject("team_board_request_misdirected", true)
	}
	if env.Type == protocol.MessageEvidenceDelete && env.From != c.maestroName {
		return reject("evidence_delete_not_maestro", true)
	}
	if env.Type == protocol.MessageEvidenceDelete &&
		evidence.TaskIDOf(env.Type, payload) != env.TaskID {
		return reject("evidence_delete_task_mismatch", true)
	}
	if env.Type == protocol.MessageEvidenceDeleted {
		return reject("evidence_deleted_misdirected", true)
	}
	if env.Type == protocol.MessageChatOpen && env.From != c.maestroName {
		return reject("chat_open_not_maestro", true)
	}
	if env.Type == protocol.MessageChatOpen && chat.TaskIDOf(env.Type, payload) != env.TaskID {
		return reject("chat_task_mismatch", true)
	}
	if (env.Type == protocol.MessageFileManifest || env.Type == protocol.MessageFileChunk) &&
		env.From != c.maestroName {
		return reject("file_not_maestro", true)
	}
	if env.Type == protocol.MessageFileRequest {
		return reject("file_request_misdirected", true)
	}
	if (env.Type == protocol.MessageTaskAssign || env.Type == protocol.MessageReviewRequest) &&
		env.From != c.maestroName {
		return reject("task_assign_not_maestro", true)
	}
	if env.Type == protocol.MessageOwnerOverride && env.From != c.maestroName {
		return reject("owner_override_not_maestro", true)
	}
	if env.Type == protocol.MessageTaskAssign {
		assign, err := task.ParseAssign(payload)
		if err != nil {
			return reject("invalid_task_payload", true)
		}
		if assign.OwnerApproval == task.OwnerApprovalPending ||
			assign.OwnerApproval == task.OwnerApprovalRejected {
			// Sensitive work reaches the member only approved.
			return reject("owner_approval_pending", true)
		}
		if assign.Contract == nil {
			// Agent Contract Protocol (ADR-0008): every task
			// travels with its contract. A contract-less assign
			// is a pre-contract maestro; answer with a clear note rather
			// than execute unbounded work. (Legacy stored
			// payloads still parse at the maestro, which fills
			// the default before sending.)
			return reject("contract_missing", true)
		}
	}
	if env.Type == protocol.MessageEscalate &&
		task.IsOwnerEscalateKind(task.EscalateKind(payload)) {
		return reject("owner_escalate_misdirected", true)
	}
	if env.Type == protocol.MessageEffectDecision && env.From != c.maestroName {
		return reject("effect_decision_not_maestro", true)
	}
	switch env.Type {
	case protocol.MessageTaskAccept, protocol.MessageTaskProgress, protocol.MessageTaskResult,
		protocol.MessageReviewVerdict:
		return reject("task_lifecycle_misdirected", true)
	case protocol.MessageChatOpened, protocol.MessageChatUnavailable:
		return reject("chat_reply_misdirected", true)
	case protocol.MessageEffectPropose, protocol.MessageEffectConfirm:
		return reject("effect_misdirected", true)
	}

	var outcome processOutcome
	err = c.tx(func(tx *sql.Tx) error {
		// Dedup by (sender, idempotency key) and by (sender, ID).
		var existingSeq int64
		var existingState, existingReason string
		var existingDigest []byte
		rows, err := tx.Query(`SELECT seq, state, reason, digest FROM inbound
			WHERE from_member = ? AND (idempotency_key = ? OR envelope_id = ?)
			ORDER BY seq`, env.From, env.IdempotencyKey, env.ID)
		if err != nil {
			return err
		}
		found := false
		conflict := false
		for rows.Next() {
			var seq int64
			var state, reason string
			var rowDigest []byte
			if err := rows.Scan(&seq, &state, &reason, &rowDigest); err != nil {
				rows.Close()
				return err
			}
			if !found {
				existingSeq, existingState, existingReason, existingDigest = seq, state, reason, rowDigest
				found = true
			}
			if hex.EncodeToString(rowDigest) != hex.EncodeToString(digest) {
				conflict = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if found {
			_ = existingDigest
			if conflict {
				// Same key/ID, different content: conflict. Keep
				// the original, note to the maestro, heartbeat-ack this ID.
				if _, err := tx.Exec(`INSERT OR IGNORE INTO heartbeat_acks (envelope_id)
					VALUES (?)`, env.ID); err != nil {
					return err
				}
				escalated, err := c.escalateTx(tx, "inbound_rejected", "idempotency_conflict", env, now, true)
				outcome = processOutcome{kind: "rejected", escalated: escalated}
				return err
			}
			if existingState != StateRejected || existingReason != "unknown_sender" {
				outcome = processOutcome{kind: "duplicate"}
				return nil
			}
			// Previously unknown sender, now pinned: upgrade the
			// rejected record through the normal accept path.
			state, reason, ack := c.acceptState(tx, cfg, env, now)
			if _, err := tx.Exec(`UPDATE inbound SET state = ?, reason = ?, payload = ?,
				ack_to_maestro = ?, heartbeat_acked = 0, received_at = ?
				WHERE seq = ?`, state, reason, payload, boolInt(ack), now.UnixNano(), existingSeq); err != nil {
				return err
			}
			outcome = processOutcome{kind: stateKind(state)}
			if state == StateRefused {
				escalated, err := c.escalateTx(tx, "work_refused", reason, env, now, false)
				outcome.escalated = escalated
				return err
			}
			return nil
		}
		state, reason, ack := c.acceptState(tx, cfg, env, now)
		if _, err := tx.Exec(`INSERT INTO inbound
			(envelope_id, idempotency_key, from_member, type, task_id, scope, digest,
			 payload, state, reason, ack_to_maestro, received_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			env.ID, env.IdempotencyKey, env.From, string(env.Type), env.TaskID,
			string(env.Scope), digest, payload, state, reason, boolInt(ack),
			now.UnixNano()); err != nil {
			return err
		}
		outcome = processOutcome{kind: stateKind(state)}
		if state == StateRefused {
			escalated, err := c.escalateTx(tx, "work_refused", reason, env, now, false)
			outcome.escalated = escalated
			return err
		}
		// Artifact distributions assemble in this transaction:
		// intermediate chunks are done without waking the agent;
		// the completing chunk (or a reference manifest) stays
		// pending as the one wake event, payload replaced by a
		// summary. The filesystem write happens before commit, so
		// a crash redelivers and the identical rewrite is a no-op.
		if env.Type == protocol.MessageEvidenceDelete {
			order, err := evidence.ParseDelete(payload)
			if err != nil {
				return err
			}
			if err := c.executeEvidenceDeleteTx(tx, env, order, now); err != nil {
				return err
			}
			outcome.evidenceDeleted = true
		}
		if env.Type == protocol.MessageFileManifest || env.Type == protocol.MessageFileChunk {
			wake, err := c.applyInboundFileTx(tx, env, payload, now)
			if err != nil {
				return err
			}
			if !wake {
				if _, err := tx.Exec(`UPDATE inbound SET state = ?, done_at = ?
					WHERE from_member = ? AND envelope_id = ?`,
					StateDone, now.UnixNano(), env.From, env.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return outcome, err
}

func stateKind(state string) string {
	if state == StateRefused {
		return "refused"
	}
	return "accepted"
}

// acceptState decides pending vs visibly refused for verified
// mail: quiet hours and the load cap decline new work; the hard cap
// does not accept everything except owner override.
func (c *Client) acceptState(tx *sql.Tx, cfg config, env protocol.Envelope, now time.Time) (state, reason string, ackToMaestro bool) {
	if env.Type == protocol.MessageTeamBoard {
		// A board is the answer to this member's own request,
		// read via LatestTeamBoard (`client team --show`, MCP
		// team_status). It is stored done, payload kept, so its
		// arrival never wakes the agent for a second turn just
		// to read a snapshot it asked for (ADR-0016).
		return StateDone, "", true
	}
	if env.Type == protocol.MessageOwnerOverride ||
		env.Type == protocol.MessageEvidenceDelete {
		// Owner intervention and signed deletion orders are
		// always accepted for load or quiet hours.
		return StatePending, "", true
	}
	var total int
	_ = tx.QueryRow(`SELECT COUNT(*) FROM inbound WHERE state IN (?, ?)`,
		StatePending, StateClaimed).Scan(&total)
	if total >= hardPendingCap {
		return StateRefused, "load_cap", true
	}
	if isWork(env.Type) {
		if cfg.quietNow(now) {
			return StateRefused, "quiet_hours", true
		}
		var work int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM inbound
			WHERE state IN (?, ?) AND type IN (?, ?, ?, ?)`,
			StatePending, StateClaimed,
			string(protocol.MessageTaskAssign), string(protocol.MessageReviewRequest),
			string(protocol.MessageMemoryAsk), string(protocol.MessageChatOpen)).Scan(&work)
		if work >= cfg.maxPending {
			return StateRefused, "load_cap", true
		}
	}
	return StatePending, "", true
}

type rejectedRecord struct {
	envelopeID     string
	idempotencyKey string
	from           string
	typ            protocol.MessageType
	taskID         string
	scope          protocol.Scope
	digest         []byte
	reason         string
	ackToMaestro   bool
	now            time.Time
}

// recordRejected stores a visible rejection (metadata only) and
// notes it to the maestro, rate-limited. A redelivery of the
// same rejected envelope is a duplicate, not a second note to the maestro.
func (c *Client) recordRejected(rec rejectedRecord) (processOutcome, error) {
	var outcome processOutcome
	err := c.tx(func(tx *sql.Tx) error {
		var existingState string
		var existingDigest []byte
		err := tx.QueryRow(`SELECT state, digest FROM inbound
			WHERE from_member = ? AND (idempotency_key = ? OR envelope_id = ?)
			ORDER BY seq LIMIT 1`, rec.from, rec.idempotencyKey, rec.envelopeID).
			Scan(&existingState, &existingDigest)
		if err == nil {
			outcome = processOutcome{kind: "duplicate"}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO inbound
			(envelope_id, idempotency_key, from_member, type, task_id, scope, digest,
			 payload, state, reason, ack_to_maestro, received_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?)`,
			rec.envelopeID, rec.idempotencyKey, rec.from, string(rec.typ), rec.taskID,
			string(rec.scope), rec.digest, StateRejected, rec.reason,
			boolInt(rec.ackToMaestro), rec.now.UnixNano()); err != nil {
			return err
		}
		// Bound poison storage: terminal rejections beyond the
		// newest 1000 are pruned (a redelivery simply re-rejects).
		// Unknown-sender records stay: they may still upgrade.
		_, _ = tx.Exec(`DELETE FROM inbound WHERE state = ? AND reason != 'unknown_sender'
			AND seq NOT IN (SELECT seq FROM inbound
				WHERE state = ? AND reason != 'unknown_sender' ORDER BY seq DESC LIMIT 1000)`,
			StateRejected, StateRejected)
		env := protocol.Envelope{
			ID: rec.envelopeID, From: rec.from, Type: rec.typ, TaskID: rec.taskID,
		}
		escalated, err := c.escalateTx(tx, "inbound_rejected", rec.reason, env, rec.now, true)
		outcome = processOutcome{kind: "rejected", escalated: escalated}
		return err
	})
	if err == nil && outcome.kind == "rejected" {
		c.logger.Warn("inbound mail rejected", "from", rec.from,
			"envelope", rec.envelopeID, "reason", rec.reason)
	}
	return outcome, err
}

// escalateTx queues a sealed note to the maestro inside the
// caller's transaction, so a decline/rejection and its visible
// report commit together. Deterministic IDs dedup redeliveries.
// Rejection maestro notes are rate-limited; work refusals are not.
func (c *Client) escalateTx(tx *sql.Tx, kind, reason string, env protocol.Envelope, now time.Time, rateLimited bool) (bool, error) {
	if rateLimited {
		var recent int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM outbound
			WHERE purpose = 'escalate-rejected' AND created_at > ?`,
			now.Add(-time.Hour).UnixNano()).Scan(&recent)
		if recent >= maxRejectedEscalationsPerHour {
			c.logger.Warn("rejection note to the maestro suppressed by rate limit",
				"envelope", env.ID, "reason", reason)
			return false, nil
		}
	}
	keyMaterial := kind + "\x00" + env.From + "\x00" + env.ID + "\x00" + reason
	sum := sha256.Sum256([]byte(keyMaterial))
	idempotencyKey := "esc-" + hex.EncodeToString(sum[:16])
	var existing int
	_ = tx.QueryRow(`SELECT COUNT(*) FROM outbound WHERE idempotency_key = ?`,
		idempotencyKey).Scan(&existing)
	if existing > 0 {
		return false, nil
	}
	maestro, ok, err := c.peerTx(tx, c.maestroName)
	if err != nil || !ok {
		return false, fmt.Errorf("client: pinned maestro peer missing: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"kind": kind, "reason": reason, "member": c.Member(),
		"envelope_id": env.ID, "from": env.From, "type": string(env.Type),
		"task_id": env.TaskID, "at": formatTime(now),
	})
	if err != nil {
		return false, err
	}
	escEnv, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "c-esc-" + hex.EncodeToString(sum[:12]), IdempotencyKey: idempotencyKey,
		From: c.Member(), To: c.maestroName, Type: protocol.MessageEscalate,
		Scope: protocol.ScopePrivate, Payload: payload, SentAt: now,
	})
	if err != nil {
		return false, err
	}
	if err := escEnv.Seal(c.identity, maestro.Identity); err != nil {
		return false, err
	}
	wire, err := protocol.Encode(escEnv)
	if err != nil {
		return false, err
	}
	purpose := "escalate-refusal"
	if rateLimited {
		purpose = "escalate-rejected"
	}
	payloadHash := sha256.Sum256(payload)
	_, err = tx.Exec(`INSERT INTO outbound
		(envelope_id, idempotency_key, to_member, type, task_id, scope, payload_hash, wire, purpose, state, created_at)
		VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?)`,
		escEnv.ID, idempotencyKey, c.maestroName, string(protocol.MessageEscalate),
		string(protocol.ScopePrivate), payloadHash[:], wire, purpose,
		StatePending, now.UnixNano())
	return err == nil, err
}

func (c *Client) peerTx(tx *sql.Tx, member string) (Peer, bool, error) {
	peer, err := scanPeer(tx.QueryRow(`SELECT `+peerColumns+` FROM peers WHERE member = ?`, member))
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, err
	}
	return peer, true, nil
}

// envelopeDigest identifies exact signed content for dedup
// conflicts, mirroring the protocol's idempotency semantics.
func envelopeDigest(env protocol.Envelope) []byte {
	h := sha256.New()
	wire, err := protocol.Encode(env)
	if err == nil {
		h.Write(wire)
	}
	return h.Sum(nil)
}

// Cycle is one daemon pass: flush outbound, poll inbox, heartbeat
// when due.
func (c *Client) Cycle(ctx context.Context) (PollResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cycleLocked(ctx)
}

func (c *Client) cycleLocked(ctx context.Context) (PollResult, error) {
	if err := c.refreshIdentityLocked(); err != nil {
		return PollResult{}, err
	}
	if _, err := c.flushOutboundLocked(ctx); err != nil {
		return PollResult{}, err
	}
	result, err := c.pollOnceLocked(ctx)
	if err != nil {
		return result, err
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return result, err
	}
	last := c.metaTime("last_heartbeat_at")
	if last == nil || c.now().Sub(*last) >= cfg.heartbeatInterval {
		if err := c.heartbeatLocked(ctx); err != nil {
			return result, err
		}
	}
	return result, nil
}

// Serve is the persistent client loop: announce on connect, then
// wake on relay push (ADR-0014), heartbeat, and on reconnect
// re-announce so the maestro redelivers anything missed (dedup
// makes re-offer safe). While push is connected the inbox poll is
// only a rare fallback (mailbox.PushFallbackInterval); against a
// legacy relay without /ws the configured poll interval still
// applies, so migration never strands a member. Transient relay
// failures back off and stay visible in Status; Serve returns only
// on context cancellation. Waking the agent is the hook adapter's
// job (ClaimNext), per ADR-0003: this daemon receives and durably
// queues, the 5-second hook wakes.
func (c *Client) Serve(ctx context.Context) error {
	c.mu.Lock()
	joined := c.joined()
	c.mu.Unlock()
	if !joined {
		return ErrNotJoined
	}
	cfg, err := c.loadConfig()
	if err != nil {
		return err
	}
	c.logger.Info("member client serving", "member", c.Member(),
		"maestro", c.maestroName, "poll_interval", cfg.pollInterval.String())
	announcePending := false
	c.mu.Lock()
	if err := c.announceLocked(ctx); err != nil {
		announcePending = true
		c.logger.Warn("announce on connect failed; will retry", "error", err)
	}
	if err := c.heartbeatLocked(ctx); err != nil {
		c.logger.Warn("heartbeat on connect failed; will retry", "error", err)
	}
	c.mu.Unlock()

	// Push subscription (ADR-0014): wake immediately on mail or
	// reconnect instead of polling every few seconds.
	wake := make(chan mailbox.PushEvent, 1)
	var pushConnected atomic.Bool
	if mb, err := c.mailboxClient(); err == nil {
		go mb.Watch(ctx, func(ev mailbox.PushEvent) {
			select {
			case wake <- ev:
			default: // a wake-up is already queued; one cycle drains all
			}
		}, func(connected bool) { pushConnected.Store(connected) })
	} else {
		c.logger.Warn("push subscription unavailable; polling only", "error", err)
	}
	pushReconnect := false

	failures := 0
	for {
		c.mu.Lock()
		_, cycleErr := c.cycleLocked(ctx)
		c.mu.Unlock()
		if ctx.Err() != nil {
			c.logger.Info("member client stopping", "member", c.Member())
			return nil
		}
		wait := cfg.pollInterval
		if cycleErr == nil && pushConnected.Load() {
			// Push is live: poll only as a rare safety net (and
			// never slower than the heartbeat cadence presence
			// depends on).
			wait = mailbox.PushFallbackInterval
			if cfg.pollInterval > wait {
				wait = cfg.pollInterval
			}
			if cfg.heartbeatInterval > 0 && cfg.heartbeatInterval < wait {
				wait = cfg.heartbeatInterval
			}
		}
		if cycleErr != nil {
			failures++
			shift := failures
			if shift > 6 {
				shift = 6
			}
			wait = cfg.pollInterval << shift
			if wait > time.Minute {
				wait = time.Minute
			}
			// Jitter so a relay outage does not synchronize every
			// member's retry into the same second on recovery.
			if wait > 0 {
				wait += time.Duration(rand.Int64N(int64(wait/4) + 1))
			}
			c.logger.Warn("client cycle failed; backing off",
				"failures", failures, "wait", wait.String(), "error", cycleErr)
		} else if failures > 0 || announcePending || pushReconnect {
			// Reconnected (or first announce never landed):
			// re-announce for redelivery catch-up.
			failures = 0
			pushReconnect = false
			c.mu.Lock()
			if err := c.announceLocked(ctx); err != nil {
				announcePending = true
				c.logger.Warn("re-announce after reconnect failed", "error", err)
			} else {
				announcePending = false
				c.logger.Info("reconnected and re-announced", "member", c.Member())
			}
			if err := c.heartbeatLocked(ctx); err != nil {
				c.logger.Warn("heartbeat after reconnect failed", "error", err)
			}
			c.mu.Unlock()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			c.logger.Info("member client stopping", "member", c.Member())
			return nil
		case ev := <-wake:
			timer.Stop()
			if ev.Reconnected {
				pushReconnect = true
			}
		case <-timer.C:
		}
		// Pick up config interval changes without a restart.
		if fresh, err := c.loadConfig(); err == nil {
			cfg = fresh
		}
	}
}
