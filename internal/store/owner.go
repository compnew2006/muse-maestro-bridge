package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Owner gates and intervention (Task 9, ADR-0006). The approved
// sensitive-action list waits for a recorded owner approval before
// execution — even while the owner sleeps. Maestro classification
// is recorded; any member may raise sensitivity, only the owner
// lowers it, and a listed action is never reclassified away.
// Direct owner intervention in a member chat is highest authority:
// the member executes, stops conflicting work, and reports it;
// the report is recorded with its reporter and alerts the maestro
// immediately. A relayed owner.override is only maestro's signed
// claim: it may pause, narrow, or escalate — it never authorizes
// sensitive work and never resumes what a direct intervention
// stopped.
//
// Trust limit, stated plainly: the bridge cannot see the owner's
// member chat, and the local CLI is a trusted operator surface.
// Direct reports and CLI owner decisions are recorded claims
// under the skill agreement, not cryptographic proof the owner
// spoke. The record names who reported/decided, when, and why, so
// a false claim is auditable — it is not technically prevented.

var ErrOwnerGate = errors.New("store: owner gate")

// Pause sources.
const (
	PauseSourceRelayed = "relayed"
	PauseSourceDirect  = "direct"
)

// Approval kinds.
const (
	ApprovalKindTaskSensitive = "task_sensitive"
	ApprovalKindRoleChange    = "role_change"
	ApprovalKindInviteIssue   = "invite_issue"
	ApprovalKindRetention     = "retention_delete"
	// ApprovalKindEvidencePurge is a one-shot owner approval to
	// delete one terminal task's evidence content (ADR-0012);
	// subject and task_id are the task, the action key binds the
	// task and the stated reason.
	ApprovalKindEvidencePurge = "evidence_purge"
	// ApprovalKindEffect is a one-effect-once owner approval
	// (ADR-0009 phase 3): subject "effect:<id>", consumed by
	// that effect's execution confirmation, never wider.
	ApprovalKindEffect = "effect"
	// Member rename and old-name release (ADR-0011): identity
	// acts, gated like role changes.
	ApprovalKindMemberRename      = "member_rename"
	ApprovalKindMemberNameRelease = "member_name_release"
)

// Approval states. Task approvals end approved/rejected (or
// superseded when mooted); one-shot operation approvals end
// consumed after exactly one execution.
const (
	ApprovalPending    = "pending"
	ApprovalApproved   = "approved"
	ApprovalRejected   = "rejected"
	ApprovalSuperseded = "superseded"
	ApprovalConsumed   = "consumed"
)

// ApprovalRequest is one recorded owner-approval request and its
// decision. ActionKey binds a one-shot approval to the exact
// approved operation (member/from/to, invite member/role/TTL,
// retention policy); execution re-checks it, so an approval
// cannot be spent on a different action.
type ApprovalRequest struct {
	ID             string
	Kind           string
	Subject        string
	TaskID         string
	ActionKey      string
	Categories     []task.SensitiveAction
	Detail         string
	RequestedBy    string
	State          string
	DecidedBy      string
	DecisionReason string
	DecisionSource string
	CreatedAt      time.Time
	DecidedAt      *time.Time
	ConsumedAt     *time.Time
}

// OverrideEvent is one recorded owner intervention: a direct
// report from the member the owner spoke to, or a relayed claim
// the maestro sent. Outcome records what it did (paused,
// recorded, refused_direct_pause, ...).
type OverrideEvent struct {
	ID            string
	TaskID        string
	Member        string
	Source        string // direct | relayed
	Action        string
	Detail        string
	NarrowedScope string
	EnvelopeID    string
	Actor         string
	Outcome       string
	CreatedAt     time.Time
}

func marshalSensitiveActions(actions []task.SensitiveAction) string {
	if len(actions) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(actions)
	return string(raw)
}

func sensitiveActionNames(actions []task.SensitiveAction) []string {
	names := make([]string, len(actions))
	for i, a := range actions {
		names[i] = string(a)
	}
	return names
}

// addedSensitiveActions returns the listed actions in add that the
// task does not already carry — the ones no earlier owner approval
// can have covered.
func addedSensitiveActions(existing, add []task.SensitiveAction) []task.SensitiveAction {
	var added []task.SensitiveAction
	for _, a := range add {
		found := false
		for _, e := range existing {
			if e == a {
				found = true
			}
		}
		if !found {
			added = append(added, a)
		}
	}
	return added
}

// gateCoversOtherAction reports whether a pending gate's categories
// include a listed action beyond the never-auto-retry unresolved
// category — such a gate is not mooted by fate evidence.
func gateCoversOtherAction(categories []task.SensitiveAction) bool {
	for _, a := range categories {
		if a != task.SensitiveNeverRetryUnknown {
			return true
		}
	}
	return false
}

func mergeSensitiveActions(existing, add []task.SensitiveAction) []task.SensitiveAction {
	merged, err := task.NormalizeSensitiveActions(append(
		append([]task.SensitiveAction{}, existing...), add...))
	if err != nil {
		return existing
	}
	return merged
}

// gateRefusalCode names why lifecycle/review work cannot proceed
// on a parked task, "" when it can. Outcome_unknown is not a
// refusal: a result there is fate evidence, handled separately.
func gateRefusalCode(t Task) string {
	switch t.State {
	case TaskAwaitingOwnerApproval:
		return "owner_approval_pending"
	case TaskPausedOwner:
		return "owner_paused"
	}
	return ""
}

// gateTaskTx parks a task at the owner gate, remembering where it
// returns to. A task already paused by intervention stays paused
// (the gate waits behind the pause); outcome_unknown and terminal
// states keep their state with the approval pending on record.
func gateTaskTx(t *Task) {
	switch t.State {
	case TaskAwaitingOwnerApproval, TaskPausedOwner, TaskOutcomeUnknown,
		TaskAccepted, TaskRejected, TaskCancelled, TaskOutcomeResolved:
		return
	}
	t.PausedFrom = t.State
	t.State = TaskAwaitingOwnerApproval
}

// releaseGateTx returns a gated task to its underlying state with
// the relevant clock reset, so gate time never counts as stuck
// time. A paused task stays paused: approval releases the gate,
// not the stop.
func releaseGateTx(t *Task, now time.Time) {
	if t.State != TaskAwaitingOwnerApproval {
		return
	}
	nowUTC := now.UTC()
	t.State = t.PausedFrom
	t.PausedFrom = ""
	switch t.State {
	case TaskAssigned:
		t.AssignedAt = &nowUTC
	case TaskRunning, TaskRepair:
		t.LastProgressAt = &nowUTC
	case TaskStuck:
		t.StuckAt = &nowUTC
	}
	if t.State == "" {
		t.State = TaskAwaitingAssignment
	}
}

func newApprovalID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "appr-" + hex.EncodeToString(raw[:]), nil
}

func newOverrideID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "ovr-" + hex.EncodeToString(raw[:]), nil
}

