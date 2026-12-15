package store

// Effects monitor (ADR-0009, phases 2–4): the deterministic
// decision on a member's proposed effect, recorded append-only
// with an audit event in the same transaction. Rules are
// tabular, in order:
//
//  1. duplicate idempotency key → the original effect stands,
//     returned marked duplicate; no new effects row. The same
//     key with different proposal content is a conflict.
//     Exceptions, all for unconfirmed effects: an active freeze
//     (sensitive), an owner pause/gate, a terminal task, or a
//     plan revision changed since owner approval returns deny
//     effect_frozen, never a stale allow — an approval does not
//     survive the stop. A transient deny (freeze/pause/gate)
//     whose cause is gone is re-decided on re-proposal
//     (append-only effect_redecisions; a sensitive effect then
//     gets its approval request), so the key is never bricked
//     by a lifted stop. A confirmed allow is spent and its
//     duplicate carries effect_duplicate.
//  2. task paused by the owner or parked at the owner gate →
//     deny, effect_frozen.
//  3. active owner freeze (global/member/task) → deny,
//     effect_frozen, for sensitive (external) effects only;
//     read_only/internal_write stay allowed so investigation
//     is never frozen. Freeze beats any earlier unconsumed
//     approval.
//  4. effect type outside the contract's allowed_effects →
//     deny, effect_denied_out_of_contract.
//  5. sensitive effect in the contract → needs_approval,
//     effect_needs_owner_approval, and a one-effect-once owner
//     approval request bound to this effect is recorded. The
//     owner decides it (CLI/direct trust limit as elsewhere; a
//     relayed claim never counts): approved makes the effective
//     decision allow for this effect only, rejected makes it
//     deny effect_owner_rejected. The member re-proposes with
//     the same idempotency key after approval to receive the
//     allow; confirmation consumes the approval in the same
//     transaction, so it can never be spent twice or on
//     another effect, class, or window.
//  6. otherwise → allow.
//
// The effects row is append-only and keeps its original
// decision; the effective decision derives from the latest
// append-only redecision, overridden by the owner's decision.
// Confirming during an active freeze, owner pause/gate, or on
// a terminal task is not accepted and audited (effect_frozen); the
// member re-confirms after the stop lifts — the approval is
// not consumed by the refused confirmation. An approval binds
// the plan revision and context handle it was granted under;
// a narrowing that bumps the revision makes it unspendable
// and the member proposes a new effect for a fresh approval.
//
// Only the recorded assignee of a running/repair task may propose,
// under the contract's context handle and current plan revision;
// only the proposer may confirm their own effect, and only while
// the task is in its execution phase (running/repair/stuck/
// outcome_unknown — never once a result is in review, where a
// fresh confirmation would go around the gate). Phase 4 links the
// verification gate to this log: a result's executed_effects
// claim must match it in both directions
// (verifyExecutedEffectsTx, judged in applyResultTx after
// VerifyResult passes; an honest error result is exempt).
// The monitor judges effects proposed through the bridge only
// (ADR-0009 honesty limit).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// EffectRecord is one row of the effects log plus its
// confirmation and owner-approval state. Decision/Code are the
// effective decision (derived from the owner decision when one
// exists); OriginalDecision is what the monitor recorded at
// proposal time and never changes.
type EffectRecord struct {
	ID               int64
	TaskID           string
	EnvelopeID       string
	From             string
	EffectType       task.EffectType
	Description      string
	Target           string
	IdempotencyKey   string
	Decision         task.EffectDecisionKind
	OriginalDecision task.EffectDecisionKind
	Code             task.ErrorCode
	Rule             string
	At               time.Time
	Confirmed        bool
	Receipt          string
	// ApprovalID/ApprovalState name the one-effect-once owner
	// approval bound to this effect, "" when none was requested.
	// OwnerDecision is "approved"/"rejected" once decided.
	ApprovalID    string
	ApprovalState string
	OwnerDecision string
}

// EffectEvent is the parsed effect.propose/effect.confirm content
// of an envelope addressed to the maestro, applied inside the
// accept transaction (see AcceptOptions).
type EffectEvent struct {
	Proposal     *task.EffectProposal
	Confirmation *task.EffectConfirmation
}

// EffectOutcome is the monitor's judgment, for the maestro to
// relay to the member as effect.decision.
type EffectOutcome struct {
	Record    EffectRecord
	Duplicate bool
	// Decline is set when the proposal/confirmation itself was
	// refused (not the assignee, task not running, stale plan,
	// handle mismatch, confirming a non-allowed effect,
	// confirming under an active freeze): no effect row is
	// written for a refused proposal.
	Decline string
}

