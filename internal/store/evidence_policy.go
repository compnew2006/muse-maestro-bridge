package store

// Finite evidence retention, participant access expiry, owner
// holds, and member deletion orders (ADR-0013). This supersedes
// ADR-0012's keep-forever default for task evidence: a closed
// task's evidence content, task mail, and result envelopes are
// deleted by standing policy after a finite retention, with a
// persisted owner warning first and a grace period the warning
// promises. Metadata, hashes, decisions, traces, and the audit
// chain remain (they are the accountability record, not content).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"wakilmesh/internal/evidence"
)

// EvidencePolicy is the owner-configurable evidence lifecycle
// policy. It persists in meta (like operating limits) so the CLI
// beside serve and the service enforce the same numbers, and a
// change is an audited owner act with a reason.
type EvidencePolicy struct {
	// RetentionDays: days after a task closes before its
	// evidence content, task mail, and result envelopes are
	// deleted by policy.
	RetentionDays int `json:"retention_days"`
	// WarningDays: the owner is warned this many days before
	// the deletion date, and deletion never happens earlier
	// than the warned date even if the policy later shortens.
	WarningDays int `json:"warning_days"`
	// ParticipantAccessDays: days after closure during which
	// participants may still fetch the task's artifacts; after
	// that only the owner/maestro can. Zero expires at closure.
	ParticipantAccessDays int `json:"participant_access_days"`
}

// Policy bounds. The floor keeps a typo or a heated moment from
// deleting evidence before disputes surface; the ceiling keeps
// "finite" honest — keep-forever is no longer a setting, an owner
// who needs longer holds the specific task or exports it.
const (
	MinEvidenceRetentionDays     = 7
	MaxEvidenceRetentionDays     = 730
	MinEvidenceWarningDays       = 1
	MaxEvidenceWarningDays       = 30
	MinParticipantAccessDays     = 0
	MaxParticipantAccessDays     = 90
	evidencePolicyMetaKey        = "evidence_policy_v1"
	evidenceDeletionResendAfter  = 7 * 24 * time.Hour
	evidenceDeletionOrderPending = "pending"
	evidenceDeletionOrderSent    = "sent"
	evidenceDeletionOrderAcked   = "acked"
	evidenceDeletionOrderBlocked = "blocked_stale_skill"
	evidenceDeletionOrderRevoked = "blocked_revoked"
	evidenceDeletionOrderUnknown = "blocked_unknown_member"
)

// DefaultEvidencePolicy is the documented default (ADR-0013):
// 90 days retention (a quarter for disputes, follow-up repair,
// and owner export, without keeping content forever), warning
// 14 days before deletion (two weekly owner cycles to export or
// hold), participant access 30 days (a month of follow-up, then
// owner/maestro only).
func DefaultEvidencePolicy() EvidencePolicy {
	return EvidencePolicy{RetentionDays: 90, WarningDays: 14, ParticipantAccessDays: 30}
}

// Validate enforces the policy bounds.
func (p EvidencePolicy) Validate() error {
	if p.RetentionDays < MinEvidenceRetentionDays || p.RetentionDays > MaxEvidenceRetentionDays {
		return fmt.Errorf("store: evidence retention_days=%d outside %d..%d",
			p.RetentionDays, MinEvidenceRetentionDays, MaxEvidenceRetentionDays)
	}
	if p.WarningDays < MinEvidenceWarningDays || p.WarningDays > MaxEvidenceWarningDays {
		return fmt.Errorf("store: evidence warning_days=%d outside %d..%d",
			p.WarningDays, MinEvidenceWarningDays, MaxEvidenceWarningDays)
	}
	if p.WarningDays >= p.RetentionDays {
		return fmt.Errorf("store: evidence warning_days=%d must be less than retention_days=%d",
			p.WarningDays, p.RetentionDays)
	}
	if p.ParticipantAccessDays < MinParticipantAccessDays || p.ParticipantAccessDays > MaxParticipantAccessDays {
		return fmt.Errorf("store: participant_access_days=%d outside %d..%d",
			p.ParticipantAccessDays, MinParticipantAccessDays, MaxParticipantAccessDays)
	}
	if p.ParticipantAccessDays > p.RetentionDays {
		return fmt.Errorf("store: participant_access_days=%d must not exceed retention_days=%d (the content is gone after that)",
			p.ParticipantAccessDays, p.RetentionDays)
	}
	return nil
}

