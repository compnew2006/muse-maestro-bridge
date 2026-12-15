package maestro

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

func randomHex(bytes int) string {
	raw := make([]byte, bytes)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand failure is fatal for ID generation; a
		// timestamp fallback would silently weaken uniqueness.
		panic(err)
	}
	return hex.EncodeToString(raw)
}

// AssignTaskParams is one maestro assignment. Member set means a
// named assignment (the default); Member empty puts the task in
// the available queue for dispatch to the first eligible available
// candidate. TaskID may be empty (generated) or caller-chosen for
// retry safety: the same ID with the same brief returns the
// existing task, the same ID with different work is a conflict.
type AssignTaskParams struct {
	TaskID     string
	Member     string
	Candidates []string
	Assign     task.Assign
}

// AssignTask records the assignment durably, then sends the sealed
// task.assign envelope (named) or dispatches from the available
// queue. The record precedes the envelope: a crash between them
// leaves an assigned task whose envelope a retry re-sends
// idempotently, never work nobody recorded. Sensitive work (or a
// listed sensitive action) parks at the owner gate instead: no
// envelope and no dispatch until recorded owner approval, even
// while the owner sleeps; the gate alerts immediately.
func (s *Service) AssignTask(ctx context.Context, params AssignTaskParams) (store.Task, error) {
	mode := task.ModeAvailable
	if params.Member != "" {
		mode = task.ModeNamed
	}
	if params.Assign.AssignmentMode != "" && params.Assign.AssignmentMode != mode {
		return store.Task{}, fmt.Errorf("maestro: assignment_mode %q does not match %s assignment",
			params.Assign.AssignmentMode, mode)
	}
	params.Assign.AssignmentMode = mode
	actions, err := task.NormalizeSensitiveActions(params.Assign.SensitiveActions)
	if err != nil {
		return store.Task{}, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
	}
	params.Assign.SensitiveActions = actions
	if len(actions) > 0 {
		params.Assign.Sensitivity = task.SensitivitySensitive
	}
	if params.Assign.PlanRevision < 1 {
		params.Assign.PlanRevision = 1
	}
	if params.Assign.Sensitivity == task.SensitivitySensitive {
		params.Assign.OwnerApproval = task.OwnerApprovalPending
	} else {
		params.Assign.OwnerApproval = task.OwnerApprovalNotRequired
	}
	taskID := params.TaskID
	if taskID == "" {
		taskID = "task-" + randomHex(8)
	}
	// Agent Contract Protocol (ADR-0008): no assignment goes out
	// without a contract. A caller-declared contract wins field
	// by field; omitted fields (or the whole contract) take the
	// deterministic default for this task id, so a retry of the
	// same brief reproduces the same payload.
	contract, err := task.FillContract(params.Assign.Contract, taskID)
	if err != nil {
		return store.Task{}, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
	}
	params.Assign.Contract = &contract
	if contract.HasSensitiveEffect() {
		// A contract declaring a sensitive effect parks at the
		// owner gate like a listed sensitive action (ADR-0009),
		// whatever sensitivity the caller declared.
		params.Assign.Sensitivity = task.SensitivitySensitive
		params.Assign.OwnerApproval = task.OwnerApprovalPending
	}
	payload, err := json.Marshal(params.Assign)
	if err != nil {
		return store.Task{}, err
	}
	if _, err := task.ParseAssign(payload); err != nil {
		return store.Task{}, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
	}
	var deadline *time.Time
	if params.Assign.Deadline != "" {
		parsed, err := time.Parse(time.RFC3339, params.Assign.Deadline)
		if err != nil {
			return store.Task{}, err
		}
		deadline = &parsed
	}
	if existing, found, err := s.store.GetTask(taskID); err != nil {
		return store.Task{}, err
	} else if found {
		if existing.Title != params.Assign.Title || existing.Mode != mode ||
			existing.Sensitivity != params.Assign.Sensitivity ||
			existing.SideEffectClass != params.Assign.SideEffectClass ||
			!sameAssignPayload(existing.AssignPayload, payload, taskID) ||
			(mode == task.ModeNamed && existing.Attempt == 1 && existing.Assignee != params.Member) {
			return store.Task{}, fmt.Errorf("maestro: task %s already exists with different work", taskID)
		}
		// Retry of the same assignment: re-offer the envelope
		// idempotently (or dispatch if still queued). A gated
		// task re-alerts the gate and sends nothing.
		if existing.State == store.TaskAwaitingOwnerApproval {
			s.alertApprovalNeeded(ctx, existing)
		} else if existing.State == store.TaskAssigned {
			if err := s.sendAssign(ctx, existing); err != nil {
				return existing, err
			}
		} else if existing.State == store.TaskAvailable {
			if _, err := s.DispatchAvailable(ctx); err != nil {
				return existing, err
			}
			existing, _, err = s.store.GetTask(taskID)
			if err != nil {
				return store.Task{}, err
			}
		}
		return existing, nil
	}
	created, err := s.store.CreateTask(store.CreateTaskParams{
		ID: taskID, Title: params.Assign.Title, Mode: mode,
		Assignee: params.Member, Candidates: params.Candidates,
		Sensitivity:          params.Assign.Sensitivity,
		ClassificationReason: params.Assign.ClassificationReason,
		SensitiveActions:     params.Assign.SensitiveActions,
		SideEffectClass:      params.Assign.SideEffectClass,
		AssignPayload:        payload, Deadline: deadline, Actor: s.cfg.Name,
	}, s.now())
	if err != nil {
		if errors.Is(err, store.ErrStaleSkill) && params.Member != "" {
			s.raiseAlert(ctx, "stale_skill", params.Member, fmt.Sprintf(
				"sensitive task %s blocked: member %s skill is stale, needs %s (signed update required)",
				taskID, params.Member, protocol.MinSensitiveSkillVersion))
		}
		if errors.Is(err, store.ErrQuotaExceeded) {
			s.raiseAlert(ctx, "quota_exceeded", params.Member, err.Error())
		}
		return store.Task{}, err
	}
	if created.State == store.TaskAwaitingOwnerApproval {
		s.alertApprovalNeeded(ctx, created)
		return created, nil
	}
	if mode == task.ModeNamed {
		if err := s.sendAssign(ctx, created); err != nil {
			return created, err
		}
		return created, nil
	}
	if _, err := s.DispatchAvailable(ctx); err != nil {
		return created, err
	}
	dispatched, _, err := s.store.GetTask(taskID)
	if err != nil {
		return store.Task{}, err
	}
	return dispatched, nil
}

