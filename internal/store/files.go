package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
)

// Artifact version states. A version is receiving while chunks
// arrive, complete once assembled and hash-verified, conflict when
// it was based on a stale base (kept, visible, never canonical
// without an explicit resolution accept), accepted when it became
// the canonical copy, rejected by decision, or reference when only
// metadata travelled.
const (
	ArtifactReceiving = "receiving"
	ArtifactComplete  = "complete"
	ArtifactConflict  = "conflict"
	ArtifactAccepted  = "accepted"
	ArtifactRejected  = "rejected"
	ArtifactReference = "reference"
)

// ErrNoCanonicalVersion reports an artifact with no accepted
// version yet: complete is not canonical.
var ErrNoCanonicalVersion = errors.New("store: artifact has no canonical (accepted) version")

// ErrArtifactContentPurged reports a version whose content was
// removed by an owner-approved evidence purge (ADR-0012). The
// version record, size, and SHA-256 remain; the bytes do not.
var ErrArtifactContentPurged = errors.New("store: artifact content was purged by owner-approved evidence purge; hash and metadata remain")

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// FileEvent is the parsed file payload the maestro read out of an
// envelope addressed to it, applied in the accept transaction.
type FileEvent struct {
	Manifest *files.Manifest
	Chunk    *files.Chunk
}

// FileOutcome reports what a file envelope did in the record.
type FileOutcome struct {
	ArtifactID string
	Version    int
	State      string
	Conflict   bool
	Complete   bool
}

// ArtifactVersion is one submitted version's record (no content;
// CanonicalArtifact / ArtifactVersionContent fetch bytes).
type ArtifactVersion struct {
	ArtifactID     string
	Version        int
	BaseVersion    int
	Mode           files.Mode
	Size           int64
	SHA256         string
	ChunkCount     int
	State          string
	Conflict       bool
	SubmittedBy    string
	TaskID         string
	Reference      string
	CreatedAt      time.Time
	CompletedAt    *time.Time
	DecidedBy      string
	DecisionReason string
}

// Artifact is the registry entry plus its full version history.
type Artifact struct {
	ArtifactID       string
	Name             string
	CanonicalVersion int
	CreatedBy        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Versions         []ArtifactVersion
}

// applyFileEventTx records a manifest (allocating the next version
// and deciding conflict against the canonical base) or a chunk
// (storing it, and on the last one assembling + hash-verifying
// into the version's content). It runs inside the accept
// transaction after authentication and dedup. A refusal here rolls
// the acceptance back: the envelope is not queued and its
// idempotency key is not burned, so a corrected resend works; the
// maestro layer audits the rejection reason.
func applyFileEventTx(tx *sql.Tx, env protocol.Envelope, event FileEvent, now time.Time) (FileOutcome, error) {
	switch {
	case event.Manifest != nil && event.Chunk == nil:
		return applyManifestTx(tx, env, *event.Manifest, now)
	case event.Chunk != nil && event.Manifest == nil:
		return applyChunkTx(tx, env, *event.Chunk, now)
	default:
		return FileOutcome{}, fmt.Errorf("store: file event needs exactly one of manifest/chunk")
	}
}

