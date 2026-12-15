package maestro

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// Owner gates and intervention service (Task 9, ADR-0006).
// Sensitive work waits at a recorded owner gate: no assign
// envelope, no dispatch, no review dispatch until the owner
// approves on record — even while the owner sleeps. Normal/large
// work proceeds unattended. Direct owner intervention reported by
// a member alerts the maestro immediately (persisted + sink) and
// stops conflicting work in the record; a relayed owner.override
// is recorded before it is sent and may only pause, narrow, or
// note to the maestro.

func approvalAlertKind(approvalID string) string {
	return "owner_approval_needed:" + approvalID
}

// alertApprovalNeeded raises the persisted owner-gate alert for a
// pending request. The kind carries the approval ID so distinct
// gates never dedup against each other.
func (s *Service) alertApprovalNeeded(ctx context.Context, t store.Task) {
	if t.OwnerApprovalID == "" {
		return
	}
	member := t.Assignee
	contract, _ := store.EffectiveContract(t)
	effects := make([]string, len(contract.AllowedEffects))
	for i, effect := range contract.AllowedEffects {
		effects[i] = string(effect)
	}
	detail := fmt.Sprintf(
		"task %s (%s, %s) waits for owner approval %s before execution; sensitive actions [%s]; allowed effects [%s]; classification: %s. Approve or reject with owner-approve/owner-reject %s.",
		t.ID, t.Title, t.Sensitivity, t.OwnerApprovalID,
		strings.Join(sensitiveNames(t.SensitiveActions), ", "),
		strings.Join(effects, ", "),
		t.ClassificationReason, t.OwnerApprovalID)
	if member == "" {
		member = t.ID
	}
	s.raiseAlert(ctx, approvalAlertKind(t.OwnerApprovalID), member, detail)
}

func sensitiveNames(actions []task.SensitiveAction) []string {
	names := make([]string, len(actions))
	for i, a := range actions {
		names[i] = string(a)
	}
	return names
}

// DecideOwnerApproval records the owner's decision (actor owner;
// the maestro never approves its own gate) and runs the release
// side effects: approved work is sent/dispatched/resumed/notified
// according to where it was parked; rejected work is cancelled
// and the assignee told to stop.
func (s *Service) DecideOwnerApproval(ctx context.Context, approvalID string, approve bool, reason string) (store.ApprovalRequest, store.Task, error) {
	req, t, err := s.store.DecideOwnerApproval(approvalID, approve, "owner", reason, s.now())
	if err != nil {
		return req, t, err
	}
	_, _ = s.store.ClearAlerts(approvalAlertKind(approvalID), t.Assignee, s.now())
	_, _ = s.store.ClearAlerts(approvalAlertKind(approvalID), t.ID, s.now())
	if req.Kind == store.ApprovalKindEffect {
		// Per-effect decision (ADR-0009 phase 3): clear the
		// needs-approval alert and tell the member — approved
		// means re-propose the same effect key to receive the
		// allow; rejected means stop (effect_owner_rejected).
		// The task itself is untouched either way.
		var key struct {
			EffectID       int64  `json:"effect_id"`
			IdempotencyKey string `json:"idempotency_key"`
			Member         string `json:"member"`
		}
		_ = json.Unmarshal([]byte(req.ActionKey), &key)
		_, _ = s.store.ClearAlerts(
			fmt.Sprintf("effect_needs_approval:%d", key.EffectID), key.Member, s.now())
		if key.Member != "" {
			detail := fmt.Sprintf(
				"owner rejected effect %d on task %s (%s); stop — do not execute it (effect_owner_rejected)",
				key.EffectID, req.TaskID, reason)
			kind := "effect_owner_rejected"
			if approve {
				detail = fmt.Sprintf(
					"owner approved effect %d on task %s once; re-propose it with the same idempotency key %s to receive the allow, execute, then confirm",
					key.EffectID, req.TaskID, key.IdempotencyKey)
				kind = "effect_owner_approved"
			}
			s.notifyMember(ctx, key.Member, kind, req.TaskID, detail,
				"effect-notice:owner-decision:"+approvalID)
		}
		return req, t, nil
	}
	if req.Kind != store.ApprovalKindTaskSensitive || t.ID == "" {
		return req, t, nil
	}
	if approve {
		s.afterGateRelease(ctx, t)
		if refreshed, found, err := s.store.GetTask(t.ID); err == nil && found {
			t = refreshed
		}
	} else if t.Assignee != "" {
		detail := fmt.Sprintf("task %s was rejected by the owner (%s); stop work on it", t.ID, reason)
		if t.State == store.TaskOutcomeUnknown {
			detail = fmt.Sprintf("task %s: owner rejected the gate (%s); the task is not cancelled — its never-auto-retry fate is still unresolved, do not retry it", t.ID, reason)
		}
		s.notifyMember(ctx, t.Assignee, "owner_rejected", t.ID, detail,
			"task-notice:owner-rejected:"+approvalID)
	}
	// A rejected gate cancels the step task: its project
	// dependents block visibly instead of waiting in silence.
	s.reconcileProjectForTask(ctx, t.ID)
	return req, t, nil
}

