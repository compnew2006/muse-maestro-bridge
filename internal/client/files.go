package client

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
)

// ArtifactNotice is the maestro's allocation/completion notice for
// an upload, parsed from its note to the maestro detail.
type ArtifactNotice struct {
	ArtifactID string `json:"artifact_id"`
	Version    int    `json:"version"`
	State      string `json:"state"`
	Conflict   bool   `json:"conflict"`
}

// ReceivedArtifact is one distribution's local assembly state.
type ReceivedArtifact struct {
	ArtifactID string
	Version    int
	Name       string
	Mode       files.Mode
	Size       int64
	SHA256     string
	State      string // receiving | complete | reference | conflict | failed
	Path       string
	Reference  string
	Reason     string
}

// FilesRoot is where received artifacts land: beside the client
// database, under files/<artifact>/v<version>/<name>.
func (c *Client) FilesRoot() string {
	return filepath.Join(filepath.Dir(c.dbPath), "files")
}

// UploadArtifact sends a transfer-mode artifact to the maestro
// canonical home: manifest, wait for the allocated version notice,
// then chunks. The maestro daemon must be polling; wait bounds the
// allocation wait. idempotencyPrefix makes a retry of the same
// upload dedup instead of allocating a second version.
func (c *Client) UploadArtifact(ctx context.Context, artifactID, name string, baseVersion int,
	taskID string, data []byte, idempotencyPrefix string, wait time.Duration) (ArtifactNotice, error) {
	manifest, chunks, err := files.Split(artifactID, name, baseVersion, data)
	if err != nil {
		return ArtifactNotice{}, err
	}
	notice, err := c.sendManifestAndWait(ctx, manifest, taskID, idempotencyPrefix, wait)
	if err != nil {
		return ArtifactNotice{}, err
	}
	for _, chunk := range chunks {
		chunk.Version = notice.Version
		payload, err := files.MarshalChunk(chunk)
		if err != nil {
			return ArtifactNotice{}, err
		}
		if _, err := c.Send(ctx, SendParams{
			To: c.maestroName, Type: protocol.MessageFileChunk, TaskID: taskID,
			Payload: payload, IdempotencyKey: fmt.Sprintf("%s:chunk:%d", idempotencyPrefix, chunk.Index),
		}); err != nil {
			return ArtifactNotice{}, err
		}
	}
	if len(chunks) == 0 {
		return notice, nil
	}
	// Best-effort completion notice; the upload is durably queued
	// either way and the maestro record is the truth.
	final, err := c.waitArtifactNotice(ctx, artifactID, notice.Version, wait, "", true)
	if err != nil {
		return notice, nil
	}
	return final, nil
}

// ReferenceArtifact registers a reference-mode artifact (metadata
// and hash only) with the maestro canonical home.
func (c *Client) ReferenceArtifact(ctx context.Context, artifactID, name string, baseVersion int,
	taskID string, size int64, sha256Hex, locator, idempotencyPrefix string, wait time.Duration) (ArtifactNotice, error) {
	manifest, err := files.ReferenceManifest(artifactID, name, baseVersion, size, sha256Hex, locator)
	if err != nil {
		return ArtifactNotice{}, err
	}
	return c.sendManifestAndWait(ctx, manifest, taskID, idempotencyPrefix, wait)
}

func (c *Client) sendManifestAndWait(ctx context.Context, manifest files.Manifest,
	taskID, idempotencyPrefix string, wait time.Duration) (ArtifactNotice, error) {
	if idempotencyPrefix == "" {
		return ArtifactNotice{}, fmt.Errorf("client: artifact upload needs an idempotency prefix")
	}
	payload, err := files.MarshalManifest(manifest)
	if err != nil {
		return ArtifactNotice{}, err
	}
	sent, err := c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageFileManifest, TaskID: taskID,
		Payload: payload, IdempotencyKey: idempotencyPrefix + ":manifest",
	})
	if err != nil {
		return ArtifactNotice{}, err
	}
	// Bind the wait to this manifest envelope: on a same-prefix
	// retry Send dedups locally (the maestro never sees the
	// manifest again), and the allocation notice from the first
	// attempt — already consumed and marked done — is the only
	// record of the allocated version. Scanning it by its exact
	// notice key resumes the upload without ever mistaking an
	// earlier upload's notice for this one.
	return c.waitArtifactNotice(ctx, manifest.ArtifactID, 0, wait, sent.Envelope.ID, false)
}

