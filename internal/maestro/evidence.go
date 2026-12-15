package maestro

// Owner evidence export and deletion-order dispatch (ADR-0012/0013): one JSON bundle per task for
// the owner, assembled on the maestro's local operator surface
// only. There is deliberately no MCP or member path to it: the
// bundle holds result/evidence content, and its only readers are
// the owner and the maestro. The CLI writes it 0600, keeps the existing file instead of
// overwriting, and audits the export with the bundle hash.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"wakilmesh/internal/evidence"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// EvidenceExport is the owner bundle for one task. Envelopes
// sealed to the maestro carry their opened payload; envelopes
// sealed to a member (assign, review.request copies, notices)
// are listed as metadata with the recipient named — the maestro
// cannot open them and the export never fabricates content.
type EvidenceExport struct {
	ExportedAt time.Time `json:"exported_at"`
	ExportedBy string    `json:"exported_by"`
	Task       struct {
		ID                       string          `json:"id"`
		Title                    string          `json:"title"`
		State                    string          `json:"state"`
		Mode                     string          `json:"mode"`
		Sensitivity              string          `json:"sensitivity"`
		SideEffectClass          string          `json:"side_effect_class"`
		Assignee                 string          `json:"assignee"`
		PastAssignees            []string        `json:"past_assignees,omitempty"`
		Attempt                  int             `json:"attempt"`
		ClassificationReason     string          `json:"classification_reason"`
		SensitiveActions         []string        `json:"sensitive_actions,omitempty"`
		OwnerApprovalState       string          `json:"owner_approval_state"`
		PlanRevision             int             `json:"plan_revision"`
		ResultEnvelopeID         string          `json:"result_envelope_id,omitempty"`
		AcceptedResultEnvelopeID string          `json:"accepted_result_envelope_id,omitempty"`
		RepairRounds             int             `json:"repair_rounds"`
		CreatedAt                time.Time       `json:"created_at"`
		UpdatedAt                time.Time       `json:"updated_at"`
		ClosedAt                 *time.Time      `json:"closed_at,omitempty"`
		Brief                    json.RawMessage `json:"brief"`
	} `json:"task"`
	Envelopes []struct {
		EnvelopeID string          `json:"envelope_id"`
		From       string          `json:"from"`
		To         string          `json:"to"`
		Type       string          `json:"type"`
		Status     string          `json:"status"`
		EnqueuedAt time.Time       `json:"enqueued_at"`
		AckedAt    *time.Time      `json:"acked_at,omitempty"`
		Payload    json.RawMessage `json:"payload,omitempty"`
		SealedTo   string          `json:"sealed_to,omitempty"`
		// PayloadOmitted names why an openable payload is not in
		// the bundle (artifact chunk bytes without the explicit
		// content flag).
		PayloadOmitted string `json:"payload_omitted,omitempty"`
	} `json:"envelopes"`
	Results []struct {
		EnvelopeID  string    `json:"envelope_id"`
		From        string    `json:"from"`
		Disposition string    `json:"disposition"`
		At          time.Time `json:"at"`
	} `json:"results"`
	Reviews []struct {
		Round            int    `json:"round"`
		State            string `json:"state"`
		ResultEnvelopeID string `json:"result_envelope_id"`
		Executor         string `json:"executor"`
		Required         int    `json:"required"`
		Decision         string `json:"decision,omitempty"`
		DecidedBy        string `json:"decided_by,omitempty"`
		Seats            []struct {
			Reviewer          string     `json:"reviewer"`
			Verdict           string     `json:"verdict,omitempty"`
			VerdictEnvelopeID string     `json:"verdict_envelope_id,omitempty"`
			VerdictAt         *time.Time `json:"verdict_at,omitempty"`
		} `json:"seats"`
	} `json:"reviews"`
	Effects []struct {
		ID            int64     `json:"id"`
		EffectType    string    `json:"effect_type"`
		Description   string    `json:"description"`
		Target        string    `json:"target"`
		From          string    `json:"from"`
		Decision      string    `json:"decision"`
		Code          string    `json:"code,omitempty"`
		Rule          string    `json:"rule"`
		Confirmed     bool      `json:"confirmed"`
		Receipt       string    `json:"receipt,omitempty"`
		ApprovalID    string    `json:"approval_id,omitempty"`
		ApprovalState string    `json:"approval_state,omitempty"`
		At            time.Time `json:"at"`
	} `json:"effects"`
	FalseCommits []struct {
		EnvelopeID string    `json:"envelope_id"`
		From       string    `json:"from"`
		Code       string    `json:"code"`
		Detail     string    `json:"detail"`
		Honest     bool      `json:"honest"`
		At         time.Time `json:"at"`
	} `json:"false_commits"`
	Approvals []struct {
		ID             string     `json:"id"`
		Kind           string     `json:"kind"`
		Subject        string     `json:"subject"`
		Detail         string     `json:"detail"`
		RequestedBy    string     `json:"requested_by"`
		State          string     `json:"state"`
		DecidedBy      string     `json:"decided_by,omitempty"`
		DecisionReason string     `json:"decision_reason,omitempty"`
		CreatedAt      time.Time  `json:"created_at"`
		DecidedAt      *time.Time `json:"decided_at,omitempty"`
		ConsumedAt     *time.Time `json:"consumed_at,omitempty"`
	} `json:"approvals"`
	Overrides []struct {
		ID            string    `json:"id"`
		Member        string    `json:"member"`
		Source        string    `json:"source"`
		Action        string    `json:"action"`
		Detail        string    `json:"detail"`
		NarrowedScope string    `json:"narrowed_scope,omitempty"`
		EnvelopeID    string    `json:"envelope_id,omitempty"`
		Actor         string    `json:"actor"`
		Outcome       string    `json:"outcome"`
		CreatedAt     time.Time `json:"created_at"`
	} `json:"overrides"`
	Artifacts []struct {
		ArtifactID  string `json:"artifact_id"`
		Version     int    `json:"version"`
		Mode        string `json:"mode"`
		Size        int64  `json:"size"`
		SHA256      string `json:"sha256"`
		State       string `json:"state"`
		SubmittedBy string `json:"submitted_by"`
		Reference   string `json:"reference,omitempty"`
		ContentB64  string `json:"content_base64,omitempty"`
		ContentNote string `json:"content_note,omitempty"`
	} `json:"artifacts"`
	Traces []struct {
		Seq           int64     `json:"seq"`
		At            time.Time `json:"at"`
		Kind          string    `json:"kind"`
		From          string    `json:"from"`
		To            string    `json:"to,omitempty"`
		EnvelopeID    string    `json:"envelope_id"`
		Scope         string    `json:"scope,omitempty"`
		RefEnvelopeID string    `json:"ref_envelope_id,omitempty"`
	} `json:"traces"`
	Lifecycle *struct {
		WarnedAt          *time.Time `json:"warned_at,omitempty"`
		WarnedDeleteAfter *time.Time `json:"warned_delete_after,omitempty"`
		HeldAt            *time.Time `json:"held_at,omitempty"`
		HeldBy            string     `json:"held_by,omitempty"`
		HoldReason        string     `json:"hold_reason,omitempty"`
		PurgedAt          *time.Time `json:"purged_at,omitempty"`
		PurgeReason       string     `json:"purge_reason,omitempty"`
		PurgeDigest       string     `json:"purge_digest,omitempty"`
		PurgeApprovalID   string     `json:"purge_approval_id,omitempty"`
	} `json:"evidence_lifecycle,omitempty"`
	DeletionOrders []struct {
		Member                 string     `json:"member"`
		State                  string     `json:"state"`
		Reason                 string     `json:"reason"`
		OrderEnvelopeID        string     `json:"order_envelope_id,omitempty"`
		Attempts               int        `json:"attempts"`
		RequestedAt            time.Time  `json:"requested_at"`
		SentAt                 *time.Time `json:"sent_at,omitempty"`
		AckedAt                *time.Time `json:"acked_at,omitempty"`
		InboundDeleted         int        `json:"inbound_deleted"`
		OutboundDeleted        int        `json:"outbound_deleted"`
		ArtifactFilesDeleted   int        `json:"artifact_files_deleted"`
		ArtifactRecordsDeleted int        `json:"artifact_records_deleted"`
		Detail                 string     `json:"detail,omitempty"`
	} `json:"evidence_deletion_orders,omitempty"`
	Audit []struct {
		Seq    int64           `json:"seq"`
		At     time.Time       `json:"at"`
		Actor  string          `json:"actor"`
		Kind   string          `json:"kind"`
		Detail json.RawMessage `json:"detail"`
		Hash   string          `json:"hash"`
	} `json:"audit"`
}

