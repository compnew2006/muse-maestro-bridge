package store

// Effects monitor (ADR-0009, phases 2–3): the deterministic
// decision on a member's proposed effect, recorded append-only
// with an audit event in the same transaction. Rules are
// tabular, in order:
//
//  1. duplicate idempotency key → the original effect stands,
//     returned marked duplicate; no new row, no second approval
//     request. The same key with different proposal content is
//     a conflict. Exception: an unconfirmed sensitive effect
//     under an active freeze returns deny effect_frozen, never
//     a stale allow; a confirmed allow is spent and its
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
// decision; the effective decision derives from the append-only
// effect_owner_decisions row. Confirming during an active
// freeze is refused and audited (effect_frozen); the member
// re-confirms after the owner unfreezes — the approval is not
// consumed by the refused confirmation.
//
// Only the recorded assignee of a running/repair task may propose
// or confirm, under the contract's context handle and current
// plan revision. The monitor judges effects proposed through the
// bridge only (ADR-0009 honesty limit).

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
	// Refusal is set when the proposal/confirmation itself was
	// refused (not the assignee, task not running, stale plan,
	// handle mismatch, confirming a non-allowed effect,
	// confirming under an active freeze): no effect row is
	// written for a refused proposal.
	Refusal string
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
	COALESCE(d.decision, '')`

const effectFrom = ` FROM effects e
	LEFT JOIN effect_confirmations c ON c.effect_seq = e.seq
	LEFT JOIN owner_approvals a
		ON a.kind = 'effect' AND a.subject = 'effect:' || e.seq
	LEFT JOIN effect_owner_decisions d ON d.effect_seq = e.seq`

func scanEffect(row interface{ Scan(...any) error }) (EffectRecord, error) {
	var r EffectRecord
	var at int64
	if err := row.Scan(&r.ID, &r.TaskID, &r.EnvelopeID, &r.From,
		&r.EffectType, &r.Description, &r.Target, &r.IdempotencyKey,
		&r.Decision, &r.Code, &r.Rule, &at, &r.Receipt,
		&r.ApprovalID, &r.ApprovalState, &r.OwnerDecision); err != nil {
		return EffectRecord{}, err
	}
	r.At = fromNanos(at)
	r.Confirmed = r.Receipt != ""
	r.OriginalDecision = r.Decision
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
		return EffectOutcome{Refusal: "task_not_found"}, nil
	}
	if event.Proposal != nil {
		return proposeEffectTx(tx, t, env, *event.Proposal, now)
	}
	return confirmEffectTx(tx, t, env, *event.Confirmation, now)
}

func effectRefusal(tx *sql.Tx, t Task, env protocol.Envelope, kind, refusal string, now time.Time) (EffectOutcome, error) {
	if _, err := appendAuditTx(tx, env.From, kind, t.ID,
		map[string]any{"refusal": refusal, "envelope_id": env.ID}, now); err != nil {
		return EffectOutcome{}, err
	}
	return EffectOutcome{Refusal: refusal}, nil
}

// effectApprovalKey binds a one-effect-once approval to the exact
// effect it covers; confirmation re-checks it before consuming.
type effectApprovalKey struct {
	EffectID       int64  `json:"effect_id"`
	EffectType     string `json:"effect_type"`
	Target         string `json:"target"`
	Description    string `json:"description"`
	IdempotencyKey string `json:"idempotency_key"`
	Member         string `json:"member"`
}

func proposeEffectTx(tx *sql.Tx, t Task, env protocol.Envelope, p task.EffectProposal, now time.Time) (EffectOutcome, error) {
	if t.Assignee != env.From {
		return effectRefusal(tx, t, env, "effect.refused", "not_assignee", now)
	}
	contract, _ := EffectiveContract(t)
	if p.ContextHandle != contract.ContextHandle {
		return effectRefusal(tx, t, env, "effect.refused", "context_handle_mismatch", now)
	}
	if p.PlanRevision != t.PlanRevision {
		return effectRefusal(tx, t, env, "effect.refused", "stale_plan", now)
	}
	if existing, found, err := effectByKeyTx(tx, t.ID, p.IdempotencyKey); err != nil {
		return EffectOutcome{}, err
	} else if found {
		if existing.EffectType != p.EffectType ||
			existing.Description != p.Description ||
			existing.Target != p.Target ||
			existing.From != env.From {
			// Audited refusal, never silent: key reuse with
			// different content is exactly what the log is for.
			return effectRefusal(tx, t, env, "effect.refused", "idempotency_conflict", now)
		}
		// Redelivery / re-proposal: the original effect stands,
		// no new row and no second approval request. After the
		// owner approves, this is how the member receives the
		// allow for the same effect. An active freeze overrides
		// any stale allow for an unconfirmed sensitive effect.
		record := existing
		if record.EffectType.Sensitive() && !record.Confirmed {
			frozen, scope, err := effectFrozenTx(tx, env.From, t.ID)
			if err != nil {
				return EffectOutcome{}, err
			}
			if frozen {
				record.Decision, record.Code = task.EffectDeny, task.ErrCodeEffectFrozen
				record.Rule = "effects frozen by owner (" + scope + " scope); stop until unfrozen"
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
		return effectRefusal(tx, t, env, "effect.refused", "task_not_running", now)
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
		// One approval request, bound to this effect alone:
		// subject effect:<id> so another effect's request on
		// the same task can never supersede or spend it.
		key, _ := json.Marshal(effectApprovalKey{
			EffectID: id, EffectType: string(p.EffectType),
			Target: p.Target, Description: p.Description,
			IdempotencyKey: p.IdempotencyKey, Member: env.From,
		})
		detail := fmt.Sprintf("effect %d (%s) on task %s by %s: %s -> %s (key %s); "+
			"one-effect-once owner approval, consumed by execution",
			id, p.EffectType, t.ID, env.From, p.Description, p.Target, p.IdempotencyKey)
		req, err := createApprovalTx(tx, ApprovalKindEffect,
			fmt.Sprintf("effect:%d", id), t.ID, string(key),
			p.EffectType.SensitiveActionsFor(), detail, env.From, now)
		if err != nil {
			return EffectOutcome{}, err
		}
		approvalID = req.ID
	}
	if _, err := appendAuditTx(tx, env.From, "effect.decision", t.ID,
		map[string]any{
			"effect_id": id, "effect_type": string(p.EffectType),
			"decision": string(decision), "code": string(code),
			"rule": rule, "target": p.Target, "approval_id": approvalID,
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
		return effectRefusal(tx, t, env, "effect.confirm_refused", "not_assignee", now)
	}
	if c.PlanRevision != t.PlanRevision {
		return effectRefusal(tx, t, env, "effect.confirm_refused", "stale_plan", now)
	}
	record, found, err := effectByIDTx(tx, c.EffectID)
	if err != nil {
		return EffectOutcome{}, err
	}
	if !found || record.TaskID != t.ID || record.IdempotencyKey != c.IdempotencyKey {
		return effectRefusal(tx, t, env, "effect.confirm_refused", "effect_not_found", now)
	}
	if record.Decision != task.EffectAllow {
		return effectRefusal(tx, t, env, "effect.confirm_refused", "effect_not_allowed", now)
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
	if record.EffectType.Sensitive() {
		// Freeze beats an unconsumed approval at confirmation
		// too: refused and audited, approval not consumed;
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
			return EffectOutcome{Record: record, Refusal: "effect_frozen"}, nil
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
			return effectRefusal(tx, t, env, "effect.confirm_refused", "approval_not_live", now)
		}
		var key effectApprovalKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil ||
			key.EffectID != record.ID || key.EffectType != string(record.EffectType) ||
			key.Target != record.Target || key.Description != record.Description ||
			key.IdempotencyKey != record.IdempotencyKey || key.Member != record.From {
			return effectRefusal(tx, t, env, "effect.confirm_refused", "approval_binding_mismatch", now)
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
