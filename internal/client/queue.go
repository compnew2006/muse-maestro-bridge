package client

import (
	"database/sql"
	"fmt"
	"time"

	"wakilmesh/internal/protocol"
)

// Inbound is one queued/rejected/refused inbound envelope. Payload
// is the decrypted payload for accepted and refused mail; rejected
// mail carries metadata and Reason only.
type Inbound struct {
	Seq        int64
	EnvelopeID string
	From       string
	Type       protocol.MessageType
	TaskID     string
	Scope      protocol.Scope
	Payload    []byte
	State      string
	Reason     string
	ReceivedAt time.Time
	ClaimedAt  *time.Time
}

// Outbound is one queued/sent/failed outbound envelope.
type Outbound struct {
	Seq        int64
	EnvelopeID string
	To         string
	Type       protocol.MessageType
	TaskID     string
	State      string
	Attempts   int
	LastError  string
	CreatedAt  time.Time
	SentAt     *time.Time
}

// isWork reports whether a type is new work subject to the load
// cap and quiet hours. Replies, maestro notes, and owner override
// are always accepted as new work.
func isWork(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageTaskAssign, protocol.MessageReviewRequest, protocol.MessageMemoryAsk,
		protocol.MessageChatOpen:
		return true
	}
	return false
}

// claimPriority orders wake claims: owner override first, then
// replies/maestro notes, then new work; FIFO inside each class.
func claimPriority(typ protocol.MessageType) int {
	switch {
	case typ == protocol.MessageOwnerOverride:
		return 0
	case isWork(typ):
		return 2
	default:
		return 1
	}
}

// ClaimNext atomically claims the next wakeable message, exactly
// once across concurrent hook/CLI processes. It returns nil when
// nothing is wakeable: empty queue, concurrent cap reached, or
// only quiet-hours work waiting. Owner override sits outside both the
// cap and quiet hours. Expired claims (agent died mid-task) are
// reaped back to pending first.
func (c *Client) ClaimNext() (*Inbound, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, err := c.loadConfig()
	if err != nil {
		return nil, err
	}
	now := c.now().UTC()
	var claimed *Inbound
	err = c.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE inbound SET state = ?, claimed_at = NULL
			WHERE state = ? AND claimed_at IS NOT NULL AND claimed_at < ?`,
			StatePending, StateClaimed, now.Add(-cfg.claimTimeout).UnixNano()); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT seq, envelope_id, from_member, type, task_id, scope,
			payload, received_at FROM inbound WHERE state = ? ORDER BY seq`, StatePending)
		if err != nil {
			return err
		}
		var pending []Inbound
		for rows.Next() {
			var item Inbound
			var typ, scope string
			var received int64
			if err := rows.Scan(&item.Seq, &item.EnvelopeID, &item.From, &typ,
				&item.TaskID, &scope, &item.Payload, &received); err != nil {
				rows.Close()
				return err
			}
			item.Type = protocol.MessageType(typ)
			item.Scope = protocol.Scope(scope)
			item.State = StatePending
			item.ReceivedAt = time.Unix(0, received).UTC()
			pending = append(pending, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(pending) == 0 {
			return nil
		}
		var claimedCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM inbound WHERE state = ?`,
			StateClaimed).Scan(&claimedCount); err != nil {
			return err
		}
		quiet := cfg.quietNow(now)
		var pick *Inbound
		for i := range pending {
			item := &pending[i]
			if item.Type == protocol.MessageOwnerOverride {
				if pick == nil || claimPriority(item.Type) < claimPriority(pick.Type) {
					pick = item
				}
				continue
			}
			if claimedCount >= cfg.maxConcurrent {
				continue
			}
			if quiet && isWork(item.Type) {
				continue
			}
			if pick == nil || claimPriority(item.Type) < claimPriority(pick.Type) {
				pick = item
			}
		}
		if pick == nil {
			return nil
		}
		result, err := tx.Exec(`UPDATE inbound SET state = ?, claimed_at = ?
			WHERE seq = ? AND state = ?`,
			StateClaimed, now.UnixNano(), pick.Seq, StatePending)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return nil // another process claimed it; next tick retries
		}
		pick.State = StateClaimed
		claimedAt := now
		pick.ClaimedAt = &claimedAt
		claimed = pick
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// Done marks a claimed message handled. The agent sends any reply
// separately (Send) before or after; Done only ends the claim.
func (c *Client) Done(envelopeID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	result, err := c.db.Exec(`UPDATE inbound SET state = ?, done_at = ?
		WHERE seq = (SELECT seq FROM inbound WHERE envelope_id = ? AND state = ? ORDER BY seq LIMIT 1)`,
		StateDone, c.now().UTC().UnixNano(), envelopeID, StateClaimed)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return fmt.Errorf("client: %s is not claimed", envelopeID)
	}
	return nil
}

// Release returns a claimed message to pending for the next wake.
func (c *Client) Release(envelopeID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	result, err := c.db.Exec(`UPDATE inbound SET state = ?, claimed_at = NULL
		WHERE seq = (SELECT seq FROM inbound WHERE envelope_id = ? AND state = ? ORDER BY seq LIMIT 1)`,
		StatePending, envelopeID, StateClaimed)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return fmt.Errorf("client: %s is not claimed", envelopeID)
	}
	return nil
}

// TouchClaim renews a claim so long work is not reaped and woken
// twice.
func (c *Client) TouchClaim(envelopeID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	result, err := c.db.Exec(`UPDATE inbound SET claimed_at = ?
		WHERE seq = (SELECT seq FROM inbound WHERE envelope_id = ? AND state = ? ORDER BY seq LIMIT 1)`,
		c.now().UTC().UnixNano(), envelopeID, StateClaimed)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return fmt.Errorf("client: %s is not claimed", envelopeID)
	}
	return nil
}

// Queue lists inbound records oldest first (pending, claimed,
// done, not accepted, rejected), so declines and rejections stay
// visible to the operator.
func (c *Client) Queue(limit int) ([]Inbound, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := c.db.Query(`SELECT seq, envelope_id, from_member, type, task_id, scope,
		payload, state, reason, received_at, claimed_at
		FROM inbound ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Inbound
	for rows.Next() {
		var item Inbound
		var typ, scope string
		var received int64
		var claimed sql.NullInt64
		if err := rows.Scan(&item.Seq, &item.EnvelopeID, &item.From, &typ, &item.TaskID,
			&scope, &item.Payload, &item.State, &item.Reason, &received, &claimed); err != nil {
			return nil, err
		}
		item.Type = protocol.MessageType(typ)
		item.Scope = protocol.Scope(scope)
		item.ReceivedAt = time.Unix(0, received).UTC()
		if claimed.Valid {
			at := time.Unix(0, claimed.Int64).UTC()
			item.ClaimedAt = &at
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// Outbound lists outbound records oldest first.
func (c *Client) Outbound(limit int) ([]Outbound, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := c.db.Query(`SELECT seq, envelope_id, to_member, type, task_id, state,
		attempts, last_error, created_at, sent_at
		FROM outbound ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Outbound
	for rows.Next() {
		var item Outbound
		var typ string
		var created int64
		var sent sql.NullInt64
		if err := rows.Scan(&item.Seq, &item.EnvelopeID, &item.To, &typ, &item.TaskID,
			&item.State, &item.Attempts, &item.LastError, &created, &sent); err != nil {
			return nil, err
		}
		item.Type = protocol.MessageType(typ)
		item.CreatedAt = time.Unix(0, created).UTC()
		if sent.Valid {
			at := time.Unix(0, sent.Int64).UTC()
			item.SentAt = &at
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
