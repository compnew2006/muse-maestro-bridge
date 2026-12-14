package client

// Signed evidence deletion orders (ADR-0013). The maestro orders
// this member to delete its local copies of a closed task's
// evidence; the client executes against its own store only —
// inbound payloads, outbound wire copies, assembled artifact
// chunks/records/files — and queues a signed evidence.deleted
// acknowledgement with the counts. The wake payload is a summary
// telling the agent to clear its own memory/chat/external copies
// under the skill obligation: the client cannot reach those, and
// the acknowledgement never claims it did (scope client_store).

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wakilmesh/internal/evidence"
	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
)

// StateDeleted marks an outbound record whose wire copy a signed
// deletion order destroyed. It never flushes.
const StateDeleted = "deleted"

type artifactRef struct {
	id      string
	version int
}

// executeEvidenceDeleteTx applies one verified order inside the
// inbound transaction and queues the signed acknowledgement in
// the same transaction, so deletion and ack commit or roll back
// together. Assembled files are removed before commit (the same
// crash posture as artifact assembly): a crash redelivers the
// order, re-execution is idempotent, and the repeat ack
// truthfully reports what that pass deleted.
func (c *Client) executeEvidenceDeleteTx(tx *sql.Tx, env protocol.Envelope, order evidence.Delete, now time.Time) error {
	// Artifact references distributed under this task, gathered
	// before their manifest payloads are nulled.
	refs, err := taskArtifactRefsTx(tx, order.TaskID)
	if err != nil {
		return err
	}
	shared, err := sharedArtifactRefsTx(tx, order.TaskID, refs)
	if err != nil {
		return err
	}

	// Inbound payloads for the task (the order itself and prior
	// order summaries are metadata and stay as the record).
	res, err := tx.Exec(
		`UPDATE inbound SET payload = NULL,
		   state = CASE WHEN state IN (?, ?) THEN ? ELSE state END,
		   reason = CASE WHEN state IN (?, ?) THEN 'evidence_deleted' ELSE reason END,
		   done_at = CASE WHEN state IN (?, ?) THEN ? ELSE done_at END
		 WHERE task_id = ? AND payload IS NOT NULL
		   AND envelope_id != ? AND type != ?`,
		StatePending, StateClaimed, StateDone,
		StatePending, StateClaimed,
		StatePending, StateClaimed, now.UnixNano(),
		order.TaskID, env.ID, string(protocol.MessageEvidenceDelete))
	if err != nil {
		return err
	}
	inboundDeleted, _ := res.RowsAffected()

	// Outbound wire copies for the task (prior deletion
	// acknowledgements stay: they are the deletion record, and
	// their payload is counts, not evidence).
	res, err = tx.Exec(
		`UPDATE outbound SET wire = '', payload_hash = '', state = ?,
		   last_error = 'evidence deleted by signed maestro order'
		 WHERE task_id = ? AND type != ? AND length(wire) > 0`,
		StateDeleted, order.TaskID, string(protocol.MessageEvidenceDeleted))
	if err != nil {
		return err
	}
	outboundDeleted, _ := res.RowsAffected()

	// Assembled artifacts distributed under this task, unless
	// another task's distribution references the same version.
	filesDeleted, recordsDeleted, sharedSkipped := 0, 0, 0
	for _, ref := range refs {
		if shared[ref] {
			sharedSkipped++
			continue
		}
		var path string
		err := tx.QueryRow(
			`SELECT path FROM file_inbound WHERE artifact_id = ? AND version = ?`,
			ref.id, ref.version).Scan(&path)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			if path != "" {
				removed, err := c.removeAssembledFile(path)
				if err != nil {
					return err
				}
				if removed {
					filesDeleted++
				}
			}
			if _, err := tx.Exec(
				`DELETE FROM file_chunks WHERE artifact_id = ? AND version = ?`,
				ref.id, ref.version); err != nil {
				return err
			}
			res, err := tx.Exec(
				`DELETE FROM file_inbound WHERE artifact_id = ? AND version = ?`,
				ref.id, ref.version)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				recordsDeleted++
			}
		}
	}

	detail := ""
	if sharedSkipped > 0 {
		detail = fmt.Sprintf("%d artifact version(s) kept: also distributed under another task", sharedSkipped)
	}
	// Counts are exact up to the protocol bound
	// (evidence.MaxDeletedCount); beyond it they are capped and
	// the cap is stated in the ack detail, never silent.
	if inboundDeleted > evidence.MaxDeletedCount ||
		outboundDeleted > evidence.MaxDeletedCount ||
		int64(filesDeleted) > evidence.MaxDeletedCount ||
		int64(recordsDeleted) > evidence.MaxDeletedCount {
		if detail != "" {
			detail += "; "
		}
		detail += fmt.Sprintf(
			"counts capped at %d (actual inbound=%d outbound=%d artifact_files=%d artifact_records=%d)",
			evidence.MaxDeletedCount, inboundDeleted, outboundDeleted,
			filesDeleted, recordsDeleted)
	}
	ack := evidence.Deleted{
		TaskID: order.TaskID, OrderEnvelopeID: env.ID,
		Scope:                  evidence.ScopeClientStore,
		InboundDeleted:         capCount(inboundDeleted),
		OutboundDeleted:        capCount(outboundDeleted),
		ArtifactFilesDeleted:   capCount(int64(filesDeleted)),
		ArtifactRecordsDeleted: capCount(int64(recordsDeleted)),
		CompletedAt:            now,
		Detail:                 detail,
	}
	if err := c.queueEvidenceDeletedTx(tx, ack, now); err != nil {
		return err
	}

	// Wake the agent with the summary and its remaining
	// obligation; the order payload itself is replaced so the
	// wake carries counts, not a second copy of anything.
	summary, err := json.Marshal(map[string]any{
		"kind": "evidence_deleted_locally", "task_id": order.TaskID,
		"reason": order.Reason, "closed_at": order.ClosedAt.Format(time.RFC3339),
		"scope":                    evidence.ScopeClientStore,
		"inbound_deleted":          ack.InboundDeleted,
		"outbound_deleted":         ack.OutboundDeleted,
		"artifact_files_deleted":   ack.ArtifactFilesDeleted,
		"artifact_records_deleted": ack.ArtifactRecordsDeleted,
		"detail":                   detail,
		"obligation": "the client store copies are deleted and acknowledged; " +
			"now delete your own memory, chat, and external copies of this task's " +
			"evidence under the skill (wakilmesh evidence deletion). The " +
			"acknowledgement covers the client store only.",
	})
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`UPDATE inbound SET payload = ? WHERE from_member = ? AND envelope_id = ?`,
		summary, env.From, env.ID)
	return err
}