// afterGateRelease moves approved/lowered/resumed work forward
// from wherever it was parked.
func (s *Service) afterGateRelease(ctx context.Context, t store.Task) {
	switch t.State {
	case store.TaskAssigned:
		if err := s.sendAssign(ctx, t); err != nil {
			s.cfg.Logger.Warn("send assign after owner approval", "task", t.ID, "error", err)
			s.raiseAlert(ctx, "task_assign_send_failed", t.Assignee,
				fmt.Sprintf("task %s approved by owner but assign envelope failed: %v", t.ID, err))
		} else if t.Assignee != "" {
			// Explicit resume: a member told to stop at the gate
			// is told to proceed, not left to infer it from a
			// re-sent assign for the same attempt.
			s.notifyMember(ctx, t.Assignee, "owner_approved_resume", t.ID,
				fmt.Sprintf("task %s: owner approval recorded; resume work under plan revision %d", t.ID, t.PlanRevision),
				fmt.Sprintf("task-notice:owner-approved:%s:%s:%d:%d", t.ID, t.OwnerApprovalID, t.Attempt, t.PlanRevision))
		}
	case store.TaskAvailable:
		if _, err := s.DispatchAvailable(ctx); err != nil {
			s.cfg.Logger.Warn("dispatch after owner approval", "task", t.ID, "error", err)
		}
	case store.TaskRunning, store.TaskRepair:
		s.notifyMember(ctx, t.Assignee, "owner_approved_resume", t.ID,
			fmt.Sprintf("task %s: owner approval recorded; resume work under plan revision %d", t.ID, t.PlanRevision),
			fmt.Sprintf("task-notice:owner-approved:%s:%d:%d", t.ID, t.Attempt, t.PlanRevision))
	case store.TaskAwaitingReview:
		if _, err := s.DispatchReview(ctx, t.ID, nil, ""); err != nil {
			s.cfg.Logger.Warn("review dispatch after owner approval", "task", t.ID, "error", err)
		}
	case store.TaskAwaitingTieBreak:
		s.raiseAlert(ctx, "review_tie_break", t.Assignee,
			fmt.Sprintf("task %s (%s) split verdicts; maestro tie-break needed (review-decide)", t.ID, t.Title))
	case store.TaskEscalatedOwner:
		s.raiseAlert(ctx, "review_escalated_owner", t.Assignee,
			fmt.Sprintf("task %s (%s) awaits the owner's review decision (review-decide --actor owner)", t.ID, t.Title))
	case store.TaskAwaitingAssignment:
		s.raiseAlert(ctx, "task_awaiting_assignment", "",
			fmt.Sprintf("task %s (%s) approved by owner and awaiting assignment; reassign it to proceed", t.ID, t.Title))
	case store.TaskPausedOwner:
		// Approval released the gate, not the stop.
		s.raiseAlert(ctx, "owner_pause_stands", t.Assignee,
			fmt.Sprintf("task %s approved by owner but still paused by %s intervention; resume explicitly when appropriate",
				t.ID, t.PauseSource))
	}
}