// ExportEvidence assembles the owner bundle for one task.
// Artifact bytes ride along only when includeArtifactContent is
// set; otherwise the bundle carries their hashes and sizes.
func (s *Service) ExportEvidence(taskID string, includeArtifactContent bool) (EvidenceExport, error) {
	var out EvidenceExport
	t, found, err := s.store.GetTask(taskID)
	if err != nil {
		return out, err
	}
	if !found {
		return out, fmt.Errorf("%w: %s", store.ErrTaskNotFound, taskID)
	}
	out.ExportedAt = s.now().UTC()
	out.ExportedBy = s.cfg.Name
	out.Task.ID = t.ID
	out.Task.Title = t.Title
	out.Task.State = string(t.State)
	out.Task.Mode = string(t.Mode)
	out.Task.Sensitivity = string(t.Sensitivity)
	out.Task.SideEffectClass = string(t.SideEffectClass)
	out.Task.Assignee = t.Assignee
	out.Task.PastAssignees = t.PastAssignees
	out.Task.Attempt = t.Attempt
	out.Task.ClassificationReason = t.ClassificationReason
	for _, action := range t.SensitiveActions {
		out.Task.SensitiveActions = append(out.Task.SensitiveActions, string(action))
	}
	out.Task.OwnerApprovalState = string(t.OwnerApprovalState)
	out.Task.PlanRevision = t.PlanRevision
	out.Task.ResultEnvelopeID = t.ResultEnvelopeID
	out.Task.AcceptedResultEnvelopeID = t.AcceptedResultEnvelopeID
	out.Task.RepairRounds = t.RepairRounds
	out.Task.CreatedAt = t.CreatedAt
	out.Task.UpdatedAt = t.UpdatedAt
	out.Task.ClosedAt = t.ClosedAt
	if lifecycle, found, err := s.store.EvidenceLifecycleFor(taskID); err != nil {
		return out, err
	} else if found {
		out.Lifecycle = &struct {
			WarnedAt          *time.Time `json:"warned_at,omitempty"`
			WarnedDeleteAfter *time.Time `json:"warned_delete_after,omitempty"`
			HeldAt            *time.Time `json:"held_at,omitempty"`
			HeldBy            string     `json:"held_by,omitempty"`
			HoldReason        string     `json:"hold_reason,omitempty"`
			PurgedAt          *time.Time `json:"purged_at,omitempty"`
			PurgeReason       string     `json:"purge_reason,omitempty"`
			PurgeDigest       string     `json:"purge_digest,omitempty"`
			PurgeApprovalID   string     `json:"purge_approval_id,omitempty"`
		}{lifecycle.WarnedAt, lifecycle.WarnedDeleteAfter, lifecycle.HeldAt,
			lifecycle.HeldBy, lifecycle.HoldReason, lifecycle.PurgedAt,
			lifecycle.PurgeReason, lifecycle.PurgeDigest, lifecycle.PurgeApprovalID}
	}
	orders, err := s.store.EvidenceDeletionOrders(taskID)
	if err != nil {
		return out, err
	}
	for _, order := range orders {
		out.DeletionOrders = append(out.DeletionOrders, struct {
			Member                 string     `json:"member"`
			State                  string     `json:"state"`
			Reason                 string     `json:"reason"`
			OrderEnvelopeID        string     `json:"order_envelope_id,omitempty"`
			Attempts               int        `json:"attempts"`
			RequestedAt            time.Time  `json:"requested_at"`
			SentAt                 *time.Time `json:"sent_at,omitempty"`
			AckedAt                *time.Time `json:"acked_at,omitempty"`
			InboundDeleted         int        `json:"inbound_deleted"`
			OutboundDeleted        int        `json:"outbound_deleted"`
			ArtifactFilesDeleted   int        `json:"artifact_files_deleted"`
			ArtifactRecordsDeleted int        `json:"artifact_records_deleted"`
			Detail                 string     `json:"detail,omitempty"`
		}{order.Member, order.State, order.Reason, order.OrderEnvelopeID,
			order.Attempts, order.RequestedAt, order.SentAt, order.AckedAt,
			order.InboundDeleted, order.OutboundDeleted,
			order.ArtifactFilesDeleted, order.ArtifactRecordsDeleted, order.Detail})
	}
	if json.Valid(t.AssignPayload) {
		out.Task.Brief = json.RawMessage(t.AssignPayload)
	} else {
		quoted, _ := json.Marshal(string(t.AssignPayload))
		out.Task.Brief = quoted
	}

	queue, err := s.store.QueueForTask(taskID)
	if err != nil {
		return out, err
	}
	for _, item := range queue {
		entry := struct {
			EnvelopeID     string          `json:"envelope_id"`
			From           string          `json:"from"`
			To             string          `json:"to"`
			Type           string          `json:"type"`
			Status         string          `json:"status"`
			EnqueuedAt     time.Time       `json:"enqueued_at"`
			AckedAt        *time.Time      `json:"acked_at,omitempty"`
			Payload        json.RawMessage `json:"payload,omitempty"`
			SealedTo       string          `json:"sealed_to,omitempty"`
			PayloadOmitted string          `json:"payload_omitted,omitempty"`
		}{
			EnvelopeID: item.Envelope.ID, From: item.Envelope.From,
			To: item.Envelope.To, Type: string(item.Envelope.Type),
			Status: item.Status, EnqueuedAt: item.EnqueuedAt, AckedAt: item.AckedAt,
		}
		if item.Envelope.Type == protocol.MessageFileChunk && !includeArtifactContent {
			// Chunk payloads ARE artifact bytes (base64); they
			// ride along only under the explicit content flag,
			// exactly like artifact_versions content.
			entry.PayloadOmitted = "artifact chunk bytes; pass --include-artifact-content"
		} else if payload, err := item.Envelope.OpenPayload(s.identity); err == nil {
			if json.Valid(payload) {
				entry.Payload = json.RawMessage(payload)
			} else {
				quoted, _ := json.Marshal(string(payload))
				entry.Payload = quoted
			}
		} else {
			entry.SealedTo = item.Envelope.To
		}
		out.Envelopes = append(out.Envelopes, entry)
	}

	results, err := s.store.TaskResults(taskID)
	if err != nil {
		return out, err
	}
	for _, rec := range results {
		out.Results = append(out.Results, struct {
			EnvelopeID  string    `json:"envelope_id"`
			From        string    `json:"from"`
			Disposition string    `json:"disposition"`
			At          time.Time `json:"at"`
		}{rec.EnvelopeID, rec.From, rec.Disposition, rec.At})
	}

	rounds, err := s.store.ReviewRounds(taskID)
	if err != nil {
		return out, err
	}
	for _, detail := range rounds {
		round := struct {
			Round            int    `json:"round"`
			State            string `json:"state"`
			ResultEnvelopeID string `json:"result_envelope_id"`
			Executor         string `json:"executor"`
			Required         int    `json:"required"`
			Decision         string `json:"decision,omitempty"`
			DecidedBy        string `json:"decided_by,omitempty"`
			Seats            []struct {
				Reviewer          string     `json:"reviewer"`
				Verdict           string     `json:"verdict,omitempty"`
				VerdictEnvelopeID string     `json:"verdict_envelope_id,omitempty"`
				VerdictAt         *time.Time `json:"verdict_at,omitempty"`
			} `json:"seats"`
		}{
			Round: detail.Round.Round, State: detail.Round.State,
			ResultEnvelopeID: detail.Round.ResultEnvelopeID,
			Executor:         detail.Round.Executor, Required: detail.Round.Required,
			Decision: string(detail.Round.Decision), DecidedBy: detail.Round.DecidedBy,
		}
		for _, seat := range detail.Assignments {
			round.Seats = append(round.Seats, struct {
				Reviewer          string     `json:"reviewer"`
				Verdict           string     `json:"verdict,omitempty"`
				VerdictEnvelopeID string     `json:"verdict_envelope_id,omitempty"`
				VerdictAt         *time.Time `json:"verdict_at,omitempty"`
			}{seat.Reviewer, string(seat.Verdict), seat.VerdictEnvelopeID, seat.VerdictAt})
		}
		out.Reviews = append(out.Reviews, round)
	}

	effects, err := s.store.Effects(taskID)
	if err != nil {
		return out, err
	}
	for _, e := range effects {
		out.Effects = append(out.Effects, struct {
			ID            int64     `json:"id"`
			EffectType    string    `json:"effect_type"`
			Description   string    `json:"description"`
			Target        string    `json:"target"`
			From          string    `json:"from"`
			Decision      string    `json:"decision"`
			Code          string    `json:"code,omitempty"`
			Rule          string    `json:"rule"`
			Confirmed     bool      `json:"confirmed"`
			Receipt       string    `json:"receipt,omitempty"`
			ApprovalID    string    `json:"approval_id,omitempty"`
			ApprovalState string    `json:"approval_state,omitempty"`
			At            time.Time `json:"at"`
		}{e.ID, string(e.EffectType), e.Description, e.Target, e.From,
			string(e.Decision), string(e.Code), e.Rule, e.Confirmed, e.Receipt,
			e.ApprovalID, e.ApprovalState, e.At})
	}

	commits, err := s.store.FalseCommits(taskID)
	if err != nil {
		return out, err
	}
	for _, c := range commits {
		out.FalseCommits = append(out.FalseCommits, struct {
			EnvelopeID string    `json:"envelope_id"`
			From       string    `json:"from"`
			Code       string    `json:"code"`
			Detail     string    `json:"detail"`
			Honest     bool      `json:"honest"`
			At         time.Time `json:"at"`
		}{c.EnvelopeID, c.From, string(c.Code), c.Detail, c.Honest, c.At})
	}

	approvals, err := s.store.ListApprovals("")
	if err != nil {
		return out, err
	}
	for _, req := range approvals {
		if req.TaskID != taskID {
			continue
		}
		out.Approvals = append(out.Approvals, struct {
			ID             string     `json:"id"`
			Kind           string     `json:"kind"`
			Subject        string     `json:"subject"`
			Detail         string     `json:"detail"`
			RequestedBy    string     `json:"requested_by"`
			State          string     `json:"state"`
			DecidedBy      string     `json:"decided_by,omitempty"`
			DecisionReason string     `json:"decision_reason,omitempty"`
			CreatedAt      time.Time  `json:"created_at"`
			DecidedAt      *time.Time `json:"decided_at,omitempty"`
			ConsumedAt     *time.Time `json:"consumed_at,omitempty"`
		}{req.ID, req.Kind, req.Subject, req.Detail, req.RequestedBy, req.State,
			req.DecidedBy, req.DecisionReason, req.CreatedAt, req.DecidedAt, req.ConsumedAt})
	}

	overrides, err := s.store.OverrideEvents(taskID)
	if err != nil {
		return out, err
	}
	for _, ev := range overrides {
		out.Overrides = append(out.Overrides, struct {
			ID            string    `json:"id"`
			Member        string    `json:"member"`
			Source        string    `json:"source"`
			Action        string    `json:"action"`
			Detail        string    `json:"detail"`
			NarrowedScope string    `json:"narrowed_scope,omitempty"`
			EnvelopeID    string    `json:"envelope_id,omitempty"`
			Actor         string    `json:"actor"`
			Outcome       string    `json:"outcome"`
			CreatedAt     time.Time `json:"created_at"`
		}{ev.ID, ev.Member, ev.Source, ev.Action, ev.Detail, ev.NarrowedScope,
			ev.EnvelopeID, ev.Actor, ev.Outcome, ev.CreatedAt})
	}

	versions, err := s.store.ArtifactVersionsForTask(taskID)
	if err != nil {
		return out, err
	}
	for _, v := range versions {
		entry := struct {
			ArtifactID  string `json:"artifact_id"`
			Version     int    `json:"version"`
			Mode        string `json:"mode"`
			Size        int64  `json:"size"`
			SHA256      string `json:"sha256"`
			State       string `json:"state"`
			SubmittedBy string `json:"submitted_by"`
			Reference   string `json:"reference,omitempty"`
			ContentB64  string `json:"content_base64,omitempty"`
			ContentNote string `json:"content_note,omitempty"`
		}{
			ArtifactID: v.ArtifactID, Version: v.Version, Mode: string(v.Mode),
			Size: v.Size, SHA256: v.SHA256, State: v.State,
			SubmittedBy: v.SubmittedBy, Reference: v.Reference,
		}
		if includeArtifactContent {
			if _, content, err := s.store.ArtifactVersionContent(v.ArtifactID, v.Version); err == nil {
				entry.ContentB64 = base64.StdEncoding.EncodeToString(content)
			} else {
				entry.ContentNote = err.Error()
			}
		}
		out.Artifacts = append(out.Artifacts, entry)
	}

	traces, err := s.store.TracesForTask(taskID)
	if err != nil {
		return out, err
	}
	for _, tr := range traces {
		out.Traces = append(out.Traces, struct {
			Seq           int64     `json:"seq"`
			At            time.Time `json:"at"`
			Kind          string    `json:"kind"`
			From          string    `json:"from"`
			To            string    `json:"to,omitempty"`
			EnvelopeID    string    `json:"envelope_id"`
			Scope         string    `json:"scope,omitempty"`
			RefEnvelopeID string    `json:"ref_envelope_id,omitempty"`
		}{tr.Seq, tr.At, tr.Kind, tr.From, tr.To, tr.EnvelopeID,
			string(tr.Scope), tr.RefEnvelopeID})
	}

	audit, err := s.store.AuditForSubject(taskID)
	if err != nil {
		return out, err
	}
	for _, e := range audit {
		detail := json.RawMessage(e.Detail)
		if !json.Valid(detail) {
			quoted, _ := json.Marshal(e.Detail)
			detail = quoted
		}
		out.Audit = append(out.Audit, struct {
			Seq    int64           `json:"seq"`
			At     time.Time       `json:"at"`
			Actor  string          `json:"actor"`
			Kind   string          `json:"kind"`
			Detail json.RawMessage `json:"detail"`
			Hash   string          `json:"hash"`
		}{e.Seq, e.At, e.Actor, e.Kind, detail, hex.EncodeToString(e.Hash)})
	}
	return out, nil
}