func (o EffectOutcome) DecisionPayload() task.EffectDecision {
	code := o.Record.Code
	if o.Duplicate && o.Record.Confirmed {
		// A confirmed allow is spent: the duplicate must not
		// read as a fresh execution right. Other duplicates
		// keep their effective decision code (needs-approval,
		// owner-rejected, frozen, out-of-contract) so the
		// member sees the standing reason, with Duplicate set.
		code = task.ErrCodeEffectDuplicate
	}
	return task.EffectDecision{
		EffectID:       o.Record.ID,
		EffectType:     o.Record.EffectType,
		Decision:       o.Record.Decision,
		Code:           code,
		Detail:         o.Record.Rule,
		IdempotencyKey: o.Record.IdempotencyKey,
		Duplicate:      o.Duplicate,
		Confirmed:      o.Record.Confirmed,
	}
}

const effectColumns = `e.seq, e.task_id, e.envelope_id, e.from_member,
	e.effect_type, e.description, e.target, e.idempotency_key,
	e.decision, e.code, e.rule, e.at,
	COALESCE(c.receipt, ''), COALESCE(a.id, ''), COALESCE(a.state, ''),
	COALESCE(d.decision, ''), COALESCE(r.decision, ''),
	COALESCE(r.code, ''), COALESCE(r.rule, '')`

const effectFrom = ` FROM effects e
	LEFT JOIN effect_confirmations c ON c.effect_seq = e.seq
	LEFT JOIN owner_approvals a
		ON a.rowid = (SELECT MAX(rowid) FROM owner_approvals
			WHERE kind = 'effect' AND subject = 'effect:' || e.seq)
	LEFT JOIN effect_owner_decisions d ON d.effect_seq = e.seq
	LEFT JOIN effect_redecisions r
		ON r.seq = (SELECT MAX(seq) FROM effect_redecisions
			WHERE effect_seq = e.seq)`

func scanEffect(row interface{ Scan(...any) error }) (EffectRecord, error) {
	var r EffectRecord
	var at int64
	var redecision, redecisionRule string
	var redecisionCode task.ErrorCode
	if err := row.Scan(&r.ID, &r.TaskID, &r.EnvelopeID, &r.From,
		&r.EffectType, &r.Description, &r.Target, &r.IdempotencyKey,
		&r.Decision, &r.Code, &r.Rule, &at, &r.Receipt,
		&r.ApprovalID, &r.ApprovalState, &r.OwnerDecision,
		&redecision, &redecisionCode, &redecisionRule); err != nil {
		return EffectRecord{}, err
	}
	r.At = fromNanos(at)
	r.Confirmed = r.Receipt != ""
	r.OriginalDecision = r.Decision
	if redecision != "" {
		// Latest redecision replaces the transient original;
		// the owner's decision below still wins over both.
		r.Decision = task.EffectDecisionKind(redecision)
		r.Code, r.Rule = redecisionCode, redecisionRule
	}
	switch r.OwnerDecision {
	case "approved":
		r.Decision, r.Code = task.EffectAllow, ""
		r.Rule = "owner approved this effect once (approval " + r.ApprovalID + ")"
	case "rejected":
		r.Decision, r.Code = task.EffectDeny, task.ErrCodeEffectOwnerRejected
		r.Rule = "owner rejected this effect (approval " + r.ApprovalID + ")"
	}
	return r, nil
}