// RelayOwnerOverride records a relayed owner claim and sends the
// sealed owner.override to the member. The record (pause/narrow
// applied, event logged) commits before the envelope moves, and
// the envelope ID is bound to the record, so an unrecorded
// override is not accepted at Submit. Relayed claims may only pause,
// narrow, or note to the maestro — never approve sensitive work, widen,
// lower, or resume a direct stop.
func (s *Service) RelayOwnerOverride(ctx context.Context, taskID, member, action, detail, narrowedScope string) (store.Task, store.OverrideEvent, error) {
	t, found, err := s.store.GetTask(taskID)
	if err != nil {
		return store.Task{}, store.OverrideEvent{}, err
	}
	if !found {
		return store.Task{}, store.OverrideEvent{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, taskID)
	}
	if member == "" {
		member = t.Assignee
	}
	payload, err := json.Marshal(task.OwnerOverride{
		Action: task.OverrideAction(action), Detail: detail, NarrowedScope: narrowedScope,
	})
	if err != nil {
		return store.Task{}, store.OverrideEvent{}, err
	}
	if _, err := task.ParseOwnerOverride(payload); err != nil {
		return store.Task{}, store.OverrideEvent{}, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
	}
	eventID := "ovr-" + randomHex(8)
	idempotencyKey := "owner-override:" + eventID
	envelopeID := ""
	if member != "" {
		envelopeID = s.identity.IdempotencyEnvelopeID(member,
			protocol.MessageOwnerOverride, taskID, protocol.ScopePairwise,
			idempotencyKey, payload)
	}
	updated, event, err := s.store.ApplyRelayedOverride(taskID, member, action,
		detail, narrowedScope, eventID, envelopeID, s.now())
	if err != nil {
		return store.Task{}, store.OverrideEvent{}, err
	}
	s.raiseAlert(ctx, "owner_override_relayed:"+eventID, member,
		fmt.Sprintf("relayed owner override on task %s (%s): %s — %s (outcome %s)",
			taskID, updated.Title, action, detail, event.Outcome))
	if member == "" {
		return updated, event, nil // recorded; nobody to notify yet
	}
	if _, _, err := s.sendAsMaestro(ctx, member, protocol.MessageOwnerOverride,
		taskID, protocol.ScopePairwise, idempotencyKey, payload, true); err != nil {
		return updated, event, err
	}
	return updated, event, nil
}