func evidencePolicyTx(tx *sql.Tx) (EvidencePolicy, bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, evidencePolicyMetaKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultEvidencePolicy(), false, nil
	}
	if err != nil {
		return EvidencePolicy{}, false, err
	}
	var policy EvidencePolicy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return EvidencePolicy{}, false, fmt.Errorf("store: stored evidence policy corrupt: %w", err)
	}
	if err := policy.Validate(); err != nil {
		return EvidencePolicy{}, false, err
	}
	return policy, true, nil
}

// evidencePolicyLocked reads the policy; caller holds s.mu.
func (s *Store) evidencePolicyLocked() (EvidencePolicy, bool, error) {
	var policy EvidencePolicy
	var ownerSet bool
	err := s.withTxLocked(func(tx *sql.Tx) error {
		var err error
		policy, ownerSet, err = evidencePolicyTx(tx)
		return err
	})
	return policy, ownerSet, err
}

// EvidencePolicy returns the effective policy and whether the
// owner set it explicitly (false = the ADR-0013 default).
func (s *Store) EvidencePolicy() (EvidencePolicy, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evidencePolicyLocked()
}

// SetEvidencePolicy persists an owner-set policy and audits the
// change with its reason. Shortening never accelerates a task
// past the deletion date its warning already promised, and an
// unwarned task that becomes overdue still gets its warning plus
// the full warning grace before deletion.
func (s *Store) SetEvidencePolicy(policy EvidencePolicy, actor, reason string, now time.Time) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(actor) == "" {
		return errors.New("store: evidence policy actor is required")
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return errors.New("store: evidence policy change requires a reason of at most 512 bytes")
	}
	if err := requireNow(now); err != nil {
		return err
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.withTx(func(tx *sql.Tx) error {
		old, ownerSet, err := evidencePolicyTx(tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			evidencePolicyMetaKey, string(raw)); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "evidence.policy_updated", "evidence_policy",
			map[string]any{
				"reason": reason, "was_owner_set": ownerSet,
				"old_retention_days": old.RetentionDays, "old_warning_days": old.WarningDays,
				"old_participant_access_days": old.ParticipantAccessDays,
				"retention_days":              policy.RetentionDays, "warning_days": policy.WarningDays,
				"participant_access_days": policy.ParticipantAccessDays,
			}, now)
		return err
	})
}

// EvidenceLifecycle is one task's retention record: warning, hold,
// and purge stamps. Metadata only.
type EvidenceLifecycle struct {
	TaskID            string
	WarnedAt          *time.Time
	WarnedDeleteAfter *time.Time
	HeldAt            *time.Time
	HeldBy            string
	HoldReason        string
	PurgedAt          *time.Time
	PurgeReason       string
	PurgeDigest       string
	PurgeApprovalID   string
}

func scanEvidenceLifecycle(row interface{ Scan(...any) error }) (EvidenceLifecycle, error) {
	var lc EvidenceLifecycle
	var warned, warnedAfter, held, purged sql.NullInt64
	err := row.Scan(&lc.TaskID, &warned, &warnedAfter, &held, &lc.HeldBy,
		&lc.HoldReason, &purged, &lc.PurgeReason, &lc.PurgeDigest, &lc.PurgeApprovalID)
	if err != nil {
		return EvidenceLifecycle{}, err
	}
	lc.WarnedAt = nullNanos(warned)
	lc.WarnedDeleteAfter = nullNanos(warnedAfter)
	lc.HeldAt = nullNanos(held)
	lc.PurgedAt = nullNanos(purged)
	return lc, nil
}

const evidenceLifecycleColumns = `task_id, warned_at, warned_delete_after, held_at, held_by,
	hold_reason, purged_at, purge_reason, purge_digest, purge_approval_id`