func applyManifestTx(tx *sql.Tx, env protocol.Envelope, m files.Manifest, now time.Time) (FileOutcome, error) {
	if err := m.Validate(); err != nil {
		return FileOutcome{}, err
	}
	if m.Version != 0 {
		return FileOutcome{}, fmt.Errorf("%w: upload manifest must not claim a version (the maestro allocates)", files.ErrInvalidPayload)
	}
	var name string
	var canonical int
	err := tx.QueryRow(`SELECT name, canonical_version FROM artifacts WHERE artifact_id = ?`,
		m.ArtifactID).Scan(&name, &canonical)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if m.BaseVersion != 0 {
			return FileOutcome{}, fmt.Errorf("%w: new artifact %q must base on version 0, not %d",
				files.ErrInvalidPayload, m.ArtifactID, m.BaseVersion)
		}
		if _, err := tx.Exec(`INSERT INTO artifacts
			(artifact_id, name, canonical_version, created_by, created_at, updated_at)
			VALUES (?, ?, 0, ?, ?, ?)`, m.ArtifactID, m.Name, env.From, nanos(now), nanos(now)); err != nil {
			return FileOutcome{}, err
		}
	case err != nil:
		return FileOutcome{}, err
	default:
		if name != m.Name {
			return FileOutcome{}, fmt.Errorf("%w: artifact %q is %q, manifest says %q (rename is a new artifact)",
				files.ErrInvalidPayload, m.ArtifactID, name, m.Name)
		}
	}
	var latest int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM artifact_versions WHERE artifact_id = ?`,
		m.ArtifactID).Scan(&latest); err != nil {
		return FileOutcome{}, err
	}
	version := latest + 1
	// Conflict rule: an edit is clean only when based on the
	// current canonical version and no other live version already
	// builds on that same base. Anything else is kept as a visible
	// conflict version; canonical never moves silently.
	conflict := m.BaseVersion != canonical
	if !conflict {
		var rivals int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM artifact_versions
			WHERE artifact_id = ? AND base_version = ? AND version > ?
			  AND state IN (?, ?, ?, ?)`,
			m.ArtifactID, m.BaseVersion, m.BaseVersion,
			ArtifactReceiving, ArtifactComplete, ArtifactConflict, ArtifactReference).Scan(&rivals); err != nil {
			return FileOutcome{}, err
		}
		conflict = rivals > 0
	}
	state := ArtifactReceiving
	if m.Mode == files.ModeReference {
		state = ArtifactReference
		if conflict {
			state = ArtifactConflict
		}
	} else if m.ChunkCount == 0 {
		// Empty file: complete (or conflict) at manifest time,
		// hash of empty content already declared.
		if m.SHA256 != files.HashBytes(nil) {
			return FileOutcome{}, fmt.Errorf("%w: empty artifact hash mismatch", files.ErrInvalidPayload)
		}
		state = ArtifactComplete
		if conflict {
			state = ArtifactConflict
		}
	}
	var completedAt any
	var content any
	if state == ArtifactComplete || state == ArtifactConflict && m.Mode == files.ModeTransfer && m.ChunkCount == 0 {
		completedAt = nanos(now)
		content = []byte{}
	}
	if _, err := tx.Exec(`INSERT INTO artifact_versions
		(artifact_id, version, base_version, mode, size, sha256, chunk_count, state, conflict,
		 submitted_by, task_id, reference, content, created_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ArtifactID, version, m.BaseVersion, string(m.Mode), m.Size, m.SHA256, m.ChunkCount,
		state, boolInt(conflict), env.From, env.TaskID, m.Reference, content,
		nanos(now), completedAt); err != nil {
		return FileOutcome{}, err
	}
	if _, err := tx.Exec(`UPDATE artifacts SET updated_at = ? WHERE artifact_id = ?`,
		nanos(now), m.ArtifactID); err != nil {
		return FileOutcome{}, err
	}
	kind := "artifact.version_submitted"
	if conflict {
		kind = "artifact.conflict"
	}
	if _, err := appendAuditTx(tx, env.From, kind, m.ArtifactID, map[string]any{
		"version": version, "base_version": m.BaseVersion, "mode": string(m.Mode),
		"size": m.Size, "sha256": m.SHA256, "name": m.Name, "task_id": env.TaskID,
		"state": state,
	}, now); err != nil {
		return FileOutcome{}, err
	}
	if conflict {
		if err := insertAlertTx(tx, "artifact_conflict", env.From,
			fmt.Sprintf("artifact %s version %d based on v%d conflicts with canonical v%d; kept as conflict, canonical untouched",
				m.ArtifactID, version, m.BaseVersion, canonical), now); err != nil {
			return FileOutcome{}, err
		}
	}
	return FileOutcome{
		ArtifactID: m.ArtifactID, Version: version, State: state,
		Conflict: conflict, Complete: state != ArtifactReceiving,
	}, nil
}

func applyChunkTx(tx *sql.Tx, env protocol.Envelope, chunk files.Chunk, now time.Time) (FileOutcome, error) {
	if err := chunk.Validate(); err != nil {
		return FileOutcome{}, err
	}
	if chunk.Version == 0 {
		return FileOutcome{}, fmt.Errorf("%w: chunk must name its allocated version", files.ErrInvalidPayload)
	}
	var state, mode, sha string
	var size int64
	var chunkCount, conflict int
	var submittedBy string
	err := tx.QueryRow(`SELECT state, mode, size, sha256, chunk_count, conflict, submitted_by
		FROM artifact_versions WHERE artifact_id = ? AND version = ?`,
		chunk.ArtifactID, chunk.Version).
		Scan(&state, &mode, &size, &sha, &chunkCount, &conflict, &submittedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return FileOutcome{}, fmt.Errorf("%w: chunk for unknown artifact version %s v%d",
			files.ErrInvalidPayload, chunk.ArtifactID, chunk.Version)
	}
	if err != nil {
		return FileOutcome{}, err
	}
	if submittedBy != env.From {
		return FileOutcome{}, fmt.Errorf("%w: version %s v%d belongs to %q, chunk from %q",
			files.ErrInvalidPayload, chunk.ArtifactID, chunk.Version, submittedBy, env.From)
	}
	if state != ArtifactReceiving {
		return FileOutcome{}, fmt.Errorf("%w: version %s v%d is %s, not receiving",
			files.ErrInvalidPayload, chunk.ArtifactID, chunk.Version, state)
	}
	if chunk.Index >= chunkCount {
		return FileOutcome{}, fmt.Errorf("%w: chunk index %d beyond declared %d",
			files.ErrInvalidPayload, chunk.Index, chunkCount)
	}
	// Same index, same bytes: idempotent re-store. Same index,
	// different bytes: conflict, never an overwrite.
	var existingHash string
	err = tx.QueryRow(`SELECT sha256 FROM artifact_chunks
		WHERE artifact_id = ? AND version = ? AND idx = ?`,
		chunk.ArtifactID, chunk.Version, chunk.Index).Scan(&existingHash)
	switch {
	case err == nil:
		if existingHash != chunk.SHA256 {
			return FileOutcome{}, fmt.Errorf("%w: chunk %d of %s v%d already stored with different content",
				files.ErrConflict, chunk.Index, chunk.ArtifactID, chunk.Version)
		}
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.Exec(`INSERT INTO artifact_chunks
			(artifact_id, version, idx, sha256, data) VALUES (?, ?, ?, ?, ?)`,
			chunk.ArtifactID, chunk.Version, chunk.Index, chunk.SHA256, chunk.Data); err != nil {
			return FileOutcome{}, err
		}
	default:
		return FileOutcome{}, err
	}
	var stored int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM artifact_chunks
		WHERE artifact_id = ? AND version = ?`, chunk.ArtifactID, chunk.Version).Scan(&stored); err != nil {
		return FileOutcome{}, err
	}
	outcome := FileOutcome{
		ArtifactID: chunk.ArtifactID, Version: chunk.Version,
		State: ArtifactReceiving, Conflict: conflict != 0,
	}
	if stored < chunkCount {
		return outcome, nil
	}
	// Last chunk: assemble and verify the whole file before it
	// becomes a version anyone can accept or fetch.
	rows, err := tx.Query(`SELECT idx, sha256, data FROM artifact_chunks
		WHERE artifact_id = ? AND version = ? ORDER BY idx`, chunk.ArtifactID, chunk.Version)
	if err != nil {
		return FileOutcome{}, err
	}
	chunks := map[int]files.Chunk{}
	for rows.Next() {
		var c files.Chunk
		c.ArtifactID = chunk.ArtifactID
		c.Version = chunk.Version
		if err := rows.Scan(&c.Index, &c.SHA256, &c.Data); err != nil {
			rows.Close()
			return FileOutcome{}, err
		}
		chunks[c.Index] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return FileOutcome{}, err
	}
	var name string
	if err := tx.QueryRow(`SELECT name FROM artifacts WHERE artifact_id = ?`,
		chunk.ArtifactID).Scan(&name); err != nil {
		return FileOutcome{}, err
	}
	manifest := files.Manifest{
		ArtifactID: chunk.ArtifactID, Name: name, Mode: files.Mode(mode),
		Size: size, SHA256: sha, ChunkCount: chunkCount, ChunkSize: files.ChunkBytes,
		Version: chunk.Version,
	}
	content, err := files.Assemble(manifest, chunks)
	if err != nil {
		// The version stays receiving with its chunks kept: the
		// submitter can see the failure and resubmit a corrected
		// version; nothing half-verified becomes fetchable.
		return FileOutcome{}, err
	}
	finalState := ArtifactComplete
	if conflict != 0 {
		finalState = ArtifactConflict
	}
	if _, err := tx.Exec(`UPDATE artifact_versions
		SET state = ?, content = ?, completed_at = ?
		WHERE artifact_id = ? AND version = ?`,
		finalState, content, nanos(now), chunk.ArtifactID, chunk.Version); err != nil {
		return FileOutcome{}, err
	}
	if _, err := tx.Exec(`DELETE FROM artifact_chunks WHERE artifact_id = ? AND version = ?`,
		chunk.ArtifactID, chunk.Version); err != nil {
		return FileOutcome{}, err
	}
	if _, err := appendAuditTx(tx, env.From, "artifact.version_complete", chunk.ArtifactID,
		map[string]any{"version": chunk.Version, "size": size, "sha256": sha, "state": finalState}, now); err != nil {
		return FileOutcome{}, err
	}
	outcome.State = finalState
	outcome.Complete = true
	return outcome, nil
}

