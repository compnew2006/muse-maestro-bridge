package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WakeItem is one thing the maestro agent must be woken for:
// unread local mail, an open meaningful alert, or a task needing
// maestro action. Key is the dedup identity of the item.
type WakeItem struct {
	Key    string    `json:"key"`
	Kind   string    `json:"kind"` // inbox | alert | task
	From   string    `json:"from,omitempty"`
	Type   string    `json:"type,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// noisyAlertKinds never wake the agent by themselves: they recur
// on a timer and are surfaced in batch by the woken agent instead.
var noisyAlertKinds = map[string]bool{
	"anchor_due":  true,
	"stale_skill": true,
}

// ClaimWakeItems returns wake-worthy items not claimed within
// renotify, claiming each returned item durably. An item whose
// wake turn died unprocessed re-wakes after renotify instead of
// being lost; an item processed and acked (inbox-ack / ack-alert /
// task moved on) simply stops appearing.
func (s *Store) ClaimWakeItems(now time.Time, renotify time.Duration) ([]WakeItem, error) {
	if err := requireNow(now); err != nil {
		return nil, err
	}
	if renotify <= 0 {
		renotify = 30 * time.Minute
	}
	var items []WakeItem
	err := s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS wake_claims (
			key TEXT PRIMARY KEY, claimed_at INTEGER NOT NULL)`); err != nil {
			return err
		}
		var candidates []WakeItem
		rows, err := tx.Query(
			`SELECT seq, from_member, type, task_id, enqueued_at FROM queue
			 WHERE to_member = 'maestro' AND status = ? AND acked_at IS NULL
			 ORDER BY seq`, QueueLocal)
		if err != nil {
			return err
		}
		for rows.Next() {
			var seq, at int64
			var from, typ, taskID string
			if err := rows.Scan(&seq, &from, &typ, &taskID, &at); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, WakeItem{
				Key: fmt.Sprintf("inbox:%d", seq), Kind: "inbox",
				From: from, Type: typ, TaskID: taskID, At: fromNanos(at),
			})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.Query(
			`SELECT id, kind, member, detail, created_at FROM alerts
			 WHERE acknowledged_at IS NULL ORDER BY id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, at int64
			var kind, member, detail string
			if err := rows.Scan(&id, &kind, &member, &detail, &at); err != nil {
				rows.Close()
				return err
			}
			if noisyAlertKinds[kind] {
				continue
			}
			candidates = append(candidates, WakeItem{
				Key: fmt.Sprintf("alert:%d", id), Kind: "alert",
				From: member, Type: kind, Detail: detail, At: fromNanos(at),
			})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.Query(
			`SELECT task_id, state, assignee, updated_at FROM tasks
			 WHERE state IN (?, ?) ORDER BY updated_at`,
			TaskStuck, TaskAwaitingReview)
		if err != nil {
			return err
		}
		for rows.Next() {
			var taskID, state, assignee string
			var at int64
			if err := rows.Scan(&taskID, &state, &assignee, &at); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, WakeItem{
				Key:  fmt.Sprintf("task:%s:%s:%d", taskID, state, at),
				Kind: "task", From: assignee, Type: state,
				TaskID: taskID, At: fromNanos(at),
			})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		cutoff := nanos(now.Add(-renotify))
		for _, item := range candidates {
			var claimedAt int64
			err := tx.QueryRow(`SELECT claimed_at FROM wake_claims WHERE key = ?`,
				item.Key).Scan(&claimedAt)
			if err == nil && claimedAt > cutoff {
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.Exec(
				`INSERT INTO wake_claims (key, claimed_at) VALUES (?, ?)
				 ON CONFLICT(key) DO UPDATE SET claimed_at = excluded.claimed_at`,
				item.Key, nanos(now)); err != nil {
				return err
			}
			items = append(items, item)
		}
		return nil
	})
	return items, err
}