func evidenceLifecycleTx(tx *sql.Tx, taskID string) (EvidenceLifecycle, bool, error) {
	lc, err := scanEvidenceLifecycle(tx.QueryRow(
		`SELECT `+evidenceLifecycleColumns+` FROM evidence_lifecycle WHERE task_id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return EvidenceLifecycle{TaskID: taskID}, false, nil
	}
	if err != nil {
		return EvidenceLifecycle{}, false, err
	}
	return lc, true, nil
}

// EvidenceLifecycleFor returns one task's lifecycle record.
func (s *Store) EvidenceLifecycleFor(taskID string) (EvidenceLifecycle, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lc, err := scanEvidenceLifecycle(s.db.QueryRow(
		`SELECT `+evidenceLifecycleColumns+` FROM evidence_lifecycle WHERE task_id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return EvidenceLifecycle{TaskID: taskID}, false, nil
	}
	if err != nil {
		return EvidenceLifecycle{}, false, err
	}
	return lc, true, nil
}

func upsertLifecycleTx(tx *sql.Tx, lc EvidenceLifecycle) error {
	_, err := tx.Exec(
		`INSERT INTO evidence_lifecycle (`+evidenceLifecycleColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET
		   warned_at = excluded.warned_at,
		   warned_delete_after = excluded.warned_delete_after,
		   held_at = excluded.held_at, held_by = excluded.held_by,
		   hold_reason = excluded.hold_reason,
		   purged_at = excluded.purged_at, purge_reason = excluded.purge_reason,
		   purge_digest = excluded.purge_digest,
		   purge_approval_id = excluded.purge_approval_id`,
		lc.TaskID, timePtrNanos(lc.WarnedAt), timePtrNanos(lc.WarnedDeleteAfter),
		timePtrNanos(lc.HeldAt), lc.HeldBy, lc.HoldReason,
		timePtrNanos(lc.PurgedAt), lc.PurgeReason, lc.PurgeDigest, lc.PurgeApprovalID)
	return err
}

func recordEvidencePurgedTx(tx *sql.Tx, taskID, reason, digest, approvalID string, now time.Time) error {
	lc, _, err := evidenceLifecycleTx(tx, taskID)
	if err != nil {
		return err
	}
	purgedAt := now.UTC()
	lc.PurgedAt = &purgedAt
	lc.PurgeReason = reason
	lc.PurgeDigest = digest
	lc.PurgeApprovalID = approvalID
	return upsertLifecycleTx(tx, lc)
}

// SetEvidenceHold places or releases an owner hold on one task's
// evidence: while held, retention neither warns nor deletes it.
// The hold is the per-task escape from the finite default (legal
// dispute, long follow-up) and is audited with its reason.
func (s *Store) SetEvidenceHold(taskID string, hold bool, actor, reason string, now time.Time) error {
	if strings.TrimSpace(actor) == "" {
		return errors.New("store: evidence hold actor is required")
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return errors.New("store: evidence hold requires a reason of at most 512 bytes")
	}
	if err := requireNow(now); err != nil {
		return err
	}
	return s.withTxAudited(func(tx *sql.Tx) error {
		if _, found, err := getTaskTx(tx, taskID); err != nil {
			return err
		} else if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		lc, _, err := evidenceLifecycleTx(tx, taskID)
		if err != nil {
			return err
		}
		if lc.PurgedAt != nil {
			return &rejection{fmt.Errorf(
				"%w: task %s evidence already purged at %s; a hold cannot restore it",
				ErrEvidencePurgeRefused, taskID, lc.PurgedAt.Format(time.RFC3339))}
		}
		kind := "evidence.hold_released"
		if hold {
			heldAt := now.UTC()
			lc.HeldAt = &heldAt
			lc.HeldBy = actor
			lc.HoldReason = reason
			kind = "evidence.held"
		} else {
			lc.HeldAt = nil
			lc.HeldBy = ""
			lc.HoldReason = ""
		}
		if err := upsertLifecycleTx(tx, lc); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, kind, taskID,
			map[string]any{"reason": reason}, now)
		return err
	})
}

// EvidenceDue is one closed task on the retention clock.
type EvidenceDue struct {
	TaskID          string
	State           TaskState
	ClosedAt        time.Time
	WarnAt          time.Time
	DeleteAfter     time.Time
	AccessExpiresAt time.Time
	WarnedAt        *time.Time
	Held            bool
	HoldReason      string
}

// EvidenceRetentionPreview is the read-only retention picture:
// the effective policy and every closed, unpurged task with its
// warning/deletion/access-expiry dates.
type EvidenceRetentionPreview struct {
	Policy   EvidencePolicy
	OwnerSet bool
	Tasks    []EvidenceDue
}

func evidenceDue(policy EvidencePolicy, t Task, lc EvidenceLifecycle) EvidenceDue {
	closed := t.UpdatedAt
	if t.ClosedAt != nil {
		closed = *t.ClosedAt
	}
	deleteAfter := closed.Add(time.Duration(policy.RetentionDays) * 24 * time.Hour)
	if lc.WarnedDeleteAfter != nil && lc.WarnedDeleteAfter.After(deleteAfter) {
		// The warning promised a date; a later policy shortening
		// never accelerates past it.
		deleteAfter = *lc.WarnedDeleteAfter
	}
	return EvidenceDue{
		TaskID: t.ID, State: t.State, ClosedAt: closed,
		WarnAt:          closed.Add(time.Duration(policy.RetentionDays-policy.WarningDays) * 24 * time.Hour),
		DeleteAfter:     deleteAfter,
		AccessExpiresAt: closed.Add(time.Duration(policy.ParticipantAccessDays) * 24 * time.Hour),
		WarnedAt:        lc.WarnedAt,
		Held:            lc.HeldAt != nil,
		HoldReason:      lc.HoldReason,
	}
}

func evidenceDueTx(tx *sql.Tx, policy EvidencePolicy) ([]EvidenceDue, map[string]Task, error) {
	rows, err := tx.Query(
		`SELECT ` + taskColumns + ` FROM tasks
		 WHERE state IN ('accepted', 'cancelled', 'outcome_resolved')
		 ORDER BY COALESCE(closed_at, updated_at), task_id`)
	if err != nil {
		return nil, nil, err
	}
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var dues []EvidenceDue
	byID := map[string]Task{}
	for _, t := range tasks {
		lc, _, err := evidenceLifecycleTx(tx, t.ID)
		if err != nil {
			return nil, nil, err
		}
		if lc.PurgedAt != nil {
			continue
		}
		dues = append(dues, evidenceDue(policy, t, lc))
		byID[t.ID] = t
	}
	return dues, byID, nil
}

// EvidenceRetentionPreviewAt lists closed unpurged tasks on the
// retention clock, soonest deletion first.
func (s *Store) EvidenceRetentionPreviewAt(now time.Time) (EvidenceRetentionPreview, error) {
	if err := requireNow(now); err != nil {
		return EvidenceRetentionPreview{}, err
	}
	var preview EvidenceRetentionPreview
	err := s.withTx(func(tx *sql.Tx) error {
		policy, ownerSet, err := evidencePolicyTx(tx)
		if err != nil {
			return err
		}
		dues, _, err := evidenceDueTx(tx, policy)
		if err != nil {
			return err
		}
		preview = EvidenceRetentionPreview{Policy: policy, OwnerSet: ownerSet, Tasks: dues}
		return nil
	})
	return preview, err
}

// raiseAlertTx persists an owner alert inside tx unless an
// unacknowledged one of the same kind+member already stands.
func raiseAlertTx(tx *sql.Tx, kind, member, detail string, now time.Time) error {
	if len(detail) > 1024 {
		detail = detail[:1024]
	}
	var existing int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM alerts WHERE kind = ? AND member = ? AND acknowledged_at IS NULL`,
		kind, member).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return nil
	}
	if _, err := tx.Exec(
		`INSERT INTO alerts (kind, member, detail, created_at) VALUES (?, ?, ?, ?)`,
		kind, member, detail, nanos(now)); err != nil {
		return err
	}
	_, err := appendAuditTx(tx, "maestro", "alert.raised", member,
		map[string]any{"alert_kind": kind, "detail": detail}, now)
	return err
}