// capCount bounds one ack count at the protocol maximum; the
// caller states any capping in the ack detail.
func capCount(n int64) int {
	if n > evidence.MaxDeletedCount {
		return evidence.MaxDeletedCount
	}
	if n < 0 {
		return 0
	}
	return int(n)
}

// taskArtifactRefsTx collects artifact versions whose manifest or
// chunk distributions arrived under the task.
func taskArtifactRefsTx(tx *sql.Tx, taskID string) ([]artifactRef, error) {
	rows, err := tx.Query(
		`SELECT type, payload FROM inbound
		 WHERE task_id = ? AND payload IS NOT NULL AND type IN (?, ?)`,
		taskID, string(protocol.MessageFileManifest), string(protocol.MessageFileChunk))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[artifactRef]bool{}
	var refs []artifactRef
	for rows.Next() {
		var typ string
		var payload []byte
		if err := rows.Scan(&typ, &payload); err != nil {
			return nil, err
		}
		var ref artifactRef
		switch protocol.MessageType(typ) {
		case protocol.MessageFileManifest:
			m, err := files.ParseManifest(payload)
			if err != nil {
				continue
			}
			ref = artifactRef{m.ArtifactID, m.Version}
		case protocol.MessageFileChunk:
			chunk, err := files.ParseChunk(payload)
			if err != nil {
				continue
			}
			ref = artifactRef{chunk.ArtifactID, chunk.Version}
		}
		if ref.id != "" && ref.version > 0 && !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	return refs, rows.Err()
}

// sharedArtifactRefsTx marks refs also distributed under a
// different task; deleting those would destroy the other task's
// local copy.
func sharedArtifactRefsTx(tx *sql.Tx, taskID string, refs []artifactRef) (map[artifactRef]bool, error) {
	shared := map[artifactRef]bool{}
	if len(refs) == 0 {
		return shared, nil
	}
	rows, err := tx.Query(
		`SELECT payload FROM inbound
		 WHERE task_id != ? AND payload IS NOT NULL AND type = ?`,
		taskID, string(protocol.MessageFileManifest))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[artifactRef]bool{}
	for _, ref := range refs {
		want[ref] = true
	}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		m, err := files.ParseManifest(payload)
		if err != nil {
			continue
		}
		ref := artifactRef{m.ArtifactID, m.Version}
		if want[ref] {
			shared[ref] = true
		}
	}
	return shared, rows.Err()
}