func effectByKeyTx(tx *sql.Tx, taskID, key string) (EffectRecord, bool, error) {
	r, err := scanEffect(tx.QueryRow(
		`SELECT `+effectColumns+effectFrom+`
		 WHERE e.task_id = ? AND e.idempotency_key = ?`, taskID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return EffectRecord{}, false, nil
	}
	return r, err == nil, err
}

func effectByIDTx(tx *sql.Tx, id int64) (EffectRecord, bool, error) {
	r, err := scanEffect(tx.QueryRow(
		`SELECT `+effectColumns+effectFrom+` WHERE e.seq = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return EffectRecord{}, false, nil
	}
	return r, err == nil, err
}

// Effects returns a task's effect log, oldest first, with
// effective decisions and approval state.
func (s *Store) Effects(taskID string) ([]EffectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT `+effectColumns+effectFrom+`
		 WHERE e.task_id = ? ORDER BY e.seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EffectRecord
	for rows.Next() {
		r, err := scanEffect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// verifyExecutedEffectsTx is the gate-to-effects linkage
// (ADR-0009 phase 4), judged inside the result-accept
// transaction after VerifyResult passes: the result's
// executed_effects claim must match this task's effect log in
// both directions. Every claimed id must exist, belong to this
// task, carry an effective allow decision (owner approval and
// redecisions included, via scanEffect), and be confirmed by
// receipt; every confirmed effect of this task must be claimed
// — an executed effect the result does not declare returns it
// just as a fabricated claim does. Absent/empty claims nothing
// and passes exactly as before when nothing is confirmed
// (legacy results and pre-phase-4 members do not break); with
// confirmed effects on the log, absence is the undeclared case
// above. A claimed-side mismatch names the first offending
// effect; the undeclared side enumerates every undeclared
// confirmed id (bounded, with a count when truncated) so a
// successor assignee who cannot see a predecessor's log learns
// the whole list from one return instead of one false commit
// per effect. Claim length is bounded by max(MaxExecutedEffects,
// confirmed count): a correct claim is always admissible however
// large the log grew, while a fabricated mega-list is not accepted
// before any per-id lookup. Honesty limit unchanged: an effect
// executed off-bridge and never proposed is invisible here —
// review and the log are the second line, not this check.
func verifyExecutedEffectsTx(tx *sql.Tx, taskID string, claimed []int64) (detail string, ok bool, err error) {
	confirmed, err := confirmedEffectIDsTx(tx, taskID)
	if err != nil {
		return "", false, err
	}
	if bound := max(task.MaxExecutedEffects, len(confirmed)); len(claimed) > bound {
		return fmt.Sprintf(
			"task: executed_effects has %d entries, cap is %d",
			len(claimed), bound), false, nil
	}
	if err := task.ValidateExecutedEffects(claimed); err != nil {
		return err.Error(), false, nil
	}
	claimedSet := make(map[int64]bool, len(claimed))
	for _, id := range claimed {
		claimedSet[id] = true
		record, found, err := effectByIDTx(tx, id)
		if err != nil {
			return "", false, err
		}
		switch {
		case !found:
			return fmt.Sprintf(
				"executed_effects claims effect %d, which is not in the effect log", id), false, nil
		case record.TaskID != taskID:
			// Name the effect and the reason, not the other
			// task: the claim is the member's to fix either way.
			return fmt.Sprintf(
				"executed_effects claims effect %d, which belongs to a different task", id), false, nil
		case record.Decision != task.EffectAllow:
			reason := string(record.Decision)
			if record.Code != "" {
				reason += " (" + string(record.Code) + ")"
			}
			return fmt.Sprintf(
				"executed_effects claims effect %d, whose decision is %s, not allow",
				id, reason), false, nil
		case !record.Confirmed:
			return fmt.Sprintf(
				"executed_effects claims effect %d, which was allowed but has no confirmation receipt",
				id), false, nil
		}
	}
	var undeclared []int64
	for _, id := range confirmed {
		if !claimedSet[id] {
			undeclared = append(undeclared, id)
		}
	}
	if len(undeclared) > 0 {
		return undeclaredEffectsDetail(undeclared), false, nil
	}
	return "", true, nil
}

// confirmedEffectIDsTx lists a task's confirmed effect ids,
// oldest first.
func confirmedEffectIDsTx(tx *sql.Tx, taskID string) ([]int64, error) {
	rows, err := tx.Query(
		`SELECT e.seq FROM effects e
		 JOIN effect_confirmations c ON c.effect_seq = e.seq
		 WHERE e.task_id = ? ORDER BY e.seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// undeclaredEffectsDetail names every undeclared confirmed
// effect so the member can declare them all in one resubmission,
// bounded well inside MaxGateDetailBytes: ids are listed while
// they fit, the rest collapse into a count.
func undeclaredEffectsDetail(undeclared []int64) string {
	var b strings.Builder
	if len(undeclared) == 1 {
		fmt.Fprintf(&b, "confirmed effect %d is not declared in executed_effects",
			undeclared[0])
		return b.String()
	}
	b.WriteString("confirmed effects ")
	listed := 0
	for _, id := range undeclared {
		entry := fmt.Sprintf("%d", id)
		if listed > 0 {
			entry = ", " + entry
		}
		// Reserve room for the closing count/suffix.
		if b.Len()+len(entry) > task.MaxGateDetailBytes-80 {
			break
		}
		b.WriteString(entry)
		listed++
	}
	if listed < len(undeclared) {
		fmt.Fprintf(&b, ", and %d more (%d total)",
			len(undeclared)-listed, len(undeclared))
	}
	b.WriteString(" are not declared in executed_effects")
	return b.String()
}

// --- Freeze (ADR-0009 phase 3) ---

// Freeze scopes. Global freezes every sensitive effect; member
// and task narrow it. Subject is "" for global, the member name
// or task ID otherwise.
const (
	FreezeScopeGlobal = "global"
	FreezeScopeMember = "member"
	FreezeScopeTask   = "task"
)

// EffectFreeze is one freeze/unfreeze event, or an active freeze
// derived from the latest event for its scope+subject.
type EffectFreeze struct {
	Scope   string
	Subject string
	Action  string // freeze | unfreeze
	Actor   string
	Reason  string
	At      time.Time
}

// FreezeEffects records an owner freeze. Only actor "owner"
// freezes; the event and its audit entry land in one
// transaction. Re-freezing an already frozen scope records
// another event; the state is the latest event either way.
func (s *Store) FreezeEffects(scope, subject, actor, reason string, now time.Time) (EffectFreeze, error) {
	return s.setEffectFreeze(scope, subject, "freeze", actor, reason, now)
}

// UnfreezeEffects records an owner unfreeze — the only way a
// freeze lifts.
func (s *Store) UnfreezeEffects(scope, subject, actor, reason string, now time.Time) (EffectFreeze, error) {
	return s.setEffectFreeze(scope, subject, "unfreeze", actor, reason, now)
}

func (s *Store) setEffectFreeze(scope, subject, action, actor, reason string, now time.Time) (EffectFreeze, error) {
	if err := requireNow(now); err != nil {
		return EffectFreeze{}, err
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return EffectFreeze{}, fmt.Errorf("store: effect %s requires a reason of at most 512 bytes", action)
	}
	switch scope {
	case FreezeScopeGlobal:
		subject = ""
	case FreezeScopeMember, FreezeScopeTask:
		if strings.TrimSpace(subject) == "" {
			return EffectFreeze{}, fmt.Errorf("store: effect %s scope %s requires a subject", action, scope)
		}
	default:
		return EffectFreeze{}, fmt.Errorf("store: unknown effect freeze scope %q", scope)
	}
	freeze := EffectFreeze{Scope: scope, Subject: subject, Action: action,
		Actor: actor, Reason: reason, At: now.UTC()}
	err := s.withTxAudited(func(tx *sql.Tx) error {
		if actor != "owner" {
			if _, err := appendAuditTx(tx, actor, "effect.freeze_refused", freezeSubject(scope, subject),
				map[string]any{"scope": scope, "subject": subject, "action": action,
					"refusal": "not_owner"}, now); err != nil {
				return err
			}
			return &rejection{fmt.Errorf(
				"%w: only the owner may %s effects, not %q", ErrOwnerGate, action, actor)}
		}
		if scope == FreezeScopeMember {
			if _, found, err := getMemberTx(tx, subject); err != nil {
				return err
			} else if !found {
				return &rejection{fmt.Errorf("%w: %s", protocol.ErrUnknownMember, subject)}
			}
		}
		if scope == FreezeScopeTask {
			if _, found, err := getTaskTx(tx, subject); err != nil {
				return err
			} else if !found {
				return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, subject)}
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO effect_freezes (scope, subject, action, actor, reason, at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			scope, subject, action, actor, reason, nanos(now)); err != nil {
			return err
		}
		kind := "effect.frozen"
		if action == "unfreeze" {
			kind = "effect.unfrozen"
		}
		_, err := appendAuditTx(tx, actor, kind, freezeSubject(scope, subject),
			map[string]any{"scope": scope, "subject": subject, "reason": reason}, now)
		return err
	})
	return freeze, err
}

func freezeSubject(scope, subject string) string {
	if scope == FreezeScopeGlobal {
		return "effects:global"
	}
	return "effects:" + scope + ":" + subject
}

// ActiveEffectFreezes returns the freezes currently in force:
// the latest event per scope+subject where that event is a
// freeze, oldest first.
func (s *Store) ActiveEffectFreezes() ([]EffectFreeze, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT scope, subject, action, actor, reason, at FROM effect_freezes
		 WHERE seq IN (SELECT MAX(seq) FROM effect_freezes GROUP BY scope, subject)
		   AND action = 'freeze'
		 ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EffectFreeze
	for rows.Next() {
		var f EffectFreeze
		var at int64
		if err := rows.Scan(&f.Scope, &f.Subject, &f.Action, &f.Actor, &f.Reason, &at); err != nil {
			return nil, err
		}
		f.At = fromNanos(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// effectFrozenTx reports whether an active freeze covers this
// member/task, naming the narrowest matching scope.
func effectFrozenTx(tx *sql.Tx, member, taskID string) (bool, string, error) {
	for _, scopeSubject := range [][2]string{
		{FreezeScopeTask, taskID},
		{FreezeScopeMember, member},
		{FreezeScopeGlobal, ""},
	} {
		var action string
		err := tx.QueryRow(
			`SELECT action FROM effect_freezes
			 WHERE scope = ? AND subject = ? ORDER BY seq DESC LIMIT 1`,
			scopeSubject[0], scopeSubject[1]).Scan(&action)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, "", err
		}
		if action == "freeze" {
			return true, scopeSubject[0], nil
		}
	}
	return false, "", nil
}

// --- Proposal / confirmation ---

// applyEffectEventTx applies one proposal/confirmation inside the
// accept transaction: authenticated sender, exactly once.
func applyEffectEventTx(tx *sql.Tx, env protocol.Envelope, event EffectEvent, now time.Time) (EffectOutcome, error) {
	t, found, err := getTaskTx(tx, env.TaskID)
	if err != nil {
		return EffectOutcome{}, err
	}
	if !found {
		if _, err := appendAuditTx(tx, env.From, "effect.refused", env.TaskID,
			map[string]any{"refusal": "task_not_found", "envelope_id": env.ID}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Decline: "task_not_found"}, nil
	}
	if event.Proposal != nil {
		return proposeEffectTx(tx, t, env, *event.Proposal, now)
	}
	return confirmEffectTx(tx, t, env, *event.Confirmation, now)
}

func effectDecline(tx *sql.Tx, t Task, env protocol.Envelope, kind, decline string, now time.Time) (EffectOutcome, error) {
	if _, err := appendAuditTx(tx, env.From, kind, t.ID,
		map[string]any{"refusal": decline, "envelope_id": env.ID}, now); err != nil {
		return EffectOutcome{}, err
	}
	return EffectOutcome{Decline: decline}, nil
}

// effectApprovalKey binds a one-effect-once approval to the exact
// effect it covers, under the plan revision and context handle
// it was granted in; confirmation re-checks every field before
// consuming, so a narrowing that bumps the revision makes the
// approval unspendable (propose a new effect instead).
type effectApprovalKey struct {
	EffectID       int64  `json:"effect_id"`
	EffectType     string `json:"effect_type"`
	Target         string `json:"target"`
	Description    string `json:"description"`
	IdempotencyKey string `json:"idempotency_key"`
	Member         string `json:"member"`
	PlanRevision   int    `json:"plan_revision"`
	ContextHandle  string `json:"context_handle"`
}

// createEffectApprovalTx records the one-effect-once approval
// request for an effect, bound to that effect alone: subject
// effect:<id> so another effect's request on the same task can
// never supersede or spend it.
func createEffectApprovalTx(tx *sql.Tx, t Task, effectID int64,
	effectType task.EffectType, description, target, idempotencyKey,
	member, contextHandle string, planRevision int,
	now time.Time) (ApprovalRequest, error) {
	key, _ := json.Marshal(effectApprovalKey{
		EffectID: effectID, EffectType: string(effectType),
		Target: target, Description: description,
		IdempotencyKey: idempotencyKey, Member: member,
		PlanRevision: planRevision, ContextHandle: contextHandle,
	})
	detail := fmt.Sprintf("effect %d (%s) on task %s by %s: %s -> %s (key %s); "+
		"one-effect-once owner approval under plan revision %d, consumed by execution",
		effectID, effectType, t.ID, member, description, target,
		idempotencyKey, planRevision)
	return createApprovalTx(tx, ApprovalKindEffect,
		fmt.Sprintf("effect:%d", effectID), t.ID, string(key),
		effectType.SensitiveActionsFor(), detail, member, now)
}

// effectTaskBlocked reports whether the task state itself stops
// effects regardless of contract, freeze, or approval: owner
// pause, owner gate, or a terminal state. An approval never
// survives the stop.
func effectTaskBlocked(t Task) bool {
	switch t.State {
	case TaskPausedOwner, TaskAwaitingOwnerApproval,
		TaskAccepted, TaskRejected, TaskCancelled, TaskOutcomeResolved:
		return true
	}
	return false
}

// effectExecutionPhase reports whether the task is still in the
// executor's execution phase, with the result gate still ahead:
// running/repair normally, and stuck/outcome_unknown, where a
// confirmation can still be declared in the result that revives
// or resolves the task. Every other state is past or before
// execution — assigned (not accepted yet), awaiting_review /
// awaiting_tiebreak / noted to the maestro_owner (a result already passed
// the gate), awaiting assignment, pause/gate, terminal — and
// neither confirmation nor a duplicate proposal re-issuing an
// allow may land there: an effect confirmed after the result
// entered review would be executed-and-confirmed yet undeclared
// in the reviewed result, go arounding the phase-4 gate. A repair
// verdict returns the task to repair and execution resumes;
// refused confirmations consume nothing.
func effectExecutionPhase(t Task) bool {
	switch t.State {
	case TaskRunning, TaskRepair, TaskStuck, TaskOutcomeUnknown:
		return true
	}
	return false
}

// approvalPlanStale reports whether an approved effect approval
// was granted under a different plan revision/handle than the
// task now carries (a narrowing bumped the revision).
func approvalPlanStaleTx(tx *sql.Tx, record EffectRecord, t Task, contract task.Contract) (bool, error) {
	if record.ApprovalID == "" || record.ApprovalState != ApprovalApproved {
		return false, nil
	}
	req, found, err := getApprovalTx(tx, record.ApprovalID)
	if err != nil || !found {
		return false, err
	}
	var key effectApprovalKey
	if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
		return true, nil
	}
	return key.PlanRevision != t.PlanRevision ||
		key.ContextHandle != contract.ContextHandle, nil
}

// redecideEffectTx re-decides a transiently denied effect (or
// one whose approval request was superseded) now that the stop
// has lifted: append-only redecision row, fresh approval
// request when the effect is sensitive and in contract. The
// original effects row is never updated.
func redecideEffectTx(tx *sql.Tx, t Task, env protocol.Envelope,
	record EffectRecord, contract task.Contract, now time.Time) (EffectRecord, error) {
	decision := task.EffectAllow
	var code task.ErrorCode
	rule := "re-decided after stop lifted: in contract, not sensitive"
	switch {
	case !contractAllowsEffect(contract, record.EffectType):
		decision, code = task.EffectDeny, task.ErrCodeEffectDeniedOutOfContract
		rule = "re-decided after stop lifted: effect type outside contract allowed_effects"
	case record.EffectType.Sensitive():
		decision, code = task.EffectNeedsApproval, task.ErrCodeEffectNeedsOwnerApproval
		rule = "re-decided after stop lifted: sensitive effect needs recorded owner approval for this effect"
	}
	approvalID := ""
	if decision == task.EffectNeedsApproval {
		req, err := createEffectApprovalTx(tx, t, record.ID, record.EffectType,
			record.Description, record.Target, record.IdempotencyKey,
			record.From, contract.ContextHandle, t.PlanRevision, now)
		if err != nil {
			return EffectRecord{}, err
		}
		approvalID = req.ID
	}
	if _, err := tx.Exec(
		`INSERT INTO effect_redecisions (effect_seq, decision, code, rule, approval_id, at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		record.ID, string(decision), string(code), rule, approvalID, nanos(now)); err != nil {
		return EffectRecord{}, err
	}
	if _, err := appendAuditTx(tx, env.From, "effect.redecision", t.ID,
		map[string]any{"effect_id": record.ID, "decision": string(decision),
			"code": string(code), "rule": rule, "approval_id": approvalID}, now); err != nil {
		return EffectRecord{}, err
	}
	updated, _, err := effectByIDTx(tx, record.ID)
	return updated, err
}

func proposeEffectTx(tx *sql.Tx, t Task, env protocol.Envelope, p task.EffectProposal, now time.Time) (EffectOutcome, error) {
	if t.Assignee != env.From {
		return effectDecline(tx, t, env, "effect.refused", "not_assignee", now)
	}
	contract, _ := EffectiveContract(t)
	if p.ContextHandle != contract.ContextHandle {
		return effectDecline(tx, t, env, "effect.refused", "context_handle_mismatch", now)
	}
	if p.PlanRevision != t.PlanRevision {
		return effectDecline(tx, t, env, "effect.refused", "stale_plan", now)
	}
	if existing, found, err := effectByKeyTx(tx, t.ID, p.IdempotencyKey); err != nil {
		return EffectOutcome{}, err
	} else if found {
		if existing.EffectType != p.EffectType ||
			existing.Description != p.Description ||
			existing.Target != p.Target ||
			existing.From != env.From {
			// Audited decline, never silent: key reuse with
			// different content is exactly what the log is for.
			return effectDecline(tx, t, env, "effect.refused", "idempotency_conflict", now)
		}
		// Redelivery / re-proposal: the original effect stands,
		// no new effects row. After the owner approves, this is
		// how the member receives the allow for the same effect.
		// Stops override any stale allow for an unconfirmed
		// effect: owner pause/gate, terminal task, a task past
		// its execution phase (result already in review — a late
		// owner approval must not re-issue an allow the reviewed
		// result never declared), active freeze (sensitive), or
		// a plan changed since approval. A transient deny whose
		// cause is gone is re-decided.
		record := existing
		if !record.Confirmed {
			switch {
			case effectTaskBlocked(t):
				record.Decision, record.Code = task.EffectDeny, task.ErrCodeEffectFrozen
				record.Rule = "task paused, at the owner gate, or terminal (" +
					string(t.State) + "); approval does not survive the stop"
			case !effectExecutionPhase(t):
				record.Decision, record.Code = task.EffectDeny, task.ErrCodeEffectFrozen
				record.Rule = "task is not in its execution phase (" +
					string(t.State) + "); effects are proposed, executed, " +
					"and confirmed before the result is submitted"
			default:
				frozen, scope, err := effectFrozenTx(tx, env.From, t.ID)
				if err != nil {
					return EffectOutcome{}, err
				}
				stale, err := approvalPlanStaleTx(tx, record, t, contract)
				if err != nil {
					return EffectOutcome{}, err
				}
				switch {
				case frozen && record.EffectType.Sensitive():
					record.Decision, record.Code = task.EffectDeny, task.ErrCodeEffectFrozen
					record.Rule = "effects frozen by owner (" + scope + " scope); stop until unfrozen"
				case stale:
					record.Decision, record.Code = task.EffectDeny, task.ErrCodeEffectFrozen
					record.Rule = "plan changed since owner approval; propose a new effect for a fresh approval"
				case (t.State == TaskRunning || t.State == TaskRepair) &&
					record.OwnerDecision == "" &&
					((record.Decision == task.EffectDeny &&
						record.Code == task.ErrCodeEffectFrozen) ||
						(record.Decision == task.EffectNeedsApproval &&
							record.ApprovalState == ApprovalSuperseded)):
					record, err = redecideEffectTx(tx, t, env, record, contract, now)
					if err != nil {
						return EffectOutcome{}, err
					}
				}
			}
		}
		if _, err := appendAuditTx(tx, env.From, "effect.duplicate", t.ID,
			map[string]any{"effect_id": record.ID, "decision": string(record.Decision),
				"code": string(record.Code), "approval_id": record.ApprovalID}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: record, Duplicate: true}, nil
	}
	if t.State != TaskRunning && t.State != TaskRepair &&
		t.State != TaskPausedOwner && t.State != TaskAwaitingOwnerApproval {
		return effectDecline(tx, t, env, "effect.refused", "task_not_running", now)
	}

	decision := task.EffectAllow
	var code task.ErrorCode
	rule := "in contract, not sensitive"
	frozen, freezeScope, err := effectFrozenTx(tx, env.From, t.ID)
	if err != nil {
		return EffectOutcome{}, err
	}
	switch {
	case t.State == TaskPausedOwner || t.State == TaskAwaitingOwnerApproval:
		decision, code = task.EffectDeny, task.ErrCodeEffectFrozen
		rule = "task paused or parked at the owner gate"
	case frozen && p.EffectType.Sensitive():
		decision, code = task.EffectDeny, task.ErrCodeEffectFrozen
		rule = "effects frozen by owner (" + freezeScope + " scope); stop until unfrozen"
	case !contractAllowsEffect(contract, p.EffectType):
		decision, code = task.EffectDeny, task.ErrCodeEffectDeniedOutOfContract
		rule = "effect type outside contract allowed_effects"
	case p.EffectType.Sensitive():
		decision, code = task.EffectNeedsApproval, task.ErrCodeEffectNeedsOwnerApproval
		rule = "sensitive effect needs recorded owner approval for this effect"
	}

	res, err := tx.Exec(
		`INSERT INTO effects (task_id, envelope_id, from_member, effect_type,
			description, target, idempotency_key, decision, code, rule, at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, env.ID, env.From, string(p.EffectType), p.Description,
		p.Target, p.IdempotencyKey, string(decision), string(code),
		rule, nanos(now))
	if err != nil {
		return EffectOutcome{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return EffectOutcome{}, err
	}
	approvalID := ""
	if decision == task.EffectNeedsApproval {
		req, err := createEffectApprovalTx(tx, t, id, p.EffectType,
			p.Description, p.Target, p.IdempotencyKey, env.From,
			contract.ContextHandle, t.PlanRevision, now)
		if err != nil {
			return EffectOutcome{}, err
		}
		approvalID = req.ID
	}
	if _, err := appendAuditTx(tx, env.From, "effect.decision", t.ID,
		map[string]any{
			"effect_id": id, "effect_type": string(p.EffectType),
			"decision": string(decision), "code": string(code),
			"rule": rule, "approval_id": approvalID,
		}, now); err != nil {
		return EffectOutcome{}, err
	}
	record, _, err := effectByIDTx(tx, id)
	return EffectOutcome{Record: record}, err
}

func contractAllowsEffect(contract task.Contract, effect task.EffectType) bool {
	for _, allowed := range contract.AllowedEffects {
		if allowed == effect {
			return true
		}
	}
	return false
}

func confirmEffectTx(tx *sql.Tx, t Task, env protocol.Envelope, c task.EffectConfirmation, now time.Time) (EffectOutcome, error) {
	if t.Assignee != env.From {
		return effectDecline(tx, t, env, "effect.confirm_refused", "not_assignee", now)
	}
	if c.PlanRevision != t.PlanRevision {
		return effectDecline(tx, t, env, "effect.confirm_refused", "stale_plan", now)
	}
	record, found, err := effectByIDTx(tx, c.EffectID)
	if err != nil {
		return EffectOutcome{}, err
	}
	if !found || record.TaskID != t.ID || record.IdempotencyKey != c.IdempotencyKey {
		return effectDecline(tx, t, env, "effect.confirm_refused", "effect_not_found", now)
	}
	if record.From != env.From {
		// Only the proposer confirms: a successor assignee must
		// not execute-and-confirm a predecessor's effect or spend
		// the one-effect-once approval bound to the predecessor.
		// Legitimate takeover is a fresh proposal (and, for a
		// sensitive effect, a fresh owner approval) in the new
		// assignee's own name.
		return effectDecline(tx, t, env, "effect.confirm_refused", "not_proposer", now)
	}
	if record.Decision != task.EffectAllow {
		return effectDecline(tx, t, env, "effect.confirm_refused", "effect_not_allowed", now)
	}
	if record.Confirmed {
		// Idempotent re-confirmation: the first receipt stands,
		// the approval (if any) was already consumed by it.
		if _, err := appendAuditTx(tx, env.From, "effect.duplicate", t.ID,
			map[string]any{"effect_id": record.ID, "decision": string(record.Decision),
				"confirmation": true}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: record, Duplicate: true}, nil
	}
	if effectTaskBlocked(t) {
		// Pause/gate/terminal beats an unconsumed approval at
		// confirmation too: not accepted and audited, approval not
		// consumed; re-confirm only if the stop lifts (a
		// terminal task never does).
		if _, err := appendAuditTx(tx, env.From, "effect.confirm_refused", t.ID,
			map[string]any{"refusal": "effect_frozen", "effect_id": record.ID,
				"task_state": string(t.State), "envelope_id": env.ID}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: record, Decline: "effect_frozen"}, nil
	}
	if !effectExecutionPhase(t) {
		// Past execution (awaiting_review/tiebreak/noted to the maestro, or
		// not yet accepted): confirming now would create a
		// confirmed effect the submitted result never declared,
		// go arounding the gate. Refused and audited, approval not
		// consumed; a repair verdict returns the task to repair,
		// where confirmation is legitimate again.
		if _, err := appendAuditTx(tx, env.From, "effect.confirm_refused", t.ID,
			map[string]any{"refusal": "task_not_executing", "effect_id": record.ID,
				"task_state": string(t.State), "envelope_id": env.ID}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: record, Decline: "task_not_executing"}, nil
	}
	if record.EffectType.Sensitive() {
		// Freeze beats an unconsumed approval at confirmation
		// too: not accepted and audited, approval not consumed;
		// the member re-confirms after the owner unfreezes.
		frozen, scope, err := effectFrozenTx(tx, env.From, t.ID)
		if err != nil {
			return EffectOutcome{}, err
		}
		if frozen {
			if _, err := appendAuditTx(tx, env.From, "effect.confirm_refused", t.ID,
				map[string]any{"refusal": "effect_frozen", "effect_id": record.ID,
					"freeze_scope": scope, "envelope_id": env.ID}, now); err != nil {
				return EffectOutcome{}, err
			}
			return EffectOutcome{Record: record, Decline: "effect_frozen"}, nil
		}
	}
	if record.ApprovalID != "" {
		// Spend the one-effect-once approval in this same
		// transaction, after re-checking it binds this exact
		// effect. A consumed/rejected/superseded approval
		// never confirms anything again.
		req, found, err := getApprovalTx(tx, record.ApprovalID)
		if err != nil {
			return EffectOutcome{}, err
		}
		if !found || req.Kind != ApprovalKindEffect || req.State != ApprovalApproved {
			return effectDecline(tx, t, env, "effect.confirm_refused", "approval_not_live", now)
		}
		contract, _ := EffectiveContract(t)
		var key effectApprovalKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil ||
			key.EffectID != record.ID || key.EffectType != string(record.EffectType) ||
			key.Target != record.Target || key.Description != record.Description ||
			key.IdempotencyKey != record.IdempotencyKey || key.Member != record.From ||
			key.PlanRevision != t.PlanRevision ||
			key.ContextHandle != contract.ContextHandle {
			return effectDecline(tx, t, env, "effect.confirm_refused", "approval_binding_mismatch", now)
		}
		if _, err := consumeApprovalTx(tx, req.ID, ApprovalKindEffect, now); err != nil {
			return EffectOutcome{}, err
		}
		record.ApprovalState = ApprovalConsumed
	}
	if _, err := tx.Exec(
		`INSERT INTO effect_confirmations (effect_seq, task_id, envelope_id, from_member, receipt, at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		record.ID, t.ID, env.ID, env.From, c.Receipt, nanos(now)); err != nil {
		return EffectOutcome{}, err
	}
	if _, err := appendAuditTx(tx, env.From, "effect.confirmed", t.ID,
		map[string]any{"effect_id": record.ID, "effect_type": string(record.EffectType),
			"approval_id": record.ApprovalID}, now); err != nil {
		return EffectOutcome{}, err
	}
	record.Confirmed = true
	record.Receipt = c.Receipt
	return EffectOutcome{Record: record}, nil
}
