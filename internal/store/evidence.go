package store

// Evidence access, purge, and export support (ADR-0012).
//
// Result/evidence content rests in sealed queue envelopes, the
// plaintext brief in tasks.assign_payload, and artifact bytes in
// artifact_versions.content; the logs around them are metadata.
// This file holds the three enforcement points the ADR adds on
// top of the sealed-envelope design:
//
//   - CanAccessArtifact: a member fetches an artifact version
//     only as its submitter, the artifact's creator, or a
//     participant (assignee/past assignee/seated reviewer) of
//     the task the version was submitted under. Wider
//     distribution is an explicit maestro act, not a fetch.
//   - RequestEvidencePurge/ExecuteEvidencePurge: owner-approved,
//     one-shot deletion of one terminal task's evidence content,
//     keeping hashes and metadata (see ADR-0012 for exactly what
//     remains).
//   - QueueForTask/AuditForSubject/TracesForTask/
//     ArtifactVersionsForTask: the read side of the owner export
//     bundle the maestro assembles (internal/maestro).

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// ErrEvidencePurgeRefused reports a purge request/execution the
// record refuses: unknown task, or a task whose state is not
// purgeable-terminal.
var ErrEvidencePurgeRefused = errors.New("store: evidence purge refused")

// PurgeableTaskState reports whether a task state is terminal
// enough for evidence purge. Rejected is deliberately excluded:
// a rejected task can be reassigned, and its brief and result
// are still working evidence.
func PurgeableTaskState(state TaskState) bool {
	switch state {
	case TaskAccepted, TaskCancelled, TaskOutcomeResolved:
		return true
	}
	return false
}