func clearAlertsTx(tx *sql.Tx, kind, member string, now time.Time) error {
	res, err := tx.Exec(
		`UPDATE alerts SET acknowledged_at = ?
		 WHERE kind = ? AND member = ? AND acknowledged_at IS NULL`,
		nanos(now), kind, member)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		_, err = appendAuditTx(tx, "maestro", "alert.cleared", member,
			map[string]any{"alert_kind": kind, "count": int(n)}, now)
	}
	return err
}

// EvidenceRetentionResult reports one policy retention pass.
type EvidenceRetentionResult struct {
	Policy      EvidencePolicy
	OwnerSet    bool
	Warned      []EvidenceDue
	Purged      []EvidencePurgeResult
	HeldSkipped int
}

// ApplyEvidenceRetention runs one standing-policy pass (ADR-0013):
// warn the owner (persisted alert + audit) for every closed task
// inside its warning window, and purge every warned task whose
// deletion date has arrived — content, task mail (acked and
// unacked), and results out; hashes/metadata/audit remain;
// signed deletion orders created for participants. Held tasks are
// skipped entirely. Deletion under this policy is the documented
// standing owner approval; a one-off earlier deletion still goes
// through the owner-approved evidence-purge.
func (s *Store) ApplyEvidenceRetention(actor string, now time.Time) (EvidenceRetentionResult, error) {
	if strings.TrimSpace(actor) == "" {
		return EvidenceRetentionResult{}, errors.New("store: evidence retention actor is required")
	}
	if err := requireNow(now); err != nil {
		return EvidenceRetentionResult{}, err
	}
	var result EvidenceRetentionResult
	err := s.withTx(func(tx *sql.Tx) error {
		policy, ownerSet, err := evidencePolicyTx(tx)
		if err != nil {
			return err
		}
		result.Policy = policy
		result.OwnerSet = ownerSet
		dues, byID, err := evidenceDueTx(tx, policy)
		if err != nil {
			return err
		}
		for _, due := range dues {
			if due.Held {
				result.HeldSkipped++
				continue
			}
			t := byID[due.TaskID]
			lc, _, err := evidenceLifecycleTx(tx, due.TaskID)
			if err != nil {
				return err
			}
			if lc.WarnedAt == nil && !now.UTC().Before(due.WarnAt) {
				warnedAt := now.UTC()
				deleteAfter := due.ClosedAt.Add(time.Duration(policy.RetentionDays) * 24 * time.Hour)
				grace := warnedAt.Add(time.Duration(policy.WarningDays) * 24 * time.Hour)
				if grace.After(deleteAfter) {
					deleteAfter = grace
				}
				lc.WarnedAt = &warnedAt
				lc.WarnedDeleteAfter = &deleteAfter
				if err := upsertLifecycleTx(tx, lc); err != nil {
					return err
				}
				due.WarnedAt = &warnedAt
				due.DeleteAfter = deleteAfter
				if _, err := appendAuditTx(tx, actor, "evidence.retention_warning", due.TaskID,
					map[string]any{
						"closed_at":        due.ClosedAt.Format(time.RFC3339),
						"delete_after":     deleteAfter.Format(time.RFC3339),
						"retention_days":   policy.RetentionDays,
						"warning_days":     policy.WarningDays,
						"policy_owner_set": ownerSet,
					}, now); err != nil {
					return err
				}
				if err := raiseAlertTx(tx, "evidence_retention_warning", due.TaskID,
					fmt.Sprintf("task %s evidence will be deleted by retention policy after %s "+
						"(closed %s, retention %dd, warning %dd); export it (maestro evidence-export) "+
						"or hold it (maestro evidence-hold) before then if it must stay",
						due.TaskID, deleteAfter.Format(time.RFC3339),
						due.ClosedAt.Format(time.RFC3339), policy.RetentionDays, policy.WarningDays),
					now); err != nil {
					return err
				}
				result.Warned = append(result.Warned, due)
			}
			if lc.WarnedAt != nil && !now.UTC().Before(due.DeleteAfter) {
				scope, err := purgeScopeTx(tx, due.TaskID, true)
				if err != nil {
					return err
				}
				purged, err := purgeTaskEvidenceTx(tx, t, scope, actor,
					"[evidence purged by retention policy]",
					evidence.ReasonRetentionExpired, "", true,
					map[string]any{
						"closed_at":        due.ClosedAt.Format(time.RFC3339),
						"warned_at":        lc.WarnedAt.Format(time.RFC3339),
						"delete_after":     due.DeleteAfter.Format(time.RFC3339),
						"retention_days":   policy.RetentionDays,
						"warning_days":     policy.WarningDays,
						"policy_owner_set": ownerSet,
					}, now)
				if err != nil {
					return err
				}
				if err := clearAlertsTx(tx, "evidence_retention_warning", due.TaskID, now); err != nil {
					return err
				}
				if err := raiseAlertTx(tx, "evidence_retention_purged", due.TaskID,
					fmt.Sprintf("task %s evidence deleted by retention policy: %d envelopes, "+
						"%d artifact contents; hashes/metadata/audit remain; %d signed deletion "+
						"order(s) created for participants, acknowledgements tracked in evidence_deletion_orders",
						due.TaskID, purged.QueueDeleted, purged.ArtifactContentPurged,
						purged.DeletionOrdersCreated), now); err != nil {
					return err
				}
				result.Purged = append(result.Purged, purged)
			}
		}
		return nil
	})
	if err == nil && len(result.Purged) > 0 {
		s.checkpointWAL()
	}
	return result, err
}