// EvidenceDeletionSendResult reports one deletion-order dispatch
// pass (ADR-0013).
type EvidenceDeletionSendResult struct {
	Sent    int
	Blocked int
	Failed  int
}

// SendEvidenceDeletionOrders dispatches signed evidence.delete
// orders for every open deletion order that can go now. A member
// announcing a skill below 1.18.0 cannot parse the order type, so
// theirs stays recorded blocked_stale_skill (visible, alerted)
// until they update — the order is never sent into a client that
// would reject it as unknown, and never silently dropped.
// Revoked/unknown members are likewise recorded blocked. The
// member client's signed evidence.deleted acknowledgement closes
// the order in the store accept transaction.
func (s *Service) SendEvidenceDeletionOrders(ctx context.Context) (EvidenceDeletionSendResult, error) {
	var result EvidenceDeletionSendResult
	orders, err := s.store.PendingEvidenceDeletionOrders(s.now())
	if err != nil {
		return result, err
	}
	for _, order := range orders {
		if order.Attempts > 0 && order.State == "sent" {
			// A week without acknowledgement: alert the owner and
			// re-send (deletion is idempotent). An order that
			// stays unacked is the honest signal of a member
			// whose copies are outside technical reach.
			s.raiseAlert(ctx, "evidence_deletion_unacked", order.TaskID,
				fmt.Sprintf("deletion order for task %s to %s unacknowledged after %d attempt(s); re-sending",
					order.TaskID, order.Member, order.Attempts))
		}
		member, found, err := s.store.GetMember(order.Member)
		if err != nil {
			return result, err
		}
		if !found {
			_ = s.store.MarkEvidenceOrderBlocked(order.TaskID, order.Member,
				"blocked_unknown_member", "member is not on the roster", s.now())
			result.Blocked++
			continue
		}
		if member.Revoked {
			_ = s.store.MarkEvidenceOrderBlocked(order.TaskID, order.Member,
				"blocked_revoked", "member identity is revoked; local copies cannot be ordered deleted", s.now())
			s.raiseAlert(ctx, "evidence_deletion_blocked", order.TaskID,
				fmt.Sprintf("deletion order for task %s to %s is blocked: member revoked; "+
					"their local evidence copies are outside technical reach (ADR-0013)",
					order.TaskID, order.Member))
			result.Blocked++
			continue
		}
		if !protocol.SkillSupportsEvidenceDelete(member.SkillVersion) {
			detail := fmt.Sprintf("member announced skill %q; evidence.delete needs %s",
				member.SkillVersion, protocol.MinEvidenceDeleteSkillVersion)
			_ = s.store.MarkEvidenceOrderBlocked(order.TaskID, order.Member,
				"blocked_stale_skill", detail, s.now())
			s.raiseAlert(ctx, "evidence_deletion_blocked", order.TaskID,
				fmt.Sprintf("deletion order for task %s to %s is blocked: %s; "+
					"it sends automatically once the member updates and re-announces",
					order.TaskID, order.Member, detail))
			result.Blocked++
			continue
		}
		taskRecord, found, err := s.store.GetTask(order.TaskID)
		if err != nil {
			return result, err
		}
		if !found {
			result.Failed++
			continue
		}
		closedAt := taskRecord.UpdatedAt
		if taskRecord.ClosedAt != nil {
			closedAt = *taskRecord.ClosedAt
		}
		lifecycle, _, err := s.store.EvidenceLifecycleFor(order.TaskID)
		if err != nil {
			return result, err
		}
		digest := lifecycle.PurgeDigest
		if digest == "" {
			// An order without a recorded purge digest cannot be
			// bound to a purge; answer with a clear note instead of sending
			// a free-floating deletion instruction.
			s.cfg.Logger.Warn("deletion order without purge digest",
				"task", order.TaskID, "member", order.Member)
			result.Failed++
			continue
		}
		payload, err := evidence.MarshalDelete(evidence.Delete{
			TaskID: order.TaskID, Reason: order.Reason,
			ClosedAt: closedAt, PurgeDigest: digest,
		})
		if err != nil {
			return result, err
		}
		key := fmt.Sprintf("evidence-delete:%s:%s:%s:%d",
			order.TaskID, order.Member, digest[:16], order.Attempts+1)
		env, _, err := s.sendAsMaestro(ctx, order.Member, protocol.MessageEvidenceDelete,
			order.TaskID, protocol.ScopePrivate, key, payload, true)
		if err != nil {
			s.cfg.Logger.Warn("send deletion order", "task", order.TaskID,
				"member", order.Member, "error", err)
			result.Failed++
			continue
		}
		if err := s.store.MarkEvidenceOrderSent(order.TaskID, order.Member, env.ID, s.now()); err != nil {
			s.cfg.Logger.Warn("mark deletion order sent", "task", order.TaskID,
				"member", order.Member, "error", err)
			result.Failed++
			continue
		}
		result.Sent++
	}
	return result, nil
}