// createApprovalTx records a pending request, superseding any
// pending request for the same kind+subject+task so exactly one
// live request exists per gate. Audited in the same transaction.
func createApprovalTx(tx *sql.Tx, kind, subject, taskID, actionKey string,
	categories []task.SensitiveAction, detail, requestedBy string, now time.Time) (ApprovalRequest, error) {
	id, err := newApprovalID()
	if err != nil {
		return ApprovalRequest{}, err
	}
	if _, err := tx.Exec(
		`UPDATE owner_approvals SET state = ?
		 WHERE kind = ? AND subject = ? AND task_id = ? AND state = ?`,
		ApprovalSuperseded, kind, subject, taskID, ApprovalPending); err != nil {
		return ApprovalRequest{}, err
	}
	req := ApprovalRequest{
		ID: id, Kind: kind, Subject: subject, TaskID: taskID,
		ActionKey: actionKey, Categories: categories, Detail: detail,
		RequestedBy: requestedBy, State: ApprovalPending, CreatedAt: now.UTC(),
	}
	if _, err := tx.Exec(
		`INSERT INTO owner_approvals (id, kind, subject, task_id, action_key,
			categories, detail, requested_by, state, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.Kind, req.Subject, req.TaskID, req.ActionKey,
		marshalSensitiveActions(req.Categories), req.Detail, req.RequestedBy,
		req.State, nanos(now)); err != nil {
		return ApprovalRequest{}, err
	}
	if _, err := appendAuditTx(tx, requestedBy, "owner.approval_requested", subject,
		map[string]any{"approval_id": req.ID, "kind": kind, "task_id": taskID,
			"categories": sensitiveActionNames(categories), "detail": detail}, now); err != nil {
		return ApprovalRequest{}, err
	}
	return req, nil
}

// supersedePendingApprovalsTx supersedes pending approvals of
// the named kinds only. Callers decide per path (phase 3
// review): outcome paths moot only the task gate, never a
// per-effect request; cancellation moots both, and the effect
// then denies explicitly as terminal; sensitivity lowering
// moots only the task gate (a sensitive-effect task cannot be
// lowered at all, so no effect request can exist there).
func supersedePendingApprovalsTx(tx *sql.Tx, taskID, reason string, now time.Time, kinds ...string) error {
	if len(kinds) == 0 {
		kinds = []string{ApprovalKindTaskSensitive}
	}
	placeholders := make([]string, len(kinds))
	args := []any{ApprovalSuperseded, taskID, ApprovalPending}
	for i, kind := range kinds {
		placeholders[i] = "?"
		args = append(args, kind)
	}
	_, err := tx.Exec(
		`UPDATE owner_approvals SET state = ?
		 WHERE task_id = ? AND state = ? AND kind IN (`+
			strings.Join(placeholders, ",")+`)`, args...)
	return err
}

const approvalColumns = `id, kind, subject, task_id, action_key, categories,
	detail, requested_by, state, decided_by, decision_reason,
	decision_source, created_at, decided_at, consumed_at`

func scanApproval(row interface{ Scan(...any) error }) (ApprovalRequest, error) {
	var req ApprovalRequest
	var categories string
	var created int64
	var decided, consumed sql.NullInt64
	if err := row.Scan(&req.ID, &req.Kind, &req.Subject, &req.TaskID,
		&req.ActionKey, &categories, &req.Detail, &req.RequestedBy,
		&req.State, &req.DecidedBy, &req.DecisionReason, &req.DecisionSource,
		&created, &decided, &consumed); err != nil {
		return ApprovalRequest{}, err
	}
	if err := json.Unmarshal([]byte(categories), &req.Categories); err != nil {
		return ApprovalRequest{}, fmt.Errorf("store: approval %s categories: %w", req.ID, err)
	}
	if req.Categories == nil {
		req.Categories = []task.SensitiveAction{}
	}
	req.CreatedAt = fromNanos(created)
	req.DecidedAt = nullNanos(decided)
	req.ConsumedAt = nullNanos(consumed)
	return req, nil
}

func getApprovalTx(tx *sql.Tx, id string) (ApprovalRequest, bool, error) {
	req, err := scanApproval(tx.QueryRow(
		`SELECT `+approvalColumns+` FROM owner_approvals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalRequest{}, false, nil
	}
	if err != nil {
		return ApprovalRequest{}, false, err
	}
	return req, true, nil
}

