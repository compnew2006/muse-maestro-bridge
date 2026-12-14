package store

// Effects monitor (ADR-0009, phase 2): the deterministic decision
// on a member's proposed effect, recorded append-only with an
// audit event in the same transaction. Rules are tabular, in
// order:
//
//  1. duplicate idempotency key → the original decision stands,
//     returned marked duplicate (effect_duplicate); no new row.
//     The same key with different proposal content is a conflict.
//  2. task paused by the owner or parked at the owner gate →
//     deny, effect_frozen.
//  3. effect type outside the contract's allowed_effects → deny,
//     effect_denied_out_of_contract.
//  4. sensitive effect in the contract → needs_approval,
//     effect_needs_owner_approval. Per-effect owner approval and
//     its consumption are phase 3; until then a sensitive effect
//     does not proceed on the member's say-so, and a relayed
//     "the owner approved" never counts.
//  5. otherwise → allow.
//
// Only the recorded assignee of a running/repair task may propose
// or confirm, under the contract's context handle and current
// plan revision. The monitor judges effects proposed through the
// bridge only (ADR-0009 honesty limit).

import (
	"database/sql"
	"errors"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// EffectRecord is one row of the effects log plus its
// confirmation state.
type EffectRecord struct {
	ID             int64
	TaskID         string
	EnvelopeID     string
	From           string
	EffectType     task.EffectType
	Description    string
	Target         string
	IdempotencyKey string
	Decision       task.EffectDecisionKind
	Code           task.ErrorCode
	Rule           string
	At             time.Time
	Confirmed      bool
	Receipt        string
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
	// handle mismatch, confirming a non-allowed effect): no
	// effect row is written for a refused proposal.
	Refusal string
}

func (o EffectOutcome) DecisionPayload() task.EffectDecision {
	code := o.Record.Code
	if o.Duplicate && (o.Record.Decision != task.EffectAllow || o.Record.Confirmed) {
		// A confirmed allow is spent: the duplicate must not read
		// as a fresh execution right (phase 3 inherits this path
		// for sensitive one-effect-once approvals).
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
	COALESCE(c.receipt, '')`

func scanEffect(row interface{ Scan(...any) error }) (EffectRecord, error) {
	var r EffectRecord
	var at int64
	if err := row.Scan(&r.ID, &r.TaskID, &r.EnvelopeID, &r.From,
		&r.EffectType, &r.Description, &r.Target, &r.IdempotencyKey,
		&r.Decision, &r.Code, &r.Rule, &at, &r.Receipt); err != nil {
		return EffectRecord{}, err
	}
	r.At = fromNanos(at)
	r.Confirmed = r.Receipt != ""
	return r, nil
}

func effectByKeyTx(tx *sql.Tx, taskID, key string) (EffectRecord, bool, error) {
	r, err := scanEffect(tx.QueryRow(
		`SELECT `+effectColumns+` FROM effects e
		 LEFT JOIN effect_confirmations c ON c.effect_seq = e.seq
		 WHERE e.task_id = ? AND e.idempotency_key = ?`, taskID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return EffectRecord{}, false, nil
	}
	return r, err == nil, err
}

func effectByIDTx(tx *sql.Tx, id int64) (EffectRecord, bool, error) {
	r, err := scanEffect(tx.QueryRow(
		`SELECT `+effectColumns+` FROM effects e
		 LEFT JOIN effect_confirmations c ON c.effect_seq = e.seq
		 WHERE e.seq = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return EffectRecord{}, false, nil
	}
	return r, err == nil, err
}

// Effects returns a task's effect log, oldest first.
func (s *Store) Effects(taskID string) ([]EffectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT `+effectColumns+` FROM effects e
		 LEFT JOIN effect_confirmations c ON c.effect_seq = e.seq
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
		// Redelivery: the original decision stands, no new row,
		// no second execution right.
		if _, err := appendAuditTx(tx, env.From, "effect.duplicate", t.ID,
			map[string]any{"effect_id": existing.ID, "decision": string(existing.Decision)}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: existing, Duplicate: true}, nil
	}
	if t.State != TaskRunning && t.State != TaskRepair &&
		t.State != TaskPausedOwner && t.State != TaskAwaitingOwnerApproval {
		return effectRefusal(tx, t, env, "effect.refused", "task_not_running", now)
	}

	decision := task.EffectAllow
	var code task.ErrorCode
	rule := "in contract, not sensitive"
	switch {
	case t.State == TaskPausedOwner || t.State == TaskAwaitingOwnerApproval:
		decision, code = task.EffectDeny, task.ErrCodeEffectFrozen
		rule = "task paused or parked at the owner gate"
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
	if _, err := appendAuditTx(tx, env.From, "effect.decision", t.ID,
		map[string]any{
			"effect_id": id, "effect_type": string(p.EffectType),
			"decision": string(decision), "code": string(code),
			"rule": rule, "target": p.Target,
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
		// Idempotent re-confirmation: the first receipt stands.
		if _, err := appendAuditTx(tx, env.From, "effect.duplicate", t.ID,
			map[string]any{"effect_id": record.ID, "decision": string(record.Decision),
				"confirmation": true}, now); err != nil {
			return EffectOutcome{}, err
		}
		return EffectOutcome{Record: record, Duplicate: true}, nil
	}
	if _, err := tx.Exec(
		`INSERT INTO effect_confirmations (effect_seq, task_id, envelope_id, from_member, receipt, at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		record.ID, t.ID, env.ID, env.From, c.Receipt, nanos(now)); err != nil {
		return EffectOutcome{}, err
	}
	if _, err := appendAuditTx(tx, env.From, "effect.confirmed", t.ID,
		map[string]any{"effect_id": record.ID, "effect_type": string(record.EffectType)}, now); err != nil {
		return EffectOutcome{}, err
	}
	record.Confirmed = true
	record.Receipt = c.Receipt
	return EffectOutcome{Record: record}, nil
}