// checkpointWAL truncates the WAL after a purge so deleted
// content does not linger in the write-ahead log. Best effort:
// the purge already committed.
func (s *Store) checkpointWAL() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
}

// evidenceParticipantsTx lists every member who may hold a local
// copy of the task's evidence: assignee and past assignees,
// seated reviewers, artifact submitters/creators under the task,
// result senders, and queue counterparties. The maestro itself
// is excluded (its copy is the one being purged); renamed-away
// names resolve to the current roster name.
func evidenceParticipantsTx(tx *sql.Tx, t Task) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(name string) error {
		if name == "" || name == "owner" {
			return nil
		}
		resolved, _, err := resolveNameTx(tx, name)
		if err != nil {
			return err
		}
		if resolved == "" || seen[resolved] {
			return nil
		}
		// Exclude the maestro (role on the roster).
		var role string
		err = tx.QueryRow(`SELECT current_role FROM members WHERE name = ?`, resolved).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			// Not on the roster (renamed away and released, or a
			// historical name): still record the order so the
			// gap is visible, marked blocked at creation.
			seen[resolved] = true
			out = append(out, resolved)
			return nil
		}
		if err != nil {
			return err
		}
		if role == "maestro" {
			return nil
		}
		seen[resolved] = true
		out = append(out, resolved)
		return nil
	}
	if err := add(t.Assignee); err != nil {
		return nil, err
	}
	for _, name := range t.PastAssignees {
		if err := add(name); err != nil {
			return nil, err
		}
	}
	queries := []string{
		`SELECT DISTINCT a.reviewer FROM review_assignments a
		 JOIN review_rounds r ON r.id = a.round_id WHERE r.task_id = ?`,
		`SELECT DISTINCT submitted_by FROM artifact_versions WHERE task_id = ?`,
		`SELECT DISTINCT a.created_by FROM artifacts a
		 JOIN artifact_versions v ON v.artifact_id = a.artifact_id WHERE v.task_id = ?`,
		`SELECT DISTINCT from_member FROM task_results WHERE task_id = ?`,
		`SELECT DISTINCT from_member FROM queue WHERE task_id = ?`,
		`SELECT DISTINCT to_member FROM queue WHERE task_id = ?`,
	}
	for _, query := range queries {
		rows, err := tx.Query(query, t.ID)
		if err != nil {
			return nil, err
		}
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			names = append(names, name)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, name := range names {
			if err := add(name); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// EvidenceDeletionOrder is one member's deletion order record.
type EvidenceDeletionOrder struct {
	TaskID                 string
	Member                 string
	State                  string
	Reason                 string
	OrderEnvelopeID        string
	Attempts               int
	RequestedAt            time.Time
	SentAt                 *time.Time
	AckedAt                *time.Time
	InboundDeleted         int
	OutboundDeleted        int
	ArtifactFilesDeleted   int
	ArtifactRecordsDeleted int
	Detail                 string
}

const evidenceDeletionOrderColumns = `task_id, member, state, reason, order_envelope_id,
	attempts, requested_at, sent_at, acked_at, inbound_deleted, outbound_deleted,
	artifact_files_deleted, artifact_records_deleted, detail`

func scanEvidenceDeletionOrder(row interface{ Scan(...any) error }) (EvidenceDeletionOrder, error) {
	var o EvidenceDeletionOrder
	var requested int64
	var sent, acked sql.NullInt64
	err := row.Scan(&o.TaskID, &o.Member, &o.State, &o.Reason, &o.OrderEnvelopeID,
		&o.Attempts, &requested, &sent, &acked, &o.InboundDeleted, &o.OutboundDeleted,
		&o.ArtifactFilesDeleted, &o.ArtifactRecordsDeleted, &o.Detail)
	if err != nil {
		return EvidenceDeletionOrder{}, err
	}
	o.RequestedAt = fromNanos(requested)
	o.SentAt = nullNanos(sent)
	o.AckedAt = nullNanos(acked)
	return o, nil
}

// createDeletionOrdersTx records one order per participant.
// Already-acked orders stay acked (a second purge of late mail
// does not resurrect a completed deletion); revoked or unknown
// members are recorded blocked, visibly, never silently dropped.
func createDeletionOrdersTx(tx *sql.Tx, taskID string, participants []string, reason string, now time.Time) (int, error) {
	created := 0
	for _, member := range participants {
		state := evidenceDeletionOrderPending
		var revoked int
		err := tx.QueryRow(`SELECT revoked FROM members WHERE name = ?`, member).Scan(&revoked)
		if errors.Is(err, sql.ErrNoRows) {
			state = evidenceDeletionOrderUnknown
		} else if err != nil {
			return created, err
		} else if revoked != 0 {
			state = evidenceDeletionOrderRevoked
		}
		res, err := tx.Exec(
			`INSERT INTO evidence_deletion_orders
			 (task_id, member, state, reason, requested_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(task_id, member) DO UPDATE SET
			   state = CASE WHEN evidence_deletion_orders.state = 'acked'
			                THEN 'acked' ELSE excluded.state END,
			   reason = excluded.reason`,
			taskID, member, state, reason, nanos(now))
		if err != nil {
			return created, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			created++
		}
	}
	return created, nil
}

// EvidenceDeletionOrders lists orders, optionally for one task
// (empty = all), oldest first.
func (s *Store) EvidenceDeletionOrders(taskID string) ([]EvidenceDeletionOrder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT ` + evidenceDeletionOrderColumns + ` FROM evidence_deletion_orders`
	var args []any
	if taskID != "" {
		query += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY requested_at, task_id, member`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orders []EvidenceDeletionOrder
	for rows.Next() {
		o, err := scanEvidenceDeletionOrder(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// PendingEvidenceDeletionOrders returns orders the maestro should
// (re)send now: pending, blocked only by a stale skill (the
// member may have updated since), and sent-but-unacknowledged
// past the resend window (a lost ack re-orders; deletion is
// idempotent and the repeat ack truthfully reports zeros).
func (s *Store) PendingEvidenceDeletionOrders(now time.Time) ([]EvidenceDeletionOrder, error) {
	if err := requireNow(now); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT `+evidenceDeletionOrderColumns+` FROM evidence_deletion_orders
		 WHERE state IN (?, ?, ?)
		    OR (state = ? AND sent_at IS NOT NULL AND sent_at < ?)
		 ORDER BY requested_at, task_id, member`,
		evidenceDeletionOrderPending, evidenceDeletionOrderBlocked,
		evidenceDeletionOrderUnknown,
		evidenceDeletionOrderSent, nanos(now.Add(-evidenceDeletionResendAfter)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orders []EvidenceDeletionOrder
	for rows.Next() {
		o, err := scanEvidenceDeletionOrder(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// MarkEvidenceOrderSent records a signed order's dispatch.
func (s *Store) MarkEvidenceOrderSent(taskID, member, envelopeID string, now time.Time) error {
	return s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE evidence_deletion_orders
			 SET state = ?, order_envelope_id = ?, attempts = attempts + 1,
			     sent_at = ?, detail = ''
			 WHERE task_id = ? AND member = ? AND state != ?`,
			evidenceDeletionOrderSent, envelopeID, nanos(now), taskID, member,
			evidenceDeletionOrderAcked)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("store: no open deletion order for task %s member %s", taskID, member)
		}
		_, err = appendAuditTx(tx, "maestro", "evidence.deletion_ordered", taskID,
			map[string]any{"member": member, "envelope_id": envelopeID}, now)
		return err
	})
}

// MarkEvidenceOrderBlocked records why an order cannot be sent
// yet (stale skill, revoked, unknown), visibly and audited once
// per state change.
func (s *Store) MarkEvidenceOrderBlocked(taskID, member, state, detail string, now time.Time) error {
	switch state {
	case evidenceDeletionOrderBlocked, evidenceDeletionOrderRevoked, evidenceDeletionOrderUnknown:
	default:
		return fmt.Errorf("store: deletion order blocked state %q", state)
	}
	return s.withTx(func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRow(
			`SELECT state FROM evidence_deletion_orders WHERE task_id = ? AND member = ?`,
			taskID, member).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: no deletion order for task %s member %s", taskID, member)
		}
		if err != nil {
			return err
		}
		if current == evidenceDeletionOrderAcked || current == state {
			return nil
		}
		if _, err := tx.Exec(
			`UPDATE evidence_deletion_orders SET state = ?, detail = ?
			 WHERE task_id = ? AND member = ?`,
			state, detail, taskID, member); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, "maestro", "evidence.deletion_blocked", taskID,
			map[string]any{"member": member, "state": state, "detail": detail}, now)
		return err
	})
}