// GetApproval returns one approval request by ID.
func (s *Store) GetApproval(id string) (ApprovalRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, err := scanApproval(s.db.QueryRow(
		`SELECT `+approvalColumns+` FROM owner_approvals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalRequest{}, false, nil
	}
	return req, err == nil, err
}

// ListApprovals returns approval requests, newest last; state ""
// means all.
func (s *Store) ListApprovals(state string) ([]ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT ` + approvalColumns + ` FROM owner_approvals`
	var args []any
	if state != "" {
		query += ` WHERE state = ?`
		args = append(args, state)
	}
	query += ` ORDER BY created_at, id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalRequest
	for rows.Next() {
		req, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

// closeOpenRoundTx closes any undecided round for a task being
// cancelled/rejected, so a later verdict or decision can never
// resurrect it.
func closeOpenRoundTx(tx *sql.Tx, taskID, state string, now time.Time) error {
	_, err := tx.Exec(
		`UPDATE review_rounds SET state = ?, closed_at = ?
		 WHERE task_id = ? AND state IN (?, ?, ?)`,
		state, nanos(now), taskID, ReviewOpen, ReviewTieBreak, ReviewEscalatedOwner)
	return err
}

// cancelTaskOwnerTx cancels a task on owner rejection/direct
// cancel: round closed, pending approvals superseded, pause
// cleared. A running never-auto-retry task is refused by callers
// before this — its fate resolves first.
func cancelTaskOwnerTx(tx *sql.Tx, t *Task, now time.Time) error {
	if err := supersedePendingApprovalsTx(tx, t.ID, "owner cancelled", now,
		ApprovalKindTaskSensitive, ApprovalKindEffect); err != nil {
		return err
	}
	if err := closeOpenRoundTx(tx, t.ID, "cancelled", now); err != nil {
		return err
	}
	t.State = TaskCancelled
	t.PausedFrom = ""
	t.PauseSource = ""
	t.PauseReason = ""
	t.StuckAt = nil
	t.StuckReason = ""
	t.StuckFrom = ""
	return updateTaskTx(tx, *t, now)
}

// decideApprovalTx records an owner decision. For task approvals
// it applies the gate effect in the same transaction: approval
// releases the gate (a pause behind it stands), rejection cancels
// the task. Generic approvals just record; execution consumes.
func decideApprovalTx(tx *sql.Tx, req ApprovalRequest, approve bool,
	decidedBy, reason, source string, now time.Time) (ApprovalRequest, Task, error) {
	if req.State != ApprovalPending {
		return req, Task{}, &rejection{fmt.Errorf(
			"%w: approval %s is %s, already decided", ErrOwnerGate, req.ID, req.State)}
	}
	if req.Kind == ApprovalKindTaskSensitive && req.TaskID != "" {
		current, found, err := getTaskTx(tx, req.TaskID)
		if err != nil {
			return req, Task{}, err
		}
		if !found {
			return req, Task{}, fmt.Errorf("%w: %s", ErrTaskNotFound, req.TaskID)
		}
		if current.OwnerApprovalID != req.ID {
			return req, current, &rejection{fmt.Errorf(
				"%w: approval %s is not task %s current gate (%s)",
				ErrOwnerGate, req.ID, current.ID, current.OwnerApprovalID)}
		}
	}
	req.DecidedBy = decidedBy
	req.DecisionReason = reason
	req.DecisionSource = source
	decidedAt := now.UTC()
	req.DecidedAt = &decidedAt
	if approve {
		req.State = ApprovalApproved
	} else {
		req.State = ApprovalRejected
	}
	if _, err := tx.Exec(
		`UPDATE owner_approvals SET state = ?, decided_by = ?,
			decision_reason = ?, decision_source = ?, decided_at = ?
		 WHERE id = ?`,
		req.State, req.DecidedBy, req.DecisionReason, req.DecisionSource,
		nanos(now), req.ID); err != nil {
		return req, Task{}, err
	}
	kind := "owner.approved"
	if !approve {
		kind = "owner.rejected"
	}
	if _, err := appendAuditTx(tx, decidedBy, kind, req.Subject,
		map[string]any{"approval_id": req.ID, "approval_kind": req.Kind,
			"task_id": req.TaskID, "reason": reason, "source": source}, now); err != nil {
		return req, Task{}, err
	}
	if req.Kind == ApprovalKindEffect {
		// Record the per-effect decision append-only in the
		// same transaction; the effects row itself is never
		// updated — the effective decision derives from here.
		effectID, err := strconv.ParseInt(strings.TrimPrefix(req.Subject, "effect:"), 10, 64)
		if err != nil || effectID < 1 {
			return req, Task{}, fmt.Errorf("%w: effect approval %s has malformed subject %q",
				ErrOwnerGate, req.ID, req.Subject)
		}
		decision := "rejected"
		if approve {
			decision = "approved"
		}
		if _, err := tx.Exec(
			`INSERT INTO effect_owner_decisions (effect_seq, approval_id, decision, decided_by, reason, at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			effectID, req.ID, decision, decidedBy, reason, nanos(now)); err != nil {
			return req, Task{}, err
		}
		if _, err := appendAuditTx(tx, decidedBy, "effect.owner_decision", req.Subject,
			map[string]any{"effect_id": effectID, "approval_id": req.ID,
				"decision": decision, "task_id": req.TaskID, "reason": reason}, now); err != nil {
			return req, Task{}, err
		}
		if req.TaskID != "" {
			if t, found, err := getTaskTx(tx, req.TaskID); err == nil && found {
				return req, t, nil
			} else if err != nil {
				return req, Task{}, err
			}
		}
		return req, Task{}, nil
	}
	if req.Kind != ApprovalKindTaskSensitive || req.TaskID == "" {
		return req, Task{}, nil
	}
	t, found, err := getTaskTx(tx, req.TaskID)
	if err != nil {
		return req, Task{}, err
	}
	if !found {
		return req, Task{}, fmt.Errorf("%w: %s", ErrTaskNotFound, req.TaskID)
	}
	if t.OwnerApprovalID != req.ID {
		// A newer request superseded this gate; deciding the old
		// one must not move the task.
		return req, t, &rejection{fmt.Errorf(
			"%w: approval %s is not task %s current gate (%s)",
			ErrOwnerGate, req.ID, t.ID, t.OwnerApprovalID)}
	}
	if approve {
		t.OwnerApprovalState = task.OwnerApprovalApproved
		releaseGateTx(&t, now)
		if err := updateTaskTx(tx, t, now); err != nil {
			return req, Task{}, err
		}
	} else if t.State == TaskOutcomeUnknown {
		// Rejecting the gate is not cancelling the task: the
		// never-auto-retry fate is still unresolved and must not
		// be erased. The rejection stands on record (no retry
		// under it); fate resolution proceeds, and a did_not_happen
		// retry needs a fresh approval.
		t.OwnerApprovalState = task.OwnerApprovalRejected
		if err := updateTaskTx(tx, t, now); err != nil {
			return req, Task{}, err
		}
	} else {
		t.OwnerApprovalState = task.OwnerApprovalRejected
		if err := cancelTaskOwnerTx(tx, &t, now); err != nil {
			return req, Task{}, err
		}
	}
	return req, t, nil
}

// DecideOwnerApproval records the owner's approval or rejection.
// Only actor "owner" decides — the maestro never approves its own
// sensitive gate. The CLI/direct-report trust limit applies (see
// package comment above).
func (s *Store) DecideOwnerApproval(id string, approve bool, actor, reason string, now time.Time) (ApprovalRequest, Task, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, Task{}, err
	}
	if actor != "owner" {
		return ApprovalRequest{}, Task{}, fmt.Errorf(
			"%w: only the owner decides approval %s, not %q", ErrOwnerGate, id, actor)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, Task{}, fmt.Errorf("store: owner decision requires a reason of at most 512 bytes")
	}
	var req ApprovalRequest
	var t Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		foundReq, found, err := getApprovalTx(tx, id)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: unknown approval %s", ErrOwnerGate, id)}
		}
		req, t, err = decideApprovalTx(tx, foundReq, approve, actor, reason, "cli", now)
		return err
	})
	return req, t, err
}

// LowerSensitivity is the owner's alone (ADR-0006): maestro and
// members may raise, never lower. A task carrying a listed
// sensitive action (or a contract declaring a sensitive effect,
// ADR-0009) cannot be lowered below sensitive even by the
// owner — it is sensitive by itself; the owner cancels or
// re-scopes instead. Lowering releases the gate and reconciles an
// open round's quorum: recorded verdicts that already satisfy the
// lower quorum unanimously decide in the same transaction; a
// split stays tie-break; nothing is decided on stale verdicts.
func (s *Store) LowerSensitivity(taskID string, target task.Sensitivity, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if actor != "owner" {
		return Task{}, fmt.Errorf("%w: only the owner lowers sensitivity, not %q", ErrOwnerGate, actor)
	}
	if target != task.SensitivityNormal && target != task.SensitivityLarge {
		return Task{}, fmt.Errorf("store: lower target must be normal or large, got %q", target)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: sensitivity lower requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if len(t.SensitiveActions) > 0 {
			return &rejection{fmt.Errorf(
				"%w: task %s carries listed sensitive actions %v; cancel or re-scope, do not reclassify",
				ErrOwnerGate, taskID, sensitiveActionNames(t.SensitiveActions))}
		}
		if contract, _ := EffectiveContract(t); contract.HasSensitiveEffect() {
			// A declared sensitive effect is sensitive by itself
			// (ADR-0009), exactly like a listed action: lowering
			// would leave a record the wire payload contradicts.
			return &rejection{fmt.Errorf(
				"%w: task %s contract declares sensitive effects %v; cancel or re-scope, do not reclassify",
				ErrOwnerGate, taskID, contract.AllowedEffects)}
		}
		if t.Sensitivity != task.SensitivitySensitive {
			return &rejection{fmt.Errorf("%w: task %s is %s, not sensitive",
				ErrOwnerGate, taskID, t.Sensitivity)}
		}
		switch t.State {
		case TaskAccepted, TaskRejected, TaskCancelled, TaskOutcomeResolved:
			return &rejection{fmt.Errorf("%w: task %s is %s, classification is closed",
				ErrTaskTransition, taskID, t.State)}
		}
		if err := lowerSensitivityTx(tx, &t, target, actor, reason, now); err != nil {
			return err
		}
		updated = t
		return nil
	})
	return updated, err
}