// insertAlertTx persists an alert inside tx (deduplicated against
// an unacknowledged alert of the same kind+member).
func insertAlertTx(tx *sql.Tx, kind, member, detail string, now time.Time) error {
	if len(detail) > 1024 {
		detail = detail[:1024]
	}
	var existing int
	err := tx.QueryRow(`SELECT COUNT(*) FROM alerts
		WHERE kind = ? AND member = ? AND acknowledged_at IS NULL`, kind, member).Scan(&existing)
	if err != nil {
		return err
	}
	if existing > 0 {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO alerts (kind, member, detail, created_at) VALUES (?, ?, ?, ?)`,
		kind, member, detail, nanos(now)); err != nil {
		return err
	}
	_, err = appendAuditTx(tx, "maestro", "alert.raised", member,
		map[string]any{"alert_kind": kind, "detail": detail}, now)
	return err
}

func scanArtifactVersion(rows interface {
	Scan(dest ...any) error
}) (ArtifactVersion, error) {
	var v ArtifactVersion
	var mode string
	var conflict int
	var created int64
	var completed sql.NullInt64
	err := rows.Scan(&v.ArtifactID, &v.Version, &v.BaseVersion, &mode, &v.Size, &v.SHA256,
		&v.ChunkCount, &v.State, &conflict, &v.SubmittedBy, &v.TaskID, &v.Reference,
		&created, &completed, &v.DecidedBy, &v.DecisionReason)
	v.Mode = files.Mode(mode)
	v.Conflict = conflict != 0
	v.CreatedAt = fromNanos(created)
	v.CompletedAt = nullNanos(completed)
	return v, err
}

const artifactVersionColumns = `artifact_id, version, base_version, mode, size, sha256,
	chunk_count, state, conflict, submitted_by, task_id, reference,
	created_at, completed_at, decided_by, decision_reason`

// GetArtifact returns the registry entry with full version history.
func (s *Store) GetArtifact(artifactID string) (Artifact, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var art Artifact
	var created, updated int64
	err := s.db.QueryRow(`SELECT artifact_id, name, canonical_version, created_by, created_at, updated_at
		FROM artifacts WHERE artifact_id = ?`, artifactID).
		Scan(&art.ArtifactID, &art.Name, &art.CanonicalVersion, &art.CreatedBy, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Artifact{}, false, nil
	}
	if err != nil {
		return Artifact{}, false, err
	}
	art.CreatedAt, art.UpdatedAt = fromNanos(created), fromNanos(updated)
	rows, err := s.db.Query(`SELECT `+artifactVersionColumns+`
		FROM artifact_versions WHERE artifact_id = ? ORDER BY version`, artifactID)
	if err != nil {
		return Artifact{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanArtifactVersion(rows)
		if err != nil {
			return Artifact{}, false, err
		}
		art.Versions = append(art.Versions, v)
	}
	return art, true, rows.Err()
}

// ListArtifacts returns every registry entry with history, oldest
// first.
func (s *Store) ListArtifacts() ([]Artifact, error) {
	s.mu.Lock()
	rows, err := s.db.Query(`SELECT artifact_id FROM artifacts ORDER BY created_at, artifact_id`)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			s.mu.Unlock()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()
	var out []Artifact
	for _, id := range ids {
		art, found, err := s.GetArtifact(id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, art)
		}
	}
	return out, nil
}

// ArtifactVersionContent returns one version's record and bytes
// (nil bytes for reference mode). Only complete/conflict/accepted
// versions have content; a receiving version is not fetchable.
func (s *Store) ArtifactVersionContent(artifactID string, version int) (ArtifactVersion, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT `+artifactVersionColumns+`, content, content IS NULL
		FROM artifact_versions WHERE artifact_id = ? AND version = ?`, artifactID, version)
	var v ArtifactVersion
	var mode string
	var conflict int
	var created int64
	var completed sql.NullInt64
	var content []byte
	var contentNull int
	err := row.Scan(&v.ArtifactID, &v.Version, &v.BaseVersion, &mode, &v.Size, &v.SHA256,
		&v.ChunkCount, &v.State, &conflict, &v.SubmittedBy, &v.TaskID, &v.Reference,
		&created, &completed, &v.DecidedBy, &v.DecisionReason, &content, &contentNull)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactVersion{}, nil, fmt.Errorf("store: unknown artifact version %s v%d", artifactID, version)
	}
	if err != nil {
		return ArtifactVersion{}, nil, err
	}
	v.Mode = files.Mode(mode)
	v.Conflict = conflict != 0
	v.CreatedAt = fromNanos(created)
	v.CompletedAt = nullNanos(completed)
	if v.State == ArtifactReceiving || v.State == ArtifactRejected {
		return v, nil, fmt.Errorf("store: artifact %s v%d is %s, not fetchable", artifactID, version, v.State)
	}
	if v.Mode == files.ModeTransfer {
		if contentNull != 0 {
			return v, nil, fmt.Errorf("%w: %s v%d", ErrArtifactContentPurged, artifactID, version)
		}
		if files.HashBytes(content) != v.SHA256 || int64(len(content)) != v.Size {
			return v, nil, fmt.Errorf("store: artifact %s v%d content fails its recorded hash", artifactID, version)
		}
	}
	return v, content, nil
}