// sameAssignPayload reports whether a stored assign payload and a
// retry's payload are the same brief. A legacy stored payload
// without a contract matches the retry that only adds the
// deterministic default contract (ADR-0008), and a stored
// contract from before allowed_effects existed matches the retry
// that only fills in the default effects (ADR-0009): upgrading
// the maestro must not turn an idempotent retry into a conflict.
// ParseAssign already normalizes the stored contract (filling
// default effects), so re-marshalling it is the comparison form.
func sameAssignPayload(stored, retry []byte, taskID string) bool {
	if bytes.Equal(stored, retry) {
		return true
	}
	assign, err := task.ParseAssign(stored)
	if err != nil {
		return false
	}
	if assign.Contract == nil {
		contract := task.DefaultContract(taskID)
		assign.Contract = &contract
	}
	filled, err := json.Marshal(assign)
	return err == nil && bytes.Equal(filled, retry)
}

// sendAssign seals and routes the assign envelope for the task's
// current attempt and plan revision. The payload is rebuilt from
// the task record so gate state, classification, and revision on
// the wire always match the record (the recorded approval state is
// carried as-is, never inferred approved from sensitivity; a
// narrowing resume carries the new revision). The idempotency key
// binds task+attempt+revision+content hash, so an identical retry
// never queues a second copy, while a reassignment, a narrowing, or
// a gate release that changed the brief/approval state (raise while
// assigned, then approval) is a new envelope the member actually
// receives instead of an idempotency clash with the original.
func (s *Service) sendAssign(ctx context.Context, t store.Task) error {
	return s.sendAssignScoped(ctx, t, "")
}