func lowerSensitivityTx(tx *sql.Tx, t *Task, target task.Sensitivity, actor, reason string, now time.Time) error {
	if err := supersedePendingApprovalsTx(tx, t.ID, "sensitivity lowered by owner", now,
		ApprovalKindTaskSensitive); err != nil {
		return err
	}
	t.Sensitivity = target
	t.OwnerApprovalState = task.OwnerApprovalNotRequired
	t.OwnerApprovalID = ""
	releaseGateTx(t, now)
	if err := updateTaskTx(tx, *t, now); err != nil {
		return err
	}
	if _, err := appendAuditTx(tx, actor, "task.sensitivity_lowered", t.ID,
		map[string]any{"to": string(target), "reason": reason,
			"state": string(t.State)}, now); err != nil {
		return err
	}
	// Reconcile an undecided round for the current result.
	round, exists, err := latestRoundTx(tx, t.ID)
	if err != nil || !exists || round.ResultEnvelopeID != t.ResultEnvelopeID {
		return err
	}
	if round.State != ReviewOpen && round.State != ReviewTieBreak &&
		round.State != ReviewEscalatedOwner {
		return nil
	}
	required := target.RequiredReviewers()
	if _, err := tx.Exec(
		`UPDATE review_rounds SET required = ?, sensitivity = ? WHERE id = ?`,
		required, target, round.ID); err != nil {
		return err
	}
	round.Required = required
	round.Sensitivity = target
	if round.State != ReviewOpen || t.State != TaskAwaitingReview {
		return nil // tie-break/escalation stands; quorum recorded
	}
	assignments, err := assignmentsTx(tx, round.ID)
	if err != nil {
		return err
	}
	recorded := 0
	verdicts := map[task.Verdict]int{}
	for _, a := range assignments {
		if a.Verdict != "" {
			recorded++
			verdicts[a.Verdict]++
		}
	}
	if recorded < required {
		return nil
	}
	var decision task.Verdict
	for v, n := range verdicts {
		if n >= required {
			decision = v
		}
	}
	if decision == "" {
		round.State = ReviewTieBreak
		if err := updateRoundTx(tx, round, now, false); err != nil {
			return err
		}
		t.State = TaskAwaitingTieBreak
		return updateTaskTx(tx, *t, now)
	}
	// Unanimous at the lower quorum: decide now, same transaction,
	// through the one decision path.
	if _, err := appendAuditTx(tx, actor, "review.decided", t.ID,
		map[string]any{"round": round.Round, "decision": string(decision),
			"reason":     "sensitivity lowered; recorded verdicts satisfy quorum",
			"from_state": round.State}, now); err != nil {
		return err
	}
	round.Decision = decision
	round.DecidedBy = actor
	_, err = applyReviewDecisionTx(tx, t, &round, decision, actor, now, true)
	return err
}

// pauseTaskTx stops a task by owner intervention. A direct pause
// is never downgraded by a relayed one; the underlying state is
// remembered once. Returns the outcome code recorded on the event.
func pauseTaskTx(t *Task, source, reason, narrowed string) string {
	switch t.State {
	case TaskAccepted, TaskRejected, TaskCancelled, TaskOutcomeResolved:
		return "already_terminal"
	case TaskPausedOwner:
		if t.PauseSource == PauseSourceDirect && source == PauseSourceRelayed {
			return "refused_direct_pause_stands"
		}
		if source == PauseSourceDirect {
			t.PauseSource = PauseSourceDirect
		}
		t.PauseReason = reason
		if narrowed != "" {
			t.NarrowedScope = narrowed
		}
		return "paused"
	case TaskAwaitingOwnerApproval:
		// The stop stands behind the gate: convert to paused
		// with the same underlying state; approval later
		// releases the gate, not the stop.
		t.State = TaskPausedOwner
		t.PauseSource = source
		t.PauseReason = reason
		if narrowed != "" {
			t.NarrowedScope = narrowed
		}
		return "paused"
	case TaskOutcomeUnknown:
		// Fate resolution still proceeds; the pause is recorded
		// and binds whatever retry the owner later approves.
		t.PauseSource = source
		t.PauseReason = reason
		if narrowed != "" {
			t.NarrowedScope = narrowed
		}
		return "recorded_outcome_unknown"
	default:
		t.PausedFrom = t.State
		t.State = TaskPausedOwner
		t.PauseSource = source
		t.PauseReason = reason
		if narrowed != "" {
			t.NarrowedScope = narrowed
		}
		return "paused"
	}
}

func recordOverrideTx(tx *sql.Tx, ev OverrideEvent, now time.Time) (OverrideEvent, error) {
	if ev.ID == "" {
		id, err := newOverrideID()
		if err != nil {
			return ev, err
		}
		ev.ID = id
	}
	ev.CreatedAt = now.UTC()
	if _, err := tx.Exec(
		`INSERT INTO override_events (id, task_id, member, source, action,
			detail, narrowed_scope, envelope_id, actor, outcome, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.ID, ev.TaskID, ev.Member, ev.Source, ev.Action, ev.Detail,
		ev.NarrowedScope, ev.EnvelopeID, ev.Actor, ev.Outcome, nanos(now)); err != nil {
		return ev, err
	}
	if _, err := appendAuditTx(tx, ev.Actor, "owner.override_"+ev.Source,
		firstNonEmpty(ev.TaskID, ev.Member),
		map[string]any{"event_id": ev.ID, "action": ev.Action,
			"detail": ev.Detail, "narrowed_scope": ev.NarrowedScope,
			"envelope_id": ev.EnvelopeID, "outcome": ev.Outcome,
			"member": ev.Member}, now); err != nil {
		return ev, err
	}
	return ev, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// OverrideEvents returns the intervention log for a task, in order.
func (s *Store) OverrideEvents(taskID string) ([]OverrideEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, task_id, member, source, action, detail, narrowed_scope,
			envelope_id, actor, outcome, created_at
		 FROM override_events WHERE task_id = ? ORDER BY created_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OverrideEvent
	for rows.Next() {
		var ev OverrideEvent
		var created int64
		if err := rows.Scan(&ev.ID, &ev.TaskID, &ev.Member, &ev.Source,
			&ev.Action, &ev.Detail, &ev.NarrowedScope, &ev.EnvelopeID,
			&ev.Actor, &ev.Outcome, &created); err != nil {
			return nil, err
		}
		ev.CreatedAt = fromNanos(created)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// HasRecordedOverride reports whether an override envelope ID was
// recorded by the relay path — an unrecorded owner.override
// arriving at the maestro is refused, never routed.
func (s *Store) HasRecordedOverride(envelopeID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM override_events WHERE envelope_id = ? AND source = 'relayed'`,
		envelopeID).Scan(&count)
	return count > 0, err
}

// ApplyRelayedOverride records a relayed owner claim and applies
// its safe direction: pause, narrow (pause with a narrowed scope
// recorded), or escalate (recorded, alerted by the service). It
// cannot approve sensitive work, widen scope, lower sensitivity,
// or resume — those actions are not representable here. The
// envelope ID is recorded before the service sends, so the claim
// is durable before it moves.
func (s *Store) ApplyRelayedOverride(taskID, member, action, detail, narrowedScope, eventID, envelopeID string, now time.Time) (Task, OverrideEvent, error) {
	if err := requireNow(now); err != nil {
		return Task{}, OverrideEvent{}, err
	}
	if action != string(task.OverridePause) && action != string(task.OverrideNarrow) &&
		action != string(task.OverrideEscalate) {
		return Task{}, OverrideEvent{}, fmt.Errorf(
			"%w: relayed override action %q; only pause/narrow/escalate", ErrOwnerGate, action)
	}
	if strings.TrimSpace(detail) == "" || len(detail) > task.MaxReasonBytes {
		return Task{}, OverrideEvent{}, fmt.Errorf("store: override detail is required")
	}
	if action == string(task.OverrideNarrow) && strings.TrimSpace(narrowedScope) == "" {
		return Task{}, OverrideEvent{}, fmt.Errorf("store: narrow requires narrowed_scope")
	}
	var updated Task
	var event OverrideEvent
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		outcome := "escalated"
		if action == string(task.OverridePause) || action == string(task.OverrideNarrow) {
			outcome = pauseTaskTx(&t, PauseSourceRelayed, detail, narrowedScope)
			if err := updateTaskTx(tx, t, now); err != nil {
				return err
			}
			updated = t
		}
		event, err = recordOverrideTx(tx, OverrideEvent{
			ID: eventID, TaskID: taskID, Member: firstNonEmpty(member, t.Assignee),
			Source: PauseSourceRelayed, Action: action, Detail: detail,
			NarrowedScope: narrowedScope, EnvelopeID: envelopeID,
			Actor: "maestro", Outcome: outcome,
		}, now)
		return err
	})
	return updated, event, err
}