// CanonicalArtifact returns the accepted version and its bytes
// (nil bytes for a canonical reference).
func (s *Store) CanonicalArtifact(artifactID string) (ArtifactVersion, []byte, error) {
	s.mu.Lock()
	var canonical int
	err := s.db.QueryRow(`SELECT canonical_version FROM artifacts WHERE artifact_id = ?`,
		artifactID).Scan(&canonical)
	s.mu.Unlock()
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactVersion{}, nil, fmt.Errorf("store: unknown artifact %q", artifactID)
	}
	if err != nil {
		return ArtifactVersion{}, nil, err
	}
	if canonical == 0 {
		return ArtifactVersion{}, nil, ErrNoCanonicalVersion
	}
	return s.ArtifactVersionContent(artifactID, canonical)
}

// AcceptArtifactVersion moves the canonical pointer to a complete,
// reference, or conflict version (accepting a conflict is the
// explicit resolution). The previously canonical version keeps its
// history; nothing is overwritten or deleted.
func (s *Store) AcceptArtifactVersion(artifactID string, version int, actor, reason string, now time.Time) error {
	if actor == "" || reason == "" {
		return fmt.Errorf("store: artifact accept needs actor and reason")
	}
	return s.withTx(func(tx *sql.Tx) error {
		var canonical int
		err := tx.QueryRow(`SELECT canonical_version FROM artifacts WHERE artifact_id = ?`,
			artifactID).Scan(&canonical)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: unknown artifact %q", artifactID)
		}
		if err != nil {
			return err
		}
		if canonical == version {
			return fmt.Errorf("store: artifact %s v%d is already canonical", artifactID, version)
		}
		var state string
		err = tx.QueryRow(`SELECT state FROM artifact_versions
			WHERE artifact_id = ? AND version = ?`, artifactID, version).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: unknown artifact version %s v%d", artifactID, version)
		}
		if err != nil {
			return err
		}
		switch state {
		case ArtifactComplete, ArtifactReference, ArtifactConflict:
		default:
			return fmt.Errorf("store: artifact %s v%d is %s, cannot become canonical", artifactID, version, state)
		}
		if _, err := tx.Exec(`UPDATE artifact_versions
			SET state = ?, decided_by = ?, decision_reason = ?
			WHERE artifact_id = ? AND version = ?`,
			ArtifactAccepted, actor, reason, artifactID, version); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE artifacts
			SET canonical_version = ?, updated_at = ? WHERE artifact_id = ?`,
			version, nanos(now), artifactID); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "artifact.accepted", artifactID, map[string]any{
			"version": version, "previous_canonical": canonical, "reason": reason,
		}, now)
		return err
	})
}

// RejectArtifactVersion closes a non-canonical version by decision.
// The record (and its bytes, for a conflict) stays in history.
func (s *Store) RejectArtifactVersion(artifactID string, version int, actor, reason string, now time.Time) error {
	if actor == "" || reason == "" {
		return fmt.Errorf("store: artifact reject needs actor and reason")
	}
	return s.withTx(func(tx *sql.Tx) error {
		var canonical int
		err := tx.QueryRow(`SELECT canonical_version FROM artifacts WHERE artifact_id = ?`,
			artifactID).Scan(&canonical)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: unknown artifact %q", artifactID)
		}
		if err != nil {
			return err
		}
		if canonical == version {
			return fmt.Errorf("store: artifact %s v%d is canonical and cannot be rejected", artifactID, version)
		}
		var state string
		err = tx.QueryRow(`SELECT state FROM artifact_versions
			WHERE artifact_id = ? AND version = ?`, artifactID, version).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: unknown artifact version %s v%d", artifactID, version)
		}
		if err != nil {
			return err
		}
		if state == ArtifactRejected || state == ArtifactAccepted {
			return fmt.Errorf("store: artifact %s v%d is already %s", artifactID, version, state)
		}
		if _, err := tx.Exec(`UPDATE artifact_versions
			SET state = ?, decided_by = ?, decision_reason = ?
			WHERE artifact_id = ? AND version = ?`,
			ArtifactRejected, actor, reason, artifactID, version); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM artifact_chunks WHERE artifact_id = ? AND version = ?`,
			artifactID, version); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "artifact.rejected", artifactID, map[string]any{
			"version": version, "reason": reason,
		}, now)
		return err
	})
}