func (s *Service) sendAssignScoped(ctx context.Context, t store.Task, narrowedScope string) error {
	assign, err := task.ParseAssign(t.AssignPayload)
	if err != nil {
		// Legacy/minimal stored payload: rebuild a valid brief
		// from the record rather than sending an invalid one.
		assign = task.Assign{
			Title: t.Title, Goal: t.Title, ScopeOfWork: t.Title,
			Deliverable: t.Title, AssignmentMode: t.Mode,
			SideEffectClass: t.SideEffectClass,
		}
	}
	assign.Sensitivity = t.Sensitivity
	assign.ClassificationReason = t.ClassificationReason
	if assign.ClassificationReason == "" {
		assign.ClassificationReason = "classified by maestro"
	}
	assign.SensitiveActions = t.SensitiveActions
	if assign.SensitiveActions == nil {
		assign.SensitiveActions = []task.SensitiveAction{}
	}
	assign.OwnerApproval = t.OwnerApprovalState
	if t.Sensitivity == task.SensitivitySensitive {
		if assign.OwnerApproval != task.OwnerApprovalApproved &&
			assign.OwnerApproval != task.OwnerApprovalPending {
			// Sensitive work with no approval on record (legacy
			// row, mooted or rejected gate) says pending: the
			// assign claims no approval it cannot name, and the
			// client does not accept it at the gate.
			assign.OwnerApproval = task.OwnerApprovalPending
		}
	} else {
		assign.OwnerApproval = task.OwnerApprovalNotRequired
	}
	assign.PlanRevision = t.PlanRevision
	// The wire always carries the effective contract (ADR-0008):
	// the declared one, or the deterministic default a legacy
	// stored payload gates against.
	contract, _ := store.EffectiveContract(t)
	assign.Contract = &contract
	if narrowedScope != "" {
		assign.ScopeOfWork = narrowedScope
	}
	payload, err := json.Marshal(assign)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	_, _, err = s.sendAsMaestro(ctx, t.Assignee, protocol.MessageTaskAssign,
		t.ID, protocol.ScopePairwise,
		fmt.Sprintf("task-assign:%s:%d:%d:%x", t.ID, t.Attempt, t.PlanRevision, digest[:8]), payload, true)
	return err
}

// DispatchAvailable assigns queued available-queue tasks to the
// first eligible available member each, oldest first. A task with
// nobody available stays queued and raises a persisted alert
// (renotify-deduped) — waiting work is visible, never silent.
// Called on assignment, on heartbeat/announce, and when a result
// or decline frees a member.
func (s *Service) DispatchAvailable(ctx context.Context) (int, error) {
	queued, err := s.store.ListTasks(store.TaskAvailable)
	if err != nil {
		return 0, err
	}
	dispatched := 0
	for _, t := range queued {
		members, err := s.store.AvailableMembers(t, s.now(), s.cfg.TaskAvailableSeenWithin)
		if err != nil {
			return dispatched, err
		}
		if len(members) == 0 {
			s.raiseAlert(ctx, "task_unassigned", "",
				fmt.Sprintf("task %s (%s) waits in the available queue: no eligible member available",
					t.ID, t.Title))
			continue
		}
		assigned, changed, err := s.store.DispatchTask(t.ID, members[0], s.now())
		if err != nil {
			return dispatched, err
		}
		if !changed {
			continue
		}
		if err := s.sendAssign(ctx, assigned); err != nil {
			return dispatched, err
		}
		dispatched++
	}
	return dispatched, nil
}

