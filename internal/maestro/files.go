package maestro

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// File direction is part of the record (Task 10): the maestro is
// the canonical home, so uploads and requests come to the maestro
// and distribution leaves from the maestro. File bytes between
// peers would go around versioning, conflict detection, and the
// canonical copy, so they are answered with a clear note, never relayed.
func isFileType(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageFileManifest, protocol.MessageFileChunk, protocol.MessageFileRequest:
		return true
	}
	return false
}

// afterFileOutcome notifies the submitter of the allocated version
// (the client needs it before sending chunks) and of completion /
// conflict, as note to the maestro notices with a JSON detail.
func (s *Service) afterFileOutcome(ctx context.Context, env protocol.Envelope, outcome *store.FileOutcome) {
	if outcome == nil {
		return
	}
	detail, err := json.Marshal(map[string]any{
		"artifact_id": outcome.ArtifactID, "version": outcome.Version,
		"state": outcome.State, "conflict": outcome.Conflict,
	})
	if err != nil {
		return
	}
	kind := "artifact_allocated"
	if env.Type == protocol.MessageFileChunk && outcome.Complete {
		kind = "artifact_complete"
		if outcome.Conflict {
			kind = "artifact_conflict"
		}
	}
	if env.Type == protocol.MessageFileManifest && outcome.Complete {
		// Empty transfer or reference: allocated and final at once.
		kind = "artifact_complete"
		if outcome.Conflict {
			kind = "artifact_conflict"
		}
	}
	s.notifyMember(ctx, env.From, kind, env.TaskID, string(detail),
		"file-notice:"+env.ID+":"+kind)
}

// renotifyAllocation re-offers the allocated-version notice for a
// duplicate manifest delivery: the submitter may have missed the
// first notice and cannot send chunks without the version.
func (s *Service) renotifyAllocation(ctx context.Context, env protocol.Envelope) {
	payload, err := env.OpenPayload(s.identity)
	if err != nil {
		return
	}
	m, err := files.ParseManifest(payload)
	if err != nil {
		return
	}
	art, found, err := s.store.GetArtifact(m.ArtifactID)
	if err != nil || !found {
		return
	}
	for i := len(art.Versions) - 1; i >= 0; i-- {
		v := art.Versions[i]
		if v.SubmittedBy == s.canonical(env.From) && v.SHA256 == m.SHA256 && v.BaseVersion == m.BaseVersion {
			s.afterFileOutcome(ctx, env, &store.FileOutcome{
				ArtifactID: v.ArtifactID, Version: v.Version, State: v.State,
				Conflict: v.Conflict, Complete: v.State != store.ArtifactReceiving,
			})
			return
		}
	}
}