// removeAssembledFile deletes one assembled artifact file, only
// a regular file under the files root (no symlink traversal).
func (c *Client) removeAssembledFile(path string) (bool, error) {
	root := c.FilesRoot()
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, fmt.Errorf("client: assembled artifact path %q outside files root; refusing deletion order step", path)
	}
	info, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("client: assembled artifact path %q is not a regular file; refusing deletion order step", path)
	}
	if err := os.Remove(abs); err != nil {
		return false, err
	}
	return true, nil
}

// queueEvidenceDeletedTx seals and queues the signed
// acknowledgement to the maestro inside tx. The idempotency key
// derives from the order envelope, so a redelivered order that
// somehow re-executes cannot queue a second ack for it.
func (c *Client) queueEvidenceDeletedTx(tx *sql.Tx, ack evidence.Deleted, now time.Time) error {
	payload, err := evidence.MarshalDeleted(ack)
	if err != nil {
		return err
	}
	maestro, ok, err := c.peerTx(tx, c.maestroName)
	if err != nil || !ok {
		return fmt.Errorf("client: pinned maestro peer missing: %v", err)
	}
	sum := sha256.Sum256([]byte("evidence-deleted\x00" + ack.OrderEnvelopeID))
	idempotencyKey := "evidence-deleted:" + ack.OrderEnvelopeID
	ackEnv, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "c-evdel-" + hex.EncodeToString(sum[:12]), IdempotencyKey: idempotencyKey,
		From: c.Member(), To: c.maestroName, Type: protocol.MessageEvidenceDeleted,
		TaskID: ack.TaskID, Scope: protocol.ScopePrivate, Payload: payload, SentAt: now,
	})
	if err != nil {
		return err
	}
	if err := ackEnv.Seal(c.identity, maestro.Identity); err != nil {
		return err
	}
	wire, err := protocol.Encode(ackEnv)
	if err != nil {
		return err
	}
	payloadHash := sha256.Sum256(payload)
	_, err = tx.Exec(
		`INSERT INTO outbound
		 (envelope_id, idempotency_key, to_member, type, task_id, scope, payload_hash, wire, purpose, state, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'evidence-deleted', ?, ?)
		 ON CONFLICT(idempotency_key) DO NOTHING`,
		ackEnv.ID, idempotencyKey, c.maestroName, string(protocol.MessageEvidenceDeleted),
		ack.TaskID, string(protocol.ScopePrivate), payloadHash[:], wire, StatePending, now.UnixNano())
	return err
}

// checkpointWAL truncates the WAL after a deletion so deleted
// payloads do not linger in the write-ahead log. Best effort.
func (c *Client) checkpointWAL() {
	_, _ = c.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
}