// CheckStuck notes every task meeting the stuck definition
// (heartbeat + progress timeouts; see store.StuckCandidates) to
// the maestro with a persisted alert. Note to the maestro precedes any
// reassignment — ReassignTask does not accept a running task — and a
// running never-auto-retry task moves to outcome_unknown,
// blocking reassignment until ResolveOutcome.
//
// Presence adds one explicit rule (owner addition 2026-12-13): a
// member who is absent (unseen past the stale window, or revoked)
// while holding an assigned/running/repair task notes that
// task with reason member_absent even when progress is recent —
// absence with work in flight is surfaced, never silently
// reassigned. Reassignment happens only after this note to the maestro, by
// the maestro's recorded decision (task-reassign).
func (s *Service) CheckStuck(ctx context.Context) ([]store.Task, error) {
	candidates, err := s.store.StuckCandidates(s.now(),
		s.cfg.TaskAcceptTimeout, s.cfg.TaskProgressTimeout, s.cfg.TaskHeartbeatTimeout)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		seen[candidate.Task.ID] = true
	}
	presence, err := s.Presence()
	if err != nil {
		return nil, err
	}
	for _, row := range presence {
		if row.State != PresenceAbsent || row.Member.Name == s.cfg.Name {
			continue
		}
		for _, t := range row.RunningTasks {
			if seen[t.ID] {
				continue
			}
			switch t.State {
			case store.TaskAssigned, store.TaskRunning, store.TaskRepair:
				candidates = append(candidates, store.StuckCandidate{
					Task: t, Reason: "member_absent",
				})
				seen[t.ID] = true
			}
		}
	}
	var escalated []store.Task
	for _, candidate := range candidates {
		// A release update task stays acceptable until its
		// advertised accept deadline (ADR-0017): the generic
		// accept timeout must not move it to stuck first, or a
		// member accepting inside the promised window would be
		// refused. Past the deadline it goes stuck as usual and
		// the overdue alert escalates to the owner.
		if releaseUpdateAcceptWindowOpen(candidate.Task, s.now()) {
			continue
		}
		updated, changed, err := s.store.MarkStuck(candidate.Task.ID, candidate.Reason, s.now())
		if err != nil {
			return escalated, err
		}
		if !changed {
			continue
		}
		escalated = append(escalated, updated)
		kind := "task_stuck"
		detail := fmt.Sprintf("task %s (%s) assigned to %s is stuck (%s); noted to the maestro before any reassignment",
			updated.ID, updated.Title, updated.Assignee, candidate.Reason)
		if updated.State == store.TaskOutcomeUnknown {
			kind = "task_outcome_unknown"
			detail = fmt.Sprintf("task %s (%s) is never-auto-retry and %s vanished mid-flight (%s); reassignment blocked until the outcome is resolved",
				updated.ID, updated.Title, updated.Assignee, candidate.Reason)
		}
		s.raiseAlert(ctx, kind, updated.Assignee, detail)
		if updated.State == store.TaskOutcomeUnknown {
			s.alertApprovalNeeded(ctx, updated)
		}
	}
	return escalated, nil
}