// ResumeOwnerPause releases an owner-intervention pause. Actor
// maestro may resume only a relayed pause with no pending gate;
// actor owner may resume any pause (still not past a pending
// sensitive gate — approval is separate). A narrowing recorded
// during the pause re-assigns under the new plan revision.
func (s *Service) ResumeOwnerPause(ctx context.Context, taskID, actor, reason string) (store.Task, error) {
	before, found, err := s.store.GetTask(taskID)
	if err != nil {
		return store.Task{}, err
	}
	if !found {
		return store.Task{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, taskID)
	}
	updated, err := s.store.ResumeOwnerPause(taskID, actor, reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	if updated.State == store.TaskAssigned && before.NarrowedScope != "" {
		if err := s.sendAssignScoped(ctx, updated, before.NarrowedScope); err != nil {
			return updated, err
		}
	} else {
		s.afterGateRelease(ctx, updated)
	}
	if refreshed, found, err := s.store.GetTask(taskID); err == nil && found {
		updated = refreshed
	}
	return updated, nil
}

// LowerSensitivity records the owner's lowering (only the owner
// lowers; listed sensitive actions cannot be lowered away) and
// releases the work.
func (s *Service) LowerSensitivity(ctx context.Context, taskID string, target task.Sensitivity, reason string) (store.Task, error) {
	before, _, _ := s.store.GetTask(taskID)
	updated, err := s.store.LowerSensitivity(taskID, target, "owner", reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	if before.OwnerApprovalID != "" {
		_, _ = s.store.ClearAlerts(approvalAlertKind(before.OwnerApprovalID), before.Assignee, s.now())
		_, _ = s.store.ClearAlerts(approvalAlertKind(before.OwnerApprovalID), before.ID, s.now())
	}
	s.afterGateRelease(ctx, updated)
	if refreshed, found, err := s.store.GetTask(taskID); err == nil && found {
		updated = refreshed
	}
	return updated, nil
}

// afterOwnerOutcome surfaces owner-gate envelope outcomes: direct
// intervention alerts the maestro immediately, approval requests
// and raises alert the gate and tell the member to wait/stop.
func (s *Service) afterOwnerOutcome(ctx context.Context, env protocol.Envelope, outcome *store.TaskOutcome) {
	t := outcome.Task
	switch outcome.Kind {
	case "owner_direct":
		s.raiseAlert(ctx, "owner_override_direct:"+env.ID, s.canonical(env.From),
			fmt.Sprintf("direct owner intervention reported by %s on task %s (%s): state %s, decline %q — recorded; conflicting work stopped in the record",
				env.From, env.TaskID, t.Title, t.State, outcome.Decline))
		if outcome.ApprovalID != "" {
			_, _ = s.store.ClearAlerts(approvalAlertKind(outcome.ApprovalID), t.Assignee, s.now())
			_, _ = s.store.ClearAlerts(approvalAlertKind(outcome.ApprovalID), t.ID, s.now())
		}
		switch t.State {
		case store.TaskAssigned:
			if err := s.sendAssign(ctx, t); err != nil {
				s.cfg.Logger.Warn("send assign after direct resume", "task", t.ID, "error", err)
			}
		case store.TaskAvailable:
			if _, err := s.DispatchAvailable(ctx); err != nil {
				s.cfg.Logger.Warn("dispatch after direct intervention", "error", err)
			}
		case store.TaskAwaitingReview:
			if _, err := s.DispatchReview(ctx, t.ID, nil, ""); err != nil {
				s.cfg.Logger.Warn("review dispatch after direct intervention", "task", t.ID, "error", err)
			}
		case store.TaskCancelled:
			s.reconcileProjectForTask(ctx, t.ID)
			if t.Assignee != "" && t.Assignee != env.From {
				s.notifyMember(ctx, t.Assignee, "owner_cancelled", t.ID,
					fmt.Sprintf("task %s was cancelled by direct owner intervention; stop work on it", t.ID),
					"task-notice:owner-cancelled:"+env.ID)
			}
		}
	case "owner_approval", "sensitivity_raise":
		if t.OwnerApprovalState != task.OwnerApprovalPending {
			// Re-raise of already-approved actions: no gate
			// reopened, work continues, nobody is told to stop.
			return
		}
		s.alertApprovalNeeded(ctx, t)
		if t.Assignee != "" {
			kind := "owner_approval_wait"
			detail := fmt.Sprintf("task %s is parked at the owner gate (approval %s); do not execute the sensitive action until owner approval is recorded",
				t.ID, t.OwnerApprovalID)
			if outcome.Kind == "sensitivity_raise" {
				kind = "sensitivity_raised_stop"
				detail = fmt.Sprintf("task %s was raised to sensitive and parked at the owner gate (approval %s); stop work until owner approval is recorded",
					t.ID, t.OwnerApprovalID)
			}
			s.notifyMember(ctx, t.Assignee, kind, t.ID, detail,
				"task-notice:"+env.ID+":"+kind)
		}
	}
}