// ResumeOwnerPause releases a relayed pause (actor maestro or
// owner) or any pause (actor owner). A direct pause refuses the
// maestro and any relayed claim. A pending owner gate refuses
// everyone: resume is not approval. Narrowing recorded during
// the pause bumps the plan revision and returns the task to
// assigned for re-accept under the narrowed scope; replies
// answering the old plan are stale.
func (s *Store) ResumeOwnerPause(taskID, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if actor != "maestro" && actor != "owner" {
		return Task{}, fmt.Errorf("%w: resume actor must be maestro or owner, not %q", ErrOwnerGate, actor)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: resume requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if t.State != TaskPausedOwner {
			return &rejection{fmt.Errorf("%w: task %s is %s, not paused by owner intervention",
				ErrOwnerGate, taskID, t.State)}
		}
		if t.PauseSource == PauseSourceDirect && actor != "owner" {
			return &rejection{fmt.Errorf(
				"%w: task %s was stopped by direct owner intervention; only the owner resumes it",
				ErrOwnerGate, taskID)}
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			return &rejection{fmt.Errorf(
				"%w: task %s awaits owner approval %s; resume is not approval",
				ErrOwnerGate, taskID, t.OwnerApprovalID)}
		}
		if err := resumePauseTx(tx, &t, actor, reason, now); err != nil {
			return err
		}
		updated = t
		return nil
	})
	return updated, err
}

func resumePauseTx(tx *sql.Tx, t *Task, actor, reason string, now time.Time) error {
	nowUTC := now.UTC()
	from := t.PausedFrom
	source := t.PauseSource
	narrowed := t.NarrowedScope != ""
	t.PauseSource = ""
	t.PauseReason = ""
	t.PausedFrom = ""
	if narrowed && t.Assignee != "" &&
		(from == TaskRunning || from == TaskRepair || from == TaskAssigned ||
			from == TaskStuck || from == TaskAwaitingReview ||
			from == TaskAwaitingTieBreak || from == TaskEscalatedOwner) {
		// The plan changed under the member: new revision, back
		// to assigned for re-accept. An open round for the old
		// plan's result closes — it judged a superseded scope.
		if err := closeOpenRoundTx(tx, t.ID, "superseded", now); err != nil {
			return err
		}
		t.PlanRevision++
		t.Attempt++
		t.State = TaskAssigned
		t.AssignedAt = &nowUTC
		t.AcceptedAt = nil
		t.LastProgressAt = nil
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
		t.ResultEnvelopeID = ""
	} else {
		t.State = from
		switch t.State {
		case TaskAssigned:
			t.AssignedAt = &nowUTC
		case TaskRunning, TaskRepair:
			t.LastProgressAt = &nowUTC
		case TaskStuck:
			t.StuckAt = &nowUTC
		}
		if t.State == "" {
			t.State = TaskAwaitingAssignment
		}
	}
	t.NarrowedScope = ""
	if err := updateTaskTx(tx, *t, now); err != nil {
		return err
	}
	_, err := appendAuditTx(tx, actor, "owner.pause_resumed", t.ID,
		map[string]any{"reason": reason, "pause_source": source,
			"narrowed": narrowed, "plan_revision": t.PlanRevision,
			"state": string(t.State), "assignee": t.Assignee}, now)
	return err
}

// applyOwnerEventTx applies one owner-gate envelope inside the
// accept transaction: a direct-intervention report, a member
// approval request at the sensitive-action point, or a member
// sensitivity raise. The reporter is the authenticated envelope
// sender; the record says who reported, never that the bridge
// proved the owner spoke.
func applyOwnerEventTx(tx *sql.Tx, t Task, found bool, env protocol.Envelope, event TaskEvent, now time.Time, outcome TaskOutcome) (TaskOutcome, error) {
	if found {
		outcome.Task = t
	}
	refuse := func(code string) (TaskOutcome, error) {
		outcome.Refusal = code
		_, err := appendAuditTx(tx, env.From, "owner.event_refused", env.TaskID,
			map[string]any{"envelope_id": env.ID, "kind": event.Kind,
				"reason": code, "state": string(t.State),
				"code": string(event.EscalateCode)}, now)
		return outcome, err
	}
	// auditEscalateCode records the escalate payload's structured
	// code (ADR-0008) for the kinds whose own audit event is
	// written by a shared helper (approval request, direct
	// override) that does not carry it.
	auditEscalateCode := func() error {
		if event.EscalateCode == "" {
			return nil
		}
		_, err := appendAuditTx(tx, env.From, "owner.escalate", env.TaskID,
			map[string]any{"envelope_id": env.ID, "kind": event.Kind,
				"code": string(event.EscalateCode)}, now)
		return err
	}
	if !found {
		return refuse("unknown_task")
	}
	switch event.Kind {
	case "sensitivity_raise":
		if t.State == TaskAccepted || t.State == TaskRejected ||
			t.State == TaskCancelled || t.State == TaskOutcomeResolved {
			return refuse("task_terminal")
		}
		added := addedSensitiveActions(t.SensitiveActions, event.SensitiveActions)
		actions := mergeSensitiveActions(t.SensitiveActions, event.SensitiveActions)
		t.SensitiveActions = actions
		t.Sensitivity = task.SensitivitySensitive
		// A NEW listed action was never covered by an earlier
		// approval: the gate reopens and execution stops, even on
		// an approved task. Re-raising only already-approved
		// actions changes nothing. A new action while a gate is
		// already pending replaces that request so its categories
		// name everything awaiting the owner.
		if len(added) > 0 ||
			(t.OwnerApprovalState != task.OwnerApprovalPending &&
				t.OwnerApprovalState != task.OwnerApprovalApproved) {
			req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, t.ID, t.ID, "",
				actions, "sensitivity raised by "+env.From+": "+event.Detail, env.From, now)
			if err != nil {
				return outcome, err
			}
			t.OwnerApprovalState = task.OwnerApprovalPending
			t.OwnerApprovalID = req.ID
			outcome.ApprovalID = req.ID
			gateTaskTx(&t)
		} else {
			outcome.ApprovalID = t.OwnerApprovalID
		}
		if err := widenOpenRoundTx(tx, &t, env.From, event.Detail, now); err != nil {
			return outcome, err
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return outcome, err
		}
		if _, err := appendAuditTx(tx, env.From, "task.sensitivity_raised", t.ID,
			map[string]any{"from": "member", "reason": event.Detail,
				"approval_id": outcome.ApprovalID, "state": string(t.State),
				"envelope_id": env.ID,
				"code":        string(event.EscalateCode)}, now); err != nil {
			return outcome, err
		}
		outcome.Task = t
		return outcome, nil

	case "owner_approval":
		if t.State == TaskAccepted || t.State == TaskRejected ||
			t.State == TaskCancelled || t.State == TaskOutcomeResolved {
			return refuse("task_terminal")
		}
		// A member at the sensitive-action point reopens the
		// gate even on an approved task: this specific action
		// waits for the owner.
		t.SensitiveActions = mergeSensitiveActions(t.SensitiveActions, event.SensitiveActions)
		t.Sensitivity = task.SensitivitySensitive
		req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, t.ID, t.ID, "",
			t.SensitiveActions, event.Detail, env.From, now)
		if err != nil {
			return outcome, err
		}
		t.OwnerApprovalState = task.OwnerApprovalPending
		t.OwnerApprovalID = req.ID
		outcome.ApprovalID = req.ID
		gateTaskTx(&t)
		if err := widenOpenRoundTx(tx, &t, env.From, event.Detail, now); err != nil {
			return outcome, err
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return outcome, err
		}
		if err := auditEscalateCode(); err != nil {
			return outcome, err
		}
		outcome.Task = t
		return outcome, nil

	case "owner_direct":
		outcome, err := applyDirectTx(tx, t, env, event, now, outcome, refuse)
		if err != nil {
			return outcome, err
		}
		if err := auditEscalateCode(); err != nil {
			return outcome, err
		}
		return outcome, nil
	}
	return refuse("unknown_owner_event")
}