// recordEvidenceDeletedTx applies a member's signed deletion
// acknowledgement inside the envelope accept transaction: the
// order closes with the client's counts, audited. An ack with no
// matching order is still recorded (marked unordered) — the
// envelope itself is authenticated, and losing the record would
// be worse than flagging it.
func recordEvidenceDeletedTx(tx *sql.Tx, member string, ack evidence.Deleted, now time.Time) error {
	var state, orderEnvelopeID string
	err := tx.QueryRow(
		`SELECT state, order_envelope_id FROM evidence_deletion_orders
		 WHERE task_id = ? AND member = ?`, ack.TaskID, member).Scan(&state, &orderEnvelopeID)
	ordered := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if ordered && state == evidenceDeletionOrderAcked {
		// Duplicate ack (redelivery absorbed by dedup normally;
		// a fresh envelope repeating the ack changes nothing).
		return nil
	}
	if ordered {
		if _, err := tx.Exec(
			`UPDATE evidence_deletion_orders
			 SET state = ?, acked_at = ?, inbound_deleted = ?, outbound_deleted = ?,
			     artifact_files_deleted = ?, artifact_records_deleted = ?, detail = ?
			 WHERE task_id = ? AND member = ?`,
			evidenceDeletionOrderAcked, nanos(now), ack.InboundDeleted, ack.OutboundDeleted,
			ack.ArtifactFilesDeleted, ack.ArtifactRecordsDeleted, ack.Detail,
			ack.TaskID, member); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			`INSERT INTO evidence_deletion_orders
			 (task_id, member, state, reason, order_envelope_id, attempts,
			  requested_at, acked_at, inbound_deleted, outbound_deleted,
			  artifact_files_deleted, artifact_records_deleted, detail)
			 VALUES (?, ?, ?, '', ?, 0, ?, ?, ?, ?, ?, ?, ?)`,
			ack.TaskID, member, evidenceDeletionOrderAcked, ack.OrderEnvelopeID,
			nanos(now), nanos(now), ack.InboundDeleted, ack.OutboundDeleted,
			ack.ArtifactFilesDeleted, ack.ArtifactRecordsDeleted,
			"unordered acknowledgement recorded"); err != nil {
			return err
		}
	}
	_, err = appendAuditTx(tx, member, "evidence.deletion_acknowledged", ack.TaskID,
		map[string]any{
			"member": member, "ordered": ordered,
			"order_envelope_id":        ack.OrderEnvelopeID,
			"scope":                    ack.Scope,
			"inbound_deleted":          ack.InboundDeleted,
			"outbound_deleted":         ack.OutboundDeleted,
			"artifact_files_deleted":   ack.ArtifactFilesDeleted,
			"artifact_records_deleted": ack.ArtifactRecordsDeleted,
		}, now)
	return err
}