// RequestArtifact asks the maestro to distribute a version
// (0 = canonical). The distribution arrives as file.manifest +
// file.chunk envelopes and assembles under FilesRoot.
func (c *Client) RequestArtifact(ctx context.Context, artifactID string, version int, idempotencyKey string) (SendResult, error) {
	payload, err := files.MarshalRequest(files.Request{ArtifactID: artifactID, Version: version})
	if err != nil {
		return SendResult{}, err
	}
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageFileRequest,
		Payload: payload, IdempotencyKey: idempotencyKey,
	})
}

// waitArtifactNotice polls the relay and scans inbound note to the maestro
// notices for this artifact (version 0 = any). The notice is
// marked done once consumed. manifestEnvelopeID, when set, binds
// the scan to the notice keyed by that manifest envelope (the
// allocation wait, including an already-consumed done notice so a
// same-idempotency-key retry resumes); completionOnly restricts
// the scan to complete/conflict notices (the post-chunk wait, so
// a done allocation notice is never mistaken for completion).
func (c *Client) waitArtifactNotice(ctx context.Context, artifactID string, version int, wait time.Duration, manifestEnvelopeID string, completionOnly bool) (ArtifactNotice, error) {
	if wait <= 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		if notice, found, err := c.scanArtifactNotice(artifactID, version, manifestEnvelopeID, completionOnly); err != nil {
			return ArtifactNotice{}, err
		} else if found {
			return notice, nil
		}
		if time.Now().After(deadline) {
			return ArtifactNotice{}, fmt.Errorf(
				"client: no artifact allocation notice for %q within %s (is the maestro polling? the manifest stays queued)",
				artifactID, wait)
		}
		if _, err := c.PollOnce(ctx); err != nil {
			// Transient relay failure: keep waiting until deadline.
			select {
			case <-ctx.Done():
				return ArtifactNotice{}, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ArtifactNotice{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *Client) scanArtifactNotice(artifactID string, version int, manifestEnvelopeID string, completionOnly bool) (ArtifactNotice, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Done notices are scanned too: a consumed allocation notice
	// is how a same-idempotency-key re-upload learns its version
	// (the binding below keeps that from matching a stale notice
	// of an earlier upload). Payloads of done rows are retained.
	rows, err := c.db.Query(`SELECT seq, payload, idempotency_key FROM inbound
		WHERE type = ? AND state IN (?, ?, ?) ORDER BY seq`,
		string(protocol.MessageEscalate), StatePending, StateClaimed, StateDone)
	if err != nil {
		return ArtifactNotice{}, false, err
	}
	type candidate struct {
		seq    int64
		notice ArtifactNotice
	}
	var found *candidate
	for rows.Next() {
		var seq int64
		var payload []byte
		var idempotencyKey string
		if err := rows.Scan(&seq, &payload, &idempotencyKey); err != nil {
			rows.Close()
			return ArtifactNotice{}, false, err
		}
		var esc struct {
			Kind   string `json:"kind"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(payload, &esc) != nil {
			continue
		}
		switch esc.Kind {
		case "artifact_allocated":
			if completionOnly {
				continue
			}
		case "artifact_complete", "artifact_conflict":
		default:
			continue
		}
		if manifestEnvelopeID != "" &&
			idempotencyKey != "file-notice:"+manifestEnvelopeID+":"+esc.Kind {
			continue
		}
		var notice ArtifactNotice
		if json.Unmarshal([]byte(esc.Detail), &notice) != nil {
			continue
		}
		if notice.ArtifactID != artifactID || (version != 0 && notice.Version != version) {
			continue
		}
		// For the allocation wait (version 0) an allocated notice
		// is enough; a completion notice also carries the version.
		found = &candidate{seq: seq, notice: notice}
		break
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ArtifactNotice{}, false, err
	}
	if found == nil {
		return ArtifactNotice{}, false, nil
	}
	if _, err := c.db.Exec(`UPDATE inbound SET state = ?, done_at = ? WHERE seq = ?`,
		StateDone, c.now().UTC().UnixNano(), found.seq); err != nil {
		return ArtifactNotice{}, false, err
	}
	return found.notice, true, nil
}

// ReceivedArtifacts lists local distribution assembly states.
func (c *Client) ReceivedArtifacts() ([]ReceivedArtifact, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows, err := c.db.Query(`SELECT artifact_id, version, name, mode, size, sha256,
		state, path, reference, reason FROM file_inbound ORDER BY artifact_id, version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReceivedArtifact
	for rows.Next() {
		var r ReceivedArtifact
		var mode string
		if err := rows.Scan(&r.ArtifactID, &r.Version, &r.Name, &mode, &r.Size, &r.SHA256,
			&r.State, &r.Path, &r.Reference, &r.Reason); err != nil {
			return nil, err
		}
		r.Mode = files.Mode(mode)
		out = append(out, r)
	}
	return out, rows.Err()
}

// applyInboundFileTx records one distribution envelope inside the
// inbound transaction and reports whether it should wake the agent
// (completion or reference), with the wake payload replaced by a
// summary. Intermediate chunks return wake=false.
func (c *Client) applyInboundFileTx(tx *sql.Tx, env protocol.Envelope, payload []byte, now time.Time) (bool, error) {
	switch env.Type {
	case protocol.MessageFileManifest:
		m, err := files.ParseManifest(payload)
		if err != nil {
			return false, err
		}
		if m.Version == 0 {
			return false, fmt.Errorf("client: distribution manifest without version")
		}
		state := "receiving"
		if m.Mode == files.ModeReference {
			state = "reference"
		}
		if _, err := tx.Exec(`INSERT INTO file_inbound
			(artifact_id, version, name, mode, size, sha256, chunk_count, reference, state, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (artifact_id, version) DO UPDATE SET
				name = excluded.name, mode = excluded.mode, size = excluded.size,
				sha256 = excluded.sha256, chunk_count = excluded.chunk_count,
				reference = excluded.reference, updated_at = excluded.updated_at`,
			m.ArtifactID, m.Version, m.Name, string(m.Mode), m.Size, m.SHA256,
			m.ChunkCount, m.Reference, state, now.UnixNano()); err != nil {
			return false, err
		}
		if m.Mode == files.ModeReference {
			return true, c.fileWakeSummaryTx(tx, env, m.ArtifactID, m.Version, "reference", "")
		}
		// Chunks may have arrived first; try to assemble now.
		return c.tryAssembleTx(tx, env, m.ArtifactID, m.Version, now)
	case protocol.MessageFileChunk:
		chunk, err := files.ParseChunk(payload)
		if err != nil {
			return false, err
		}
		if chunk.Version == 0 {
			return false, fmt.Errorf("client: distribution chunk without version")
		}
		var existingHash string
		err = tx.QueryRow(`SELECT sha256 FROM file_chunks
			WHERE artifact_id = ? AND version = ? AND idx = ?`,
			chunk.ArtifactID, chunk.Version, chunk.Index).Scan(&existingHash)
		switch {
		case err == nil:
			if existingHash != chunk.SHA256 {
				return false, fmt.Errorf("%w: chunk %d of %s v%d already stored differently",
					files.ErrConflict, chunk.Index, chunk.ArtifactID, chunk.Version)
			}
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.Exec(`INSERT INTO file_chunks
				(artifact_id, version, idx, sha256, data) VALUES (?, ?, ?, ?, ?)`,
				chunk.ArtifactID, chunk.Version, chunk.Index, chunk.SHA256, chunk.Data); err != nil {
				return false, err
			}
		default:
			return false, err
		}
		return c.tryAssembleTx(tx, env, chunk.ArtifactID, chunk.Version, now)
	}
	return false, nil
}

func (c *Client) tryAssembleTx(tx *sql.Tx, env protocol.Envelope, artifactID string, version int, now time.Time) (bool, error) {
	var name, mode, sha, state string
	var size int64
	var chunkCount int
	err := tx.QueryRow(`SELECT name, mode, size, sha256, chunk_count, state
		FROM file_inbound WHERE artifact_id = ? AND version = ?`, artifactID, version).
		Scan(&name, &mode, &size, &sha, &chunkCount, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // manifest not here yet; chunk is stored
	}
	if err != nil {
		return false, err
	}
	if state == "complete" {
		return false, nil
	}
	rows, err := tx.Query(`SELECT idx, sha256, data FROM file_chunks
		WHERE artifact_id = ? AND version = ? ORDER BY idx`, artifactID, version)
	if err != nil {
		return false, err
	}
	chunks := map[int]files.Chunk{}
	for rows.Next() {
		var chunk files.Chunk
		chunk.ArtifactID, chunk.Version = artifactID, version
		if err := rows.Scan(&chunk.Index, &chunk.SHA256, &chunk.Data); err != nil {
			rows.Close()
			return false, err
		}
		chunks[chunk.Index] = chunk
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(chunks) < chunkCount {
		return false, nil
	}
	manifest := files.Manifest{
		ArtifactID: artifactID, Name: name, Mode: files.Mode(mode),
		Size: size, SHA256: sha, ChunkCount: chunkCount,
		ChunkSize: files.ChunkBytes, Version: version,
	}
	content, err := files.Assemble(manifest, chunks)
	if err != nil {
		if _, uerr := tx.Exec(`UPDATE file_inbound SET state = 'failed', reason = ?, updated_at = ?
			WHERE artifact_id = ? AND version = ?`,
			err.Error(), now.UnixNano(), artifactID, version); uerr != nil {
			return false, uerr
		}
		return true, c.fileWakeSummaryTx(tx, env, artifactID, version, "failed", err.Error())
	}
	rel := filepath.Join(artifactID, fmt.Sprintf("v%d", version), filepath.FromSlash(name))
	target := filepath.Join(c.FilesRoot(), rel)
	if err := files.WriteAssembled(c.FilesRoot(), filepath.ToSlash(rel), content); err != nil {
		state := "failed"
		if errors.Is(err, files.ErrConflict) {
			state = "conflict"
		}
		if _, uerr := tx.Exec(`UPDATE file_inbound SET state = ?, reason = ?, updated_at = ?
			WHERE artifact_id = ? AND version = ?`,
			state, err.Error(), now.UnixNano(), artifactID, version); uerr != nil {
			return false, uerr
		}
		return true, c.fileWakeSummaryTx(tx, env, artifactID, version, state, err.Error())
	}
	if _, err := tx.Exec(`UPDATE file_inbound SET state = 'complete', path = ?, reason = '', updated_at = ?
		WHERE artifact_id = ? AND version = ?`,
		target, now.UnixNano(), artifactID, version); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM file_chunks WHERE artifact_id = ? AND version = ?`,
		artifactID, version); err != nil {
		return false, err
	}
	return true, c.fileWakeSummaryTx(tx, env, artifactID, version, "complete", target)
}

// fileWakeSummaryTx replaces the wake envelope's payload with a
// compact summary (the chunk bytes are not the agent's message).
func (c *Client) fileWakeSummaryTx(tx *sql.Tx, env protocol.Envelope, artifactID string, version int, state, detail string) error {
	summary, err := json.Marshal(map[string]any{
		"kind": "artifact_received", "artifact_id": artifactID,
		"version": version, "state": state, "detail": detail,
		"files_root": c.FilesRoot(),
	})
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE inbound SET payload = ?
		WHERE from_member = ? AND envelope_id = ?`, summary, env.From, env.ID)
	return err
}