// widenOpenRoundTx widens an undecided round to the sensitive
// quorum after a raise, invalidating unconfirmed-seat verdicts
// and reopening past-quorum rounds — the same reconciliation as
// RaiseSensitivity, for envelope-driven raises.
func widenOpenRoundTx(tx *sql.Tx, t *Task, actor, reason string, now time.Time) error {
	round, exists, err := latestRoundTx(tx, t.ID)
	if err != nil || !exists || round.ResultEnvelopeID != t.ResultEnvelopeID {
		return err
	}
	if round.State != ReviewOpen && round.State != ReviewTieBreak &&
		round.State != ReviewEscalatedOwner {
		return nil
	}
	required := task.SensitivitySensitive.RequiredReviewers()
	if round.Required > required {
		required = round.Required
	}
	assignments, err := assignmentsTx(tx, round.ID)
	if err != nil {
		return err
	}
	unconfirmed, err := unconfirmedSeatsTx(tx, assignments)
	if err != nil {
		return err
	}
	for _, a := range assignments {
		if a.Verdict == "" || !containsName(unconfirmed, a.Reviewer) {
			continue
		}
		if _, err := tx.Exec(
			`UPDATE review_assignments
			 SET verdict = '', verdict_envelope_id = '', verdict_at = NULL
			 WHERE round_id = ? AND reviewer = ?`, round.ID, a.Reviewer); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, actor, "review.verdict_invalidated", t.ID,
			map[string]any{"round": round.Round, "reviewer": a.Reviewer,
				"verdict": string(a.Verdict), "envelope_id": a.VerdictEnvelopeID,
				"reason": "unconfirmed fingerprint after sensitivity raise"}, now); err != nil {
			return err
		}
	}
	if round.State != ReviewOpen && len(unconfirmed) > 0 {
		fromState := round.State
		if _, err := tx.Exec(
			`UPDATE review_rounds
			 SET required = ?, sensitivity = ?, state = ?,
			     decision = '', decided_by = '', closed_at = NULL
			 WHERE id = ?`,
			required, task.SensitivitySensitive, ReviewOpen, round.ID); err != nil {
			return err
		}
		if t.State == TaskAwaitingOwnerApproval || t.State == TaskPausedOwner {
			t.PausedFrom = TaskAwaitingReview
		} else {
			t.State = TaskAwaitingReview
		}
		if _, err := appendAuditTx(tx, actor, "review.round_reopened", t.ID,
			map[string]any{"round": round.Round, "from_state": fromState,
				"unconfirmed_seats": strings.Join(unconfirmed, ","),
				"reason":            "unconfirmed fingerprint after sensitivity raise"}, now); err != nil {
			return err
		}
	} else if round.Required != required || round.Sensitivity != task.SensitivitySensitive {
		if _, err := tx.Exec(
			`UPDATE review_rounds SET required = ?, sensitivity = ? WHERE id = ?`,
			required, task.SensitivitySensitive, round.ID); err != nil {
			return err
		}
	}
	return nil
}

func applyDirectTx(tx *sql.Tx, t Task, env protocol.Envelope, event TaskEvent,
	now time.Time, outcome TaskOutcome,
	refuse func(string) (TaskOutcome, error)) (TaskOutcome, error) {
	action := event.OwnerAction
	outcomeCode := ""
	switch action {
	case task.DirectPause, task.DirectNarrow, task.DirectEscalate:
		if action == task.DirectEscalate {
			outcomeCode = "escalated"
		} else {
			outcomeCode = pauseTaskTx(&t, PauseSourceDirect, event.Detail, event.NarrowedScope)
			if err := updateTaskTx(tx, t, now); err != nil {
				return outcome, err
			}
		}
	case task.DirectCancel:
		if t.State == TaskOutcomeUnknown ||
			((t.State == TaskRunning || (t.State == TaskPausedOwner && t.PausedFrom == TaskRunning)) &&
				t.SideEffectClass == task.SideEffectNeverAutoRetry) {
			// Even the owner resolves a never-auto-retry fate
			// before cancellation erases it.
			outcomeCode = "refused_outcome_unknown"
			pauseTaskTx(&t, PauseSourceDirect, event.Detail, "")
			if err := updateTaskTx(tx, t, now); err != nil {
				return outcome, err
			}
			break
		}
		if t.State == TaskAccepted || t.State == TaskCancelled ||
			t.State == TaskOutcomeResolved {
			outcomeCode = "already_terminal"
			break
		}
		if err := cancelTaskOwnerTx(tx, &t, now); err != nil {
			return outcome, err
		}
		outcomeCode = "cancelled"
	case task.DirectResume:
		if t.State != TaskPausedOwner {
			outcomeCode = "not_paused"
			break
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			// Resume alone is not sensitive approval; the
			// member reports approve_sensitive when the owner
			// approved the sensitive execution.
			outcomeCode = "refused_gate_pending"
			break
		}
		if err := resumePauseTx(tx, &t, env.From, "direct owner resume reported by "+env.From+": "+event.Detail, now); err != nil {
			return outcome, err
		}
		outcomeCode = "resumed"
	case task.DirectApproveSensitive, task.DirectRejectSensitive:
		if t.OwnerApprovalState != task.OwnerApprovalPending || t.OwnerApprovalID == "" {
			outcomeCode = "no_pending_gate"
			break
		}
		req, found, err := getApprovalTx(tx, t.OwnerApprovalID)
		if err != nil {
			return outcome, err
		}
		if !found {
			outcomeCode = "no_pending_gate"
			break
		}
		decided, updated, err := decideApprovalTx(tx, req,
			action == task.DirectApproveSensitive, "owner",
			event.Detail+" (direct, reported by "+env.From+")",
			"direct:"+env.From, now)
		if err != nil {
			return outcome, err
		}
		outcome.ApprovalID = decided.ID
		t = updated
		if action == task.DirectApproveSensitive {
			outcomeCode = "approved"
			// Direct approval also releases a direct pause:
			// the owner spoke to the member and said proceed.
			if t.State == TaskPausedOwner && t.PauseSource == PauseSourceDirect {
				if err := resumePauseTx(tx, &t, env.From,
					"direct owner approval reported by "+env.From, now); err != nil {
					return outcome, err
				}
				outcomeCode = "approved_resumed"
			}
		} else if t.State == TaskOutcomeUnknown {
			outcomeCode = "rejected_outcome_unknown_stands"
		} else {
			outcomeCode = "rejected_cancelled"
		}
	case task.DirectLowerSensitivity:
		if len(t.SensitiveActions) > 0 {
			outcomeCode = "refused_listed_actions"
			break
		}
		if contract, _ := EffectiveContract(t); contract.HasSensitiveEffect() {
			outcomeCode = "refused_sensitive_effects"
			break
		}
		if t.Sensitivity != task.SensitivitySensitive {
			outcomeCode = "not_sensitive"
			break
		}
		if err := lowerSensitivityTx(tx, &t, event.Sensitivity, "owner",
			event.Detail+" (direct, reported by "+env.From+")", now); err != nil {
			return outcome, err
		}
		outcomeCode = "lowered"
	default:
		return refuse("unknown_direct_action")
	}
	ev, err := recordOverrideTx(tx, OverrideEvent{
		TaskID: t.ID, Member: env.From, Source: PauseSourceDirect,
		Action: string(action), Detail: event.Detail,
		NarrowedScope: event.NarrowedScope, EnvelopeID: env.ID,
		Actor: env.From, Outcome: outcomeCode,
	}, now)
	if err != nil {
		return outcome, err
	}
	_ = ev
	outcome.Task = t
	if strings.HasPrefix(outcomeCode, "refused") {
		outcome.Refusal = outcomeCode
	}
	return outcome, nil
}