// ReassignTask moves a task to another member after decline or
// stuck note to the maestro, sends the new assign envelope, and tells the
// previous assignee to stop (their later result is late: logged,
// never substituted).
func (s *Service) ReassignTask(ctx context.Context, taskID, member, reason string) (store.Task, error) {
	before, found, err := s.store.GetTask(taskID)
	if err != nil {
		return store.Task{}, err
	}
	if !found {
		return store.Task{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, taskID)
	}
	updated, err := s.store.ReassignTask(taskID, member, s.cfg.Name, reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	if err := s.sendAssign(ctx, updated); err != nil {
		return updated, err
	}
	if before.Assignee != "" && before.Assignee != member {
		s.notifyMember(ctx, before.Assignee, "task_reassigned", taskID,
			fmt.Sprintf("task %s was reassigned to %s (%s); stop work on it — a late result will be logged, not substituted",
				taskID, member, reason),
			fmt.Sprintf("task-notice:reassign:%s:%d", taskID, updated.Attempt))
	}
	_, _ = s.store.ClearAlerts("task_stuck", before.Assignee, s.now())
	s.reconcileProjectForTask(ctx, taskID)
	return updated, nil
}

// ResumeTask returns a stuck task to work after the maestro checks.
func (s *Service) ResumeTask(taskID, reason string) (store.Task, error) {
	updated, err := s.store.ResumeTask(taskID, s.cfg.Name, reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	_, _ = s.store.ClearAlerts("task_stuck", updated.Assignee, s.now())
	return updated, nil
}

// ResolveOutcome settles a never-auto-retry unknown fate.
// did_not_happen parks the task at the owner gate: fate
// resolution is not retry authorization. happened closes it.
func (s *Service) ResolveOutcome(taskID string, resolution store.OutcomeResolution, actor, reason string) (store.Task, error) {
	before, _, _ := s.store.GetTask(taskID)
	updated, err := s.store.ResolveOutcome(taskID, resolution, actor, reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	_, _ = s.store.ClearAlerts("task_outcome_unknown", before.Assignee, s.now())
	if updated.State == store.TaskAwaitingOwnerApproval {
		s.alertApprovalNeeded(context.Background(), updated)
	}
	s.reconcileProjectForTask(context.Background(), taskID)
	return updated, nil
}

// CancelTask cancels a task and tells the assignee to stop.
func (s *Service) CancelTask(ctx context.Context, taskID, reason string) (store.Task, error) {
	updated, err := s.store.CancelTask(taskID, s.cfg.Name, reason, s.now())
	if err != nil {
		return store.Task{}, err
	}
	if updated.Assignee != "" {
		s.notifyMember(ctx, updated.Assignee, "task_cancelled", taskID,
			fmt.Sprintf("task %s was cancelled (%s); stop work on it", taskID, reason),
			fmt.Sprintf("task-notice:cancel:%s:%d", taskID, updated.Attempt))
	}
	s.reconcileProjectForTask(ctx, taskID)
	return updated, nil
}

// FalseCommits returns the gate-return log (ADR-0008), one task
// or all: results the verification gate returned, with codes.
// Honest-error returns are included, marked Honest.
func (s *Service) FalseCommits(taskID string) ([]store.FalseCommit, error) {
	return s.store.FalseCommits(taskID)
}

// CountFalseCommits counts returned false commits, one task or
// all. Honest structured errors are excluded — they are not
// false commits.
func (s *Service) CountFalseCommits(taskID string) (int, error) {
	return s.store.CountFalseCommits(taskID)
}

// CountHonestErrors counts honest structured errors the gate
// returned, one task or all.
func (s *Service) CountHonestErrors(taskID string) (int, error) {
	return s.store.CountHonestErrors(taskID)
}

// RecordAcceptedResult re-records the review-accepted winner
// idempotently. There is no direct acceptance: a result wins only
// through a completed review round (see reviews.go).
func (s *Service) RecordAcceptedResult(taskID, envelopeID, actor string) (store.Task, error) {
	return s.store.RecordAcceptedResult(taskID, envelopeID, actor, s.now())
}

// notifyMember sends a lifecycle notice as a sealed note to the maestro
// envelope. Notices are best-effort on top of the durable record:
// the transition already committed, and the idempotency key makes
// a re-notice (duplicate redelivery) queue no second copy.
func (s *Service) notifyMember(ctx context.Context, member, kind, taskID, detail, idempotencyKey string) {
	s.notifyMemberCoded(ctx, member, kind, taskID, detail, "", "", idempotencyKey)
}

// notifyMemberCoded is notifyMember plus the structured error
// code (and contract context handle) of a verification-gate
// return, so the member repairs against a code, not prose.
func (s *Service) notifyMemberCoded(ctx context.Context, member, kind, taskID, detail string, code task.ErrorCode, contextHandle, idempotencyKey string) {
	notice := map[string]any{
		"kind": kind, "detail": detail, "task_id": taskID,
	}
	if code != "" {
		notice["code"] = string(code)
	}
	if contextHandle != "" {
		notice["context_handle"] = contextHandle
	}
	payload, err := json.Marshal(notice)
	if err != nil {
		return
	}
	if _, _, err := s.SendAsMaestro(ctx, member, protocol.MessageEscalate,
		"", protocol.ScopePrivate, idempotencyKey, payload); err != nil {
		s.cfg.Logger.Warn("task lifecycle notice failed",
			"member", member, "kind", kind, "task", taskID, "error", err)
	}
}

// afterTaskOutcome runs the visible side effects of one applied
// lifecycle envelope: accept confirmation/decline to the member,
// late/rejected result alerts, stuck-alert clearing on progress,
// and available-queue dispatch when a member frees up.
func (s *Service) afterTaskOutcome(ctx context.Context, env protocol.Envelope, outcome *store.TaskOutcome) {
	if outcome == nil {
		return
	}
	switch outcome.Kind {
	case "accept":
		switch {
		case outcome.Accepted:
			s.notifyMember(ctx, env.From, "task_accept_confirmed", env.TaskID,
				fmt.Sprintf("task %s is yours and running; you are the recorded assignee", env.TaskID),
				"task-notice:"+env.ID+":task_accept_confirmed")
		case outcome.Decline == "declined":
			if outcome.Task.Mode == task.ModeAvailable {
				if _, err := s.DispatchAvailable(ctx); err != nil {
					s.cfg.Logger.Warn("dispatch after decline", "error", err)
				}
			} else {
				s.raiseAlert(ctx, "task_declined", s.canonical(env.From),
					fmt.Sprintf("task %s (%s) declined by %s; awaiting reassignment",
						env.TaskID, outcome.Task.Title, env.From))
			}
		default:
			s.notifyMember(ctx, env.From, "task_accept_refused", env.TaskID,
				fmt.Sprintf("your accept of task %s was refused (%s); do not start it", env.TaskID, outcome.Decline),
				"task-notice:"+env.ID+":task_accept_refused")
		}
	case "verdict":
		s.afterReviewOutcome(ctx, env, outcome)
	case "owner_direct", "owner_approval", "sensitivity_raise":
		s.afterOwnerOutcome(ctx, env, outcome)
	case "progress":
		if outcome.Recorded && outcome.Task.State == store.TaskRunning {
			_, _ = s.store.ClearAlerts("task_stuck", s.canonical(env.From), s.now())
		}
	case "result":
		switch outcome.Disposition {
		case store.ResultPendingReview:
			_, _ = s.store.ClearAlerts("task_stuck", s.canonical(env.From), s.now())
			_, _ = s.store.ClearAlerts("task_outcome_unknown", s.canonical(env.From), s.now())
			// Open the review round at once with the quorum the
			// sensitivity requires; a shortage alerts visibly
			// inside DispatchReview and waits for review-open.
			if _, err := s.DispatchReview(ctx, env.TaskID, nil, ""); err != nil {
				s.cfg.Logger.Warn("review dispatch after result",
					"task", env.TaskID, "error", err)
			}
			if _, err := s.DispatchAvailable(ctx); err != nil {
				s.cfg.Logger.Warn("dispatch after result", "error", err)
			}
		case store.ResultReturnedUnverified:
			// Verification gate return (ADR-0008; effects
			// linkage ADR-0009 phase 4 returns here too as
			// contract_violation): the member is
			// told the structured code and the handle to echo,
			// the return is in the durable log, and the task
			// stays theirs to repair — no review opens. An
			// honest structured error is alerted as itself,
			// never as a false commit.
			s.notifyMemberCoded(ctx, env.From, "task_result_returned", env.TaskID,
				fmt.Sprintf("result %s for task %s was returned unverified (%s: %s); the task stays %s — resubmit echoing context_handle %q with the contract's required verification evidence and executed_effects declaring every confirmed effect, or an honest structured error",
					env.ID, env.TaskID, outcome.ErrorCode, outcome.ErrorDetail,
					outcome.Task.State, outcome.ContextHandle),
				outcome.ErrorCode, outcome.ContextHandle,
				"task-notice:"+env.ID+":task_result_returned")
			if outcome.ErrorCode == task.ErrCodeHonestError {
				s.raiseAlert(ctx, "task_honest_error", s.canonical(env.From),
					fmt.Sprintf("honest error: result %s for task %s from %s returned (%s: %s); recorded in false_commits as an honest error, not a false commit, task stays %s",
						env.ID, env.TaskID, env.From, outcome.ErrorCode,
						outcome.ErrorDetail, outcome.Task.State))
			} else {
				s.raiseAlert(ctx, "task_false_commit", s.canonical(env.From),
					fmt.Sprintf("false commit: result %s for task %s from %s returned (%s: %s); logged in false_commits, task stays %s",
						env.ID, env.TaskID, env.From, outcome.ErrorCode,
						outcome.ErrorDetail, outcome.Task.State))
			}
		case store.ResultLate:
			s.raiseAlert(ctx, "task_result_late", s.canonical(env.From),
				fmt.Sprintf("late result %s for task %s from %s logged, not substituted (state %s, assignee %s)",
					env.ID, env.TaskID, env.From, outcome.Task.State, outcome.Task.Assignee))
		case store.ResultRejected:
			s.raiseAlert(ctx, "task_result_rejected", s.canonical(env.From),
				fmt.Sprintf("result %s for task %s from %s rejected by the lifecycle record (state %s, assignee %s)",
					env.ID, env.TaskID, env.From, outcome.Task.State, outcome.Task.Assignee))
		}
	}
}