// handleFileRequest distributes the requested (or canonical)
// version to the requester, or answers with a clear note by notice. The
// request envelope itself is already recorded; distribution
// envelopes are idempotency-keyed by the request ID so a duplicate
// request re-offers without queueing second copies.
//
// Access is checked before any bytes move (ADR-0012/0013): only
// the version's submitter, the artifact's creator, or a
// participant of the task it was submitted under (assignee, past
// assignee, seated reviewer) may fetch it, and only until
// participant access expires after the task closes. Wider
// distribution is an explicit maestro act (file-send; owner and
// maestro access does not expire), never a member's unilateral
// fetch of another task's evidence. A decline is audited (with
// reason participant_access_expired when expiry is the cause)
// and noticed to the requester; nothing is queued for them.
func (s *Service) handleFileRequest(ctx context.Context, env protocol.Envelope) {
	payload, err := env.OpenPayload(s.identity)
	if err != nil {
		return
	}
	req, err := files.ParseRequest(payload)
	if err != nil {
		return
	}
	requester := s.canonical(env.From)
	access, accessErr := s.store.CanAccessArtifact(requester, req.ArtifactID, req.Version, s.now())
	record := access.Record
	if accessErr == nil && !access.Allowed {
		reason := "not_participant"
		detail := map[string]any{
			"version": record.Version, "submitted_by": record.SubmittedBy,
			"task_id": record.TaskID, "envelope_id": env.ID,
		}
		if access.Expired {
			reason = "participant_access_expired"
			if access.ClosedAt != nil {
				detail["closed_at"] = access.ClosedAt.Format(time.RFC3339)
			}
			if access.AccessExpiresAt != nil {
				detail["access_expired_at"] = access.AccessExpiresAt.Format(time.RFC3339)
			}
			accessErr = fmt.Errorf(
				"maestro: %s may not fetch artifact %s v%d: participant access to task %q evidence expired (ADR-0013); only the owner/maestro can distribute it now",
				requester, req.ArtifactID, record.Version, record.TaskID)
		} else {
			accessErr = fmt.Errorf(
				"maestro: %s may not fetch artifact %s v%d (submitted by %s under task %q); evidence access is limited to its submitter, creator, and task participants",
				requester, req.ArtifactID, record.Version, record.SubmittedBy, record.TaskID)
		}
		detail["reason"] = reason
		if _, auditErr := s.store.AppendAudit(requester, "artifact.request_refused",
			req.ArtifactID, detail, s.now()); auditErr != nil {
			s.cfg.Logger.Warn("audit artifact request decline", "error", auditErr)
		}
	}
	if accessErr != nil {
		s.cfg.Logger.Warn("file request refused", "member", env.From,
			"artifact", req.ArtifactID, "version", req.Version, "error", accessErr)
		detail, _ := json.Marshal(map[string]any{
			"artifact_id": req.ArtifactID, "version": req.Version, "reason": accessErr.Error(),
		})
		s.notifyMember(ctx, env.From, "artifact_request_refused", env.TaskID, string(detail),
			"file-notice:"+env.ID+":artifact_request_refused")
		return
	}
	// Distribute exactly the version access was checked against,
	// never a re-resolved canonical that moved in between.
	if err := s.SendArtifact(ctx, env.From, req.ArtifactID, record.Version, env.ID); err != nil {
		s.cfg.Logger.Warn("file request refused", "member", env.From,
			"artifact", req.ArtifactID, "version", req.Version, "error", err)
		detail, _ := json.Marshal(map[string]any{
			"artifact_id": req.ArtifactID, "version": req.Version, "reason": err.Error(),
		})
		s.notifyMember(ctx, env.From, "artifact_request_refused", env.TaskID, string(detail),
			"file-notice:"+env.ID+":artifact_request_refused")
	}
}

// SendArtifact distributes one artifact version (0 = canonical) to
// a member: manifest first (Version set), then chunks, each sealed
// to the member. Reference versions send the manifest only — the
// bytes move over the owner's channel and verify against its hash.
// nonce keys the distribution's idempotency (the request envelope
// ID, or a caller-chosen value for a maestro-initiated send).
func (s *Service) SendArtifact(ctx context.Context, to, artifactID string, version int, nonce string) error {
	var record store.ArtifactVersion
	var content []byte
	var err error
	if version == 0 {
		record, content, err = s.store.CanonicalArtifact(artifactID)
	} else {
		record, content, err = s.store.ArtifactVersionContent(artifactID, version)
	}
	if err != nil {
		return err
	}
	art, found, err := s.store.GetArtifact(artifactID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("maestro: unknown artifact %q", artifactID)
	}
	manifest := files.Manifest{
		ArtifactID: artifactID, Name: art.Name, Mode: record.Mode,
		Size: record.Size, SHA256: record.SHA256,
		BaseVersion: record.BaseVersion, Version: record.Version,
		Reference: record.Reference,
	}
	var chunks []files.Chunk
	if record.Mode == files.ModeTransfer {
		manifest.ChunkSize = files.ChunkBytes
		_, chunks, err = files.Split(artifactID, art.Name, record.BaseVersion, content)
		if err != nil {
			return err
		}
		manifest.ChunkCount = len(chunks)
		for i := range chunks {
			chunks[i].Version = record.Version
		}
	}
	payload, err := files.MarshalManifest(manifest)
	if err != nil {
		return err
	}
	base := fmt.Sprintf("file-dist:%s:%s:v%d:%s", nonce, artifactID, record.Version, to)
	if _, _, err := s.sendAsMaestro(ctx, to, protocol.MessageFileManifest, record.TaskID,
		protocol.ScopePairwise, base+":manifest", payload, true); err != nil {
		return err
	}
	for _, chunk := range chunks {
		cp, err := files.MarshalChunk(chunk)
		if err != nil {
			return err
		}
		if _, _, err := s.sendAsMaestro(ctx, to, protocol.MessageFileChunk, record.TaskID,
			protocol.ScopePairwise, fmt.Sprintf("%s:chunk:%d", base, chunk.Index), cp, true); err != nil {
			return err
		}
	}
	return nil
}