// --- One-shot sensitive operations: role change, invite, retention ---

type roleChangeKey struct {
	Member    string `json:"member"`
	From      string `json:"from"`
	To        string `json:"to"`
	IsDefault bool   `json:"is_default"`
	Reason    string `json:"reason"`
}

// RequestRoleChange records a pending owner approval for a role
// change (secrets/permissions, ADR-0006). The role does not move
// until the owner approves and ExecuteRoleChange spends the
// approval exactly once on the exact approved change.
func (s *Store) RequestRoleChange(member string, role protocol.Role, isDefault bool, actor, reason string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if !role.Valid() || role == protocol.RoleMaestro {
		return ApprovalRequest{}, fmt.Errorf("store: invalid role %q", role)
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, fmt.Errorf("store: role change request requires actor and reason")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		m, found, err := getMemberTx(tx, member)
		if err != nil {
			return err
		}
		if !found || m.Revoked {
			return &rejection{fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)}
		}
		from := m.CurrentRole
		if isDefault {
			from = m.DefaultRole
		}
		key, _ := json.Marshal(roleChangeKey{Member: member, From: string(from),
			To: string(role), IsDefault: isDefault, Reason: reason})
		req, err = createApprovalTx(tx, ApprovalKindRoleChange, member, "",
			string(key), []task.SensitiveAction{task.SensitiveSecretsPermissions},
			fmt.Sprintf("role change %s: %s -> %s (default=%v): %s",
				member, from, role, isDefault, reason), actor, now)
		return err
	})
	return req, err
}

// ExecuteRoleChange spends an approved role-change approval once.
func (s *Store) ExecuteRoleChange(approvalID, actor string, now time.Time) (Member, error) {
	if err := requireNow(now); err != nil {
		return Member{}, err
	}
	var updated Member
	err := s.withTxAudited(func(tx *sql.Tx) error {
		req, err := consumeApprovalTx(tx, approvalID, ApprovalKindRoleChange, now)
		if err != nil {
			return err
		}
		var key roleChangeKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		m, found, err := getMemberTx(tx, key.Member)
		if err != nil {
			return err
		}
		if !found || m.Revoked {
			return &rejection{fmt.Errorf("%w: %s", protocol.ErrUnknownMember, key.Member)}
		}
		current := m.CurrentRole
		if key.IsDefault {
			current = m.DefaultRole
		}
		if string(current) != key.From {
			return &rejection{fmt.Errorf(
				"%w: role of %s moved since approval (%s, approved from %s); request again",
				ErrOwnerGate, key.Member, current, key.From)}
		}
		updated, err = changeRoleTx(tx, key.Member, protocol.Role(key.To),
			key.IsDefault, actor, key.Reason+" (owner approval "+approvalID+")", now)
		return err
	})
	return updated, err
}

type inviteKey struct {
	Member              string `json:"member"`
	Role                string `json:"role"`
	TTLSeconds          int64  `json:"ttl_seconds"`
	Instant             bool   `json:"instant,omitempty"`
	ExpectedFingerprint string `json:"expected_fingerprint,omitempty"`
}

// InviteOptions carries the instant-join binding recorded on an
// invite at issue time (ADR-0015). Instant never widens the role:
// worker/reviewer only, one-time, short-lived, bound to one name.
type InviteOptions struct {
	Instant             bool
	ExpectedFingerprint string
}

// RequestInvite records a pending owner approval for inviting a
// new member (secrets/permissions). No invite secret exists until
// the owner approves and IssueApprovedInvite spends the approval.
func (s *Store) RequestInvite(member string, role protocol.Role, ttl time.Duration, actor, reason string, now time.Time) (ApprovalRequest, error) {
	return s.RequestInviteWithOptions(member, role, ttl, InviteOptions{}, actor, reason, now)
}

func (s *Store) RequestInviteWithOptions(member string, role protocol.Role, ttl time.Duration, opts InviteOptions, actor, reason string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if !protocol.ValidMemberName(member) {
		return ApprovalRequest{}, fmt.Errorf("store: invalid member name %q", member)
	}
	if !role.Valid() || role == protocol.RoleMaestro {
		return ApprovalRequest{}, fmt.Errorf("store: invalid role %q", role)
	}
	if ttl <= 0 || ttl > protocol.MaxInviteTTL {
		return ApprovalRequest{}, fmt.Errorf("store: invite ttl %s outside (0, %s]", ttl, protocol.MaxInviteTTL)
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, fmt.Errorf("store: invite request requires actor and reason")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		if err := guardReservedNameTx(tx, member); err != nil {
			return &rejection{err}
		}
		key, _ := json.Marshal(inviteKey{Member: member, Role: string(role),
			TTLSeconds: int64(ttl / time.Second), Instant: opts.Instant,
			ExpectedFingerprint: NormalizeFingerprint(opts.ExpectedFingerprint)})
		var err error
		req, err = createApprovalTx(tx, ApprovalKindInviteIssue, member, "",
			string(key), []task.SensitiveAction{task.SensitiveSecretsPermissions},
			fmt.Sprintf("invite new member %s as %s (ttl %s, instant=%v, expected_fingerprint_recorded=%v): %s", member, role, ttl, opts.Instant, opts.ExpectedFingerprint != "", reason),
			actor, now)
		return err
	})
	return req, err
}

// IssueApprovedInvite spends an approved invite approval once and
// returns the one-time secret to the operator, as before.
func (s *Store) IssueApprovedInvite(approvalID, actor string, now time.Time) (protocol.IssuedInvite, error) {
	if err := requireNow(now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	var secret protocol.IssuedInvite
	err := s.withTxAudited(func(tx *sql.Tx) error {
		limits, err := limitsTx(tx)
		if err != nil {
			return err
		}
		issued, err := countTx(tx,
			`SELECT COUNT(*) FROM audit WHERE kind = 'invite.issued' AND at > ?`,
			nanos(now.Add(-time.Hour)))
		if err != nil {
			return err
		}
		if issued >= limits.MaxInvitesPerHour {
			// Approval not consumed: retry after the window.
			return quotaReject(tx, actor, "invite", "max_invites_per_hour", limits.MaxInvitesPerHour, now)
		}
		req, err := consumeApprovalTx(tx, approvalID, ApprovalKindInviteIssue, now)
		if err != nil {
			return err
		}
		var key inviteKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		secret, err = issueInviteTx(tx, key.Member, protocol.Role(key.Role),
			time.Duration(key.TTLSeconds)*time.Second, key.Instant, key.ExpectedFingerprint, actor, now)
		return err
	})
	return secret, err
}

type retentionKey struct {
	AckedQueueSeconds int64 `json:"acked_queue_seconds"`
	DedupSeconds      int64 `json:"dedup_seconds"`
	InvitesSeconds    int64 `json:"invites_seconds"`
	AuditSeconds      int64 `json:"audit_seconds"`
	TracesSeconds     int64 `json:"traces_seconds"`
}

// RequestRetention records a pending owner approval for a manual
// retention deletion (irreversible deletion). Scheduled retention
// under an owner-configured policy is standing approval and does
// not pass here; a manual run does.
func (s *Store) RequestRetention(policy RetentionPolicy, actor string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if strings.TrimSpace(actor) == "" {
		return ApprovalRequest{}, fmt.Errorf("store: retention request actor is required")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		key, _ := json.Marshal(retentionKey{
			AckedQueueSeconds: int64(policy.AckedQueue / time.Second),
			DedupSeconds:      int64(policy.Dedup / time.Second),
			InvitesSeconds:    int64(policy.Invites / time.Second),
			AuditSeconds:      int64(policy.Audit / time.Second),
			TracesSeconds:     int64(policy.Traces / time.Second)})
		var err error
		req, err = createApprovalTx(tx, ApprovalKindRetention, "retention", "",
			string(key), []task.SensitiveAction{task.SensitiveIrreversible},
			fmt.Sprintf("manual retention deletion: acked queue %s, dedup %s, invites %s, audit %s, traces %s",
				policy.AckedQueue, policy.Dedup, policy.Invites, policy.Audit, policy.Traces), actor, now)
		return err
	})
	return req, err
}