// CanAccessArtifact resolves the requested version (0 = canonical)
// and reports whether member may fetch it. The version record is
// returned either way so the caller can audit the refusal with
// the real version number; an unknown artifact/version or a
// missing canonical version is an error, not a silent no.
func (s *Store) CanAccessArtifact(member, artifactID string, version int) (bool, ArtifactVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var createdBy string
	var canonical int
	err := s.db.QueryRow(
		`SELECT created_by, canonical_version FROM artifacts WHERE artifact_id = ?`,
		artifactID).Scan(&createdBy, &canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ArtifactVersion{}, fmt.Errorf("store: unknown artifact %q", artifactID)
	}
	if err != nil {
		return false, ArtifactVersion{}, err
	}
	if version == 0 {
		if canonical == 0 {
			return false, ArtifactVersion{}, ErrNoCanonicalVersion
		}
		version = canonical
	}
	rec, err := scanArtifactVersion(s.db.QueryRow(
		`SELECT `+artifactVersionColumns+`
		 FROM artifact_versions WHERE artifact_id = ? AND version = ?`,
		artifactID, version))
	if errors.Is(err, sql.ErrNoRows) {
		return false, ArtifactVersion{}, fmt.Errorf(
			"store: unknown artifact version %s v%d", artifactID, version)
	}
	if err != nil {
		return false, ArtifactVersion{}, err
	}
	if member == rec.SubmittedBy || member == createdBy {
		return true, rec, nil
	}
	if rec.TaskID == "" {
		return false, rec, nil
	}
	var assignee, pastJSON string
	err = s.db.QueryRow(
		`SELECT assignee, past_assignees FROM tasks WHERE task_id = ?`,
		rec.TaskID).Scan(&assignee, &pastJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return false, rec, nil
	}
	if err != nil {
		return false, rec, err
	}
	if member == assignee {
		return true, rec, nil
	}
	var past []string
	if err := json.Unmarshal([]byte(pastJSON), &past); err == nil &&
		containsName(past, member) {
		return true, rec, nil
	}
	var seats int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM review_assignments a
		 JOIN review_rounds r ON r.id = a.round_id
		 WHERE r.task_id = ? AND a.reviewer = ?`,
		rec.TaskID, member).Scan(&seats); err != nil {
		return false, rec, err
	}
	return seats > 0, rec, nil
}

// EvidencePurgeResult reports what one purge removed and what it
// deliberately kept. EnvelopeDigest is the aggregate SHA-256 over
// the deleted envelopes (id + wire hash), recorded in the audit
// entry so the deletion itself stays verifiable after the
// content is gone.
type EvidencePurgeResult struct {
	TaskID                 string
	QueueDeleted           int
	QueuePendingKept       int
	ArtifactContentPurged  int
	EffectsRedacted        int
	ReceiptsRedacted       int
	FalseCommitsRedacted   int
	OverridesRedacted      int
	ApprovalsRedacted      int
	BriefTombstoned        bool
	EnvelopeDigest         string
	AcceptedResultEnvelope string
}

type evidencePurgeKey struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// RequestEvidencePurge records a pending one-shot owner approval
// to purge one terminal task's evidence content. The approval
// binds the task and the reason; execution re-checks both the
// state and the binding.
func (s *Store) RequestEvidencePurge(taskID, actor, reason string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if strings.TrimSpace(actor) == "" {
		return ApprovalRequest{}, fmt.Errorf("store: evidence purge actor is required")
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, fmt.Errorf("store: evidence purge requires a reason of at most 512 bytes")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		if !PurgeableTaskState(t.State) {
			return &rejection{fmt.Errorf(
				"%w: task %s is %s; evidence purge needs accepted, cancelled, or outcome_resolved",
				ErrEvidencePurgeRefused, taskID, t.State)}
		}
		var queued, artifacts int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM queue WHERE task_id = ? AND acked_at IS NOT NULL`,
			taskID).Scan(&queued); err != nil {
			return err
		}
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM artifact_versions
			 WHERE task_id = ? AND content IS NOT NULL`, taskID).Scan(&artifacts); err != nil {
			return err
		}
		key, _ := json.Marshal(evidencePurgeKey{TaskID: taskID, Reason: reason})
		req, err = createApprovalTx(tx, ApprovalKindEvidencePurge, taskID, taskID,
			string(key), []task.SensitiveAction{task.SensitiveIrreversible},
			fmt.Sprintf("evidence purge for task %s (%s): %d acked envelopes, %d artifact contents; hashes and metadata remain. Reason: %s",
				taskID, t.State, queued, artifacts, reason), actor, now)
		return err
	})
	return req, err
}

// ExecuteEvidencePurge spends an approved evidence-purge approval
// once and deletes exactly that task's evidence content in the
// same transaction. Metadata, hashes, decisions, and the audit
// chain remain (ADR-0012). Unacknowledged queue mail is kept and
// counted: purge never silently loses undelivered mail.
func (s *Store) ExecuteEvidencePurge(approvalID, actor string, now time.Time) (EvidencePurgeResult, error) {
	if err := requireNow(now); err != nil {
		return EvidencePurgeResult{}, err
	}
	if strings.TrimSpace(actor) == "" {
		return EvidencePurgeResult{}, fmt.Errorf("store: evidence purge actor is required")
	}
	var result EvidencePurgeResult
	err := s.withTxAudited(func(tx *sql.Tx) error {
		// Validate before consuming: a stale approval (task back
		// at work, binding mismatch) refuses without burning.
		req, found, err := getApprovalTx(tx, approvalID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: unknown approval %s", ErrOwnerGate, approvalID)}
		}
		if req.Kind != ApprovalKindEvidencePurge {
			return &rejection{fmt.Errorf(
				"%w: approval %s is %s, not %s", ErrOwnerGate, approvalID, req.Kind, ApprovalKindEvidencePurge)}
		}
		var key evidencePurgeKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil || key.TaskID == "" {
			return &rejection{fmt.Errorf(
				"%w: approval %s has a malformed evidence-purge binding", ErrOwnerGate, approvalID)}
		}
		t, found, err := getTaskTx(tx, key.TaskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, key.TaskID)}
		}
		if !PurgeableTaskState(t.State) {
			return &rejection{fmt.Errorf(
				"%w: task %s is %s now; purge approval %s is stale and unspent",
				ErrEvidencePurgeRefused, key.TaskID, t.State, approvalID)}
		}
		if _, err := consumeApprovalTx(tx, approvalID, ApprovalKindEvidencePurge, now); err != nil {
			return err
		}
		result = EvidencePurgeResult{
			TaskID:                 key.TaskID,
			AcceptedResultEnvelope: t.AcceptedResultEnvelopeID,
		}
		// Aggregate digest over the envelopes about to be deleted,
		// so the audit entry proves what was removed.
		rows, err := tx.Query(
			`SELECT envelope_id, wire FROM queue
			 WHERE task_id = ? AND acked_at IS NOT NULL ORDER BY seq`, key.TaskID)
		if err != nil {
			return err
		}
		digest := sha256.New()
		for rows.Next() {
			var envelopeID string
			var wire []byte
			if err := rows.Scan(&envelopeID, &wire); err != nil {
				rows.Close()
				return err
			}
			wireHash := sha256.Sum256(wire)
			fmt.Fprintf(digest, "%s %x\n", envelopeID, wireHash)
			result.QueueDeleted++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		result.EnvelopeDigest = hex.EncodeToString(digest.Sum(nil))
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM queue WHERE task_id = ? AND acked_at IS NULL`,
			key.TaskID).Scan(&result.QueuePendingKept); err != nil {
			return err
		}
		deleteCount := func(query string, args ...any) (int, error) {
			res, err := tx.Exec(query, args...)
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			return int(n), nil
		}
		if _, err := deleteCount(
			`DELETE FROM queue WHERE task_id = ? AND acked_at IS NOT NULL`,
			key.TaskID); err != nil {
			return err
		}
		if result.ArtifactContentPurged, err = deleteCount(
			`UPDATE artifact_versions SET content = NULL
			 WHERE task_id = ? AND content IS NOT NULL`, key.TaskID); err != nil {
			return err
		}
		// Free-text detail in the append-only logs is redacted
		// inside the retention guard (schema v13); decisions,
		// codes, rules, and hashes stay.
		if _, err := tx.Exec(`UPDATE retention_guard SET active = 1 WHERE id = 1`); err != nil {
			return err
		}
		marker := "[evidence purged by owner approval " + approvalID + "]"
		if result.EffectsRedacted, err = deleteCount(
			`UPDATE effects SET description = ?, target = ?
			 WHERE task_id = ? AND description != ?`,
			marker, marker, key.TaskID, marker); err != nil {
			return err
		}
		if result.ReceiptsRedacted, err = deleteCount(
			`UPDATE effect_confirmations SET receipt = ?
			 WHERE task_id = ? AND receipt != ?`,
			marker, key.TaskID, marker); err != nil {
			return err
		}
		if result.FalseCommitsRedacted, err = deleteCount(
			`UPDATE false_commits SET detail = ?
			 WHERE task_id = ? AND detail != '' AND detail != ?`,
			marker, key.TaskID, marker); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE retention_guard SET active = 0 WHERE id = 1`); err != nil {
			return err
		}
		if result.OverridesRedacted, err = deleteCount(
			`UPDATE override_events SET detail = ?, narrowed_scope = ''
			 WHERE task_id = ? AND (detail != '' OR narrowed_scope != '') AND detail != ?`,
			marker, key.TaskID, marker); err != nil {
			return err
		}
		// Approval details for this task can quote effect targets
		// and reasons; the decision record (kind/state/decider)
		// stays. The purge approval itself is excluded: its
		// detail is the owner's stated reason for the purge.
		if result.ApprovalsRedacted, err = deleteCount(
			`UPDATE owner_approvals SET detail = ?, decision_reason = ?
			 WHERE task_id = ? AND id != ? AND detail != ?`,
			marker, marker, key.TaskID, approvalID, marker); err != nil {
			return err
		}
		// Tombstone brief: content out, record shape preserved so
		// the contract/context handle of record does not change.
		contract, _ := EffectiveContract(t)
		tombstone, err := json.Marshal(task.Assign{
			Title: t.Title, Goal: marker, ScopeOfWork: marker,
			Sensitivity: t.Sensitivity, ClassificationReason: t.ClassificationReason,
			SensitiveActions: nonNilActions(t.SensitiveActions),
			OwnerApproval:    t.OwnerApprovalState, PlanRevision: t.PlanRevision,
			SideEffectClass: t.SideEffectClass, Deliverable: marker,
			AssignmentMode: t.Mode, Contract: &contract,
		})
		if err != nil {
			return err
		}
		if _, err := task.ParseAssign(tombstone); err != nil {
			return fmt.Errorf("store: evidence purge tombstone brief does not parse: %w", err)
		}
		if _, err := tx.Exec(
			`UPDATE tasks SET assign_payload = ?, updated_at = ? WHERE task_id = ?`,
			tombstone, nanos(now), key.TaskID); err != nil {
			return err
		}
		result.BriefTombstoned = true
		_, err = appendAuditTx(tx, actor, "evidence.purged", key.TaskID,
			map[string]any{
				"approval_id": approvalID, "reason": key.Reason,
				"queue_deleted":            result.QueueDeleted,
				"queue_pending_kept":       result.QueuePendingKept,
				"artifact_content_purged":  result.ArtifactContentPurged,
				"effects_redacted":         result.EffectsRedacted,
				"receipts_redacted":        result.ReceiptsRedacted,
				"false_commits_redacted":   result.FalseCommitsRedacted,
				"overrides_redacted":       result.OverridesRedacted,
				"approvals_redacted":       result.ApprovalsRedacted,
				"envelope_digest":          result.EnvelopeDigest,
				"accepted_result_envelope": result.AcceptedResultEnvelope,
			}, now)
		return err
	})
	return result, err
}

func nonNilActions(actions []task.SensitiveAction) []task.SensitiveAction {
	if actions == nil {
		return []task.SensitiveAction{}
	}
	return actions
}

// QueueForTask returns every queue row tied to a task, oldest
// first — the envelope inventory of the owner export.
func (s *Store) QueueForTask(taskID string) ([]QueueItem, error) {
	return s.queueQuery(
		`SELECT `+queueColumns+` FROM queue WHERE task_id = ? ORDER BY seq`, taskID)
}

// AuditForSubject returns every audit entry for one subject
// (a task id for task evidence), oldest first.
func (s *Store) AuditForSubject(subject string) ([]AuditEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT seq, at, actor, kind, subject, detail, prev_hash, hash
		 FROM audit WHERE subject = ? ORDER BY seq`, subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.Seq, &at, &e.Actor, &e.Kind, &e.Subject,
			&e.Detail, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		e.At = fromNanos(at)
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// TracesForTask returns the collaboration traces tied to a task.
func (s *Store) TracesForTask(taskID string) ([]Trace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT seq, at, kind, from_member, to_member, envelope_id, task_id, scope, ref_envelope_id
		 FROM traces WHERE task_id = ? ORDER BY seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var traces []Trace
	for rows.Next() {
		var tr Trace
		var at int64
		var scope string
		if err := rows.Scan(&tr.Seq, &at, &tr.Kind, &tr.From, &tr.To,
			&tr.EnvelopeID, &tr.TaskID, &scope, &tr.RefEnvelopeID); err != nil {
			return nil, err
		}
		tr.At = fromNanos(at)
		tr.Scope = protocol.Scope(scope)
		traces = append(traces, tr)
	}
	return traces, rows.Err()
}

// ArtifactVersionsForTask returns artifact version records
// submitted under a task (metadata and hashes, no content).
func (s *Store) ArtifactVersionsForTask(taskID string) ([]ArtifactVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT `+artifactVersionColumns+`
		 FROM artifact_versions WHERE task_id = ? ORDER BY artifact_id, version`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []ArtifactVersion
	for rows.Next() {
		v, err := scanArtifactVersion(rows)
		if err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}