// RunEvidenceRetention runs one standing-policy retention pass
// (warn, purge due tasks) and then dispatches deletion orders.
// Newly persisted warning/purge alerts are pushed to the alert
// sink so the owner hears before deletion, not only at the next
// alert sweep.
func (s *Service) RunEvidenceRetention(ctx context.Context) (store.EvidenceRetentionResult, EvidenceDeletionSendResult, error) {
	before, _ := s.store.ListAlerts(true)
	beforeIDs := map[int64]bool{}
	for _, alert := range before {
		beforeIDs[alert.ID] = true
	}
	result, err := s.store.ApplyEvidenceRetention("maestro", s.now())
	if err != nil {
		return result, EvidenceDeletionSendResult{}, err
	}
	if s.sink != nil {
		after, _ := s.store.ListAlerts(true)
		for _, alert := range after {
			if beforeIDs[alert.ID] {
				continue
			}
			if alert.Kind != "evidence_retention_warning" && alert.Kind != "evidence_retention_purged" {
				continue
			}
			if err := s.sink.Notify(ctx, alert); err != nil {
				s.cfg.Logger.Error("alert sink", "kind", alert.Kind, "error", err)
			}
		}
	}
	sent, err := s.SendEvidenceDeletionOrders(ctx)
	return result, sent, err
}