// ExecuteRetentionApproval spends an approved retention approval
// once and applies exactly the approved policy.
func (s *Store) ExecuteRetentionApproval(approvalID, actor string, now time.Time) (RetentionResult, error) {
	if err := requireNow(now); err != nil {
		return RetentionResult{}, err
	}
	var result RetentionResult
	err := s.withTxAudited(func(tx *sql.Tx) error {
		req, err := consumeApprovalTx(tx, approvalID, ApprovalKindRetention, now)
		if err != nil {
			return err
		}
		var key retentionKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		policy := RetentionPolicy{
			AckedQueue: time.Duration(key.AckedQueueSeconds) * time.Second,
			Dedup:      time.Duration(key.DedupSeconds) * time.Second,
			Invites:    time.Duration(key.InvitesSeconds) * time.Second,
			Audit:      time.Duration(key.AuditSeconds) * time.Second,
			Traces:     time.Duration(key.TracesSeconds) * time.Second,
		}
		result, err = applyRetentionTx(tx, policy, actor, now)
		return err
	})
	return result, err
}

// consumeApprovalTx spends an approved one-shot approval exactly
// once. Pending/rejected/superseded/consumed all refuse.
func consumeApprovalTx(tx *sql.Tx, id, kind string, now time.Time) (ApprovalRequest, error) {
	req, found, err := getApprovalTx(tx, id)
	if err != nil {
		return req, err
	}
	if !found {
		return req, &rejection{fmt.Errorf("%w: unknown approval %s", ErrOwnerGate, id)}
	}
	if req.Kind != kind {
		return req, &rejection{fmt.Errorf(
			"%w: approval %s is %s, not %s", ErrOwnerGate, id, req.Kind, kind)}
	}
	if req.State != ApprovalApproved {
		return req, &rejection{fmt.Errorf(
			"%w: approval %s is %s; owner approval required before execution",
			ErrOwnerGate, id, req.State)}
	}
	if _, err := tx.Exec(
		`UPDATE owner_approvals SET state = ?, consumed_at = ? WHERE id = ?`,
		ApprovalConsumed, nanos(now), id); err != nil {
		return req, err
	}
	req.State = ApprovalConsumed
	consumedAt := now.UTC()
	req.ConsumedAt = &consumedAt
	if _, err := appendAuditTx(tx, "maestro", "owner.approval_consumed", req.Subject,
		map[string]any{"approval_id": id, "kind": kind}, now); err != nil {
		return req, err
	}
	return req, nil
}

// migrateOwnerGates parks pre-Task-9 sensitive tasks still in
// flight at the owner gate and backfills classification fields on
// stored assign payloads. Idempotent: only tasks with no approval
// state recorded are touched, and no audit entries are appended
// (migration must not move the audit anchor under a backup).
func (s *Store) migrateOwnerGates() error {
	rows, err := s.db.Query(
		`SELECT task_id, state, sensitivity, assign_payload FROM tasks
		 WHERE classification_reason = '' OR
		       (sensitivity = 'sensitive' AND owner_approval_state = 'not_required'
		        AND state NOT IN ('accepted','rejected','cancelled','outcome_resolved'))`)
	if err != nil {
		return err
	}
	type legacy struct {
		id, state, sensitivity string
		payload                []byte
	}
	var tasks []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.id, &l.state, &l.sensitivity, &l.payload); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range tasks {
		gated := l.sensitivity == string(task.SensitivitySensitive) &&
			l.state != string(TaskAccepted) && l.state != string(TaskRejected) &&
			l.state != string(TaskCancelled) && l.state != string(TaskOutcomeResolved)
		approvalState := string(task.OwnerApprovalNotRequired)
		if gated {
			approvalState = string(task.OwnerApprovalPending)
		}
		payload := l.payload
		var fields map[string]json.RawMessage
		if json.Unmarshal(payload, &fields) == nil && fields != nil {
			set := func(key string, value any) {
				if _, ok := fields[key]; !ok {
					raw, _ := json.Marshal(value)
					fields[key] = raw
				}
			}
			set("classification_reason", "migrated pre-Task-9 classification")
			set("sensitive_actions", []string{})
			set("owner_approval", approvalState)
			set("plan_revision", 1)
			if raw, err := json.Marshal(fields); err == nil {
				payload = raw
			}
		}
		if gated {
			approvalID := "appr-migrated-" + l.id
			if len(approvalID) > 64 {
				approvalID = approvalID[:64]
			}
			if _, err := s.db.Exec(
				`INSERT OR IGNORE INTO owner_approvals (id, kind, subject, task_id,
					categories, detail, requested_by, state, created_at)
				 VALUES (?, ?, ?, ?, '[]', ?, 'migration', ?, ?)`,
				approvalID, ApprovalKindTaskSensitive, l.id, l.id,
				"pre-Task-9 sensitive task parked at owner gate on migration",
				ApprovalPending, nanos(time.Now())); err != nil {
				return err
			}
			if l.state == string(TaskOutcomeUnknown) {
				// Fate evidence must still land: keep the state,
				// approval pending binds the retry.
				if _, err := s.db.Exec(
					`UPDATE tasks SET classification_reason = 'migrated pre-Task-9 classification',
						assign_payload = ?, owner_approval_state = ?, owner_approval_id = ?
					 WHERE task_id = ? AND owner_approval_state = 'not_required'`,
					payload, approvalState, approvalID, l.id); err != nil {
					return err
				}
			} else if _, err := s.db.Exec(
				`UPDATE tasks SET classification_reason = 'migrated pre-Task-9 classification',
					assign_payload = ?, owner_approval_state = ?, owner_approval_id = ?,
					paused_from = state, state = ?
				 WHERE task_id = ? AND owner_approval_state = 'not_required'`,
				payload, approvalState, approvalID,
				string(TaskAwaitingOwnerApproval), l.id); err != nil {
				return err
			}
		} else {
			if _, err := s.db.Exec(
				`UPDATE tasks SET classification_reason = 'migrated pre-Task-9 classification',
					assign_payload = ?
				 WHERE task_id = ? AND classification_reason = ''`,
				payload, l.id); err != nil {
				return err
			}
		}
	}
	return nil
}
