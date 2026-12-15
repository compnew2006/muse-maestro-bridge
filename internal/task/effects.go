package task

// Effects monitor payloads (ADR-0009, phases 2-3): a member proposes
// an effect before executing it, the maestro decides
// deterministically against the contract's allowed_effects, and
// the member confirms execution with a receipt afterwards. The
// monitor judges effects proposed through the bridge only — the
// honesty limit in ADR-0009 stands.

import (
	"fmt"
	"regexp"
)

// Effect decision outcomes. Closed set, tabular rules in the
// store; no language model in the loop.
type EffectDecisionKind string

const (
	EffectAllow         EffectDecisionKind = "allow"
	EffectDeny          EffectDecisionKind = "deny"
	EffectNeedsApproval EffectDecisionKind = "needs_approval"
)

func (d EffectDecisionKind) Valid() bool {
	switch d {
	case EffectAllow, EffectDeny, EffectNeedsApproval:
		return true
	}
	return false
}

// MaxExecutedEffects is the gate's base bound on a result's
// executed_effects claim length. The effective bound is
// max(MaxExecutedEffects, the task's confirmed-effect count),
// enforced at the gate where the log is known: the log
// accumulates for the task's whole life (repair rounds
// included), so any fixed cap below the confirmed count would
// make a correct result impossible to submit, while a claim
// longer than the log can justify is not accepted before per-id
// lookups. Shape validation here therefore carries no length
// cap of its own.
const MaxExecutedEffects = 1024

// ValidateExecutedEffects checks the shape of a result's
// executed_effects claim (ADR-0009 phase 4): every id a real
// effect-log reference (>= 1), no duplicates. Absent/empty is
// well-formed — it claims nothing; whether the claim matches
// the log (and its length bound) is the maestro gate's
// judgment, not shape. Strict parse (sender side) does not accept a
// malformed claim before sealing; the maestro envelope path
// defers it to the gate (ParseResultForGate), which returns it
// as contract_violation like every other effects-linkage
// failure. A type-malformed claim (strings, fractions, an
// object instead of a list) never reaches the gate: it fails
// strict JSON decoding on both paths, like every other
// type-malformed payload field.
func ValidateExecutedEffects(ids []int64) error {
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id < 1 {
			return fmt.Errorf("task: executed_effects entry %d must be >= 1", id)
		}
		if seen[id] {
			return fmt.Errorf("task: executed_effects lists effect %d twice", id)
		}
		seen[id] = true
	}
	return nil
}

// EffectProposal is an effect.propose payload: what the member
// intends to do, bound to the task contract by its context
// handle. IdempotencyKey is the member-chosen key that makes a
// redelivered proposal the same effect, never a second one.
type EffectProposal struct {
	EffectType     EffectType `json:"effect_type"`
	ContextHandle  string     `json:"context_handle"`
	Description    string     `json:"description"`
	Target         string     `json:"target"`
	IdempotencyKey string     `json:"idempotency_key"`
	PlanRevision   int        `json:"plan_revision"`
}

var effectKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{2,127}$`)

func (p EffectProposal) Validate() error {
	if !p.EffectType.Valid() {
		return fmt.Errorf("task: unknown effect type %q", truncateEcho(string(p.EffectType)))
	}
	if !contextHandlePattern.MatchString(p.ContextHandle) {
		return fmt.Errorf("task: effect context_handle %q is malformed", truncateEcho(p.ContextHandle))
	}
	if err := requireText("effect description", p.Description, MaxReasonBytes); err != nil {
		return err
	}
	if err := requireText("effect target", p.Target, MaxContractEntryBytes); err != nil {
		return err
	}
	if !effectKeyPattern.MatchString(p.IdempotencyKey) {
		return fmt.Errorf("task: effect idempotency_key %q must match [A-Za-z0-9][A-Za-z0-9._:/-]{2,127}",
			truncateEcho(p.IdempotencyKey))
	}
	if p.PlanRevision < 1 {
		return fmt.Errorf("task: effect plan_revision must be >= 1")
	}
	return nil
}

func ParseEffectProposal(payload []byte) (EffectProposal, error) {
	var proposal EffectProposal
	if err := decodeStrict(payload, &proposal); err != nil {
		return EffectProposal{}, err
	}
	if err := proposal.Validate(); err != nil {
		return EffectProposal{}, err
	}
	return proposal, nil
}

// EffectDecision is an effect.decision payload: the maestro's
// deterministic judgment on one proposal. Code is empty on allow;
// on deny/needs-approval it is the structured effect code. A
// duplicate proposal returns the original decision with
// Duplicate=true and code effect_duplicate when it was not an
// allow the member may still act on — see store rules.
type EffectDecision struct {
	EffectID       int64              `json:"effect_id"`
	EffectType     EffectType         `json:"effect_type"`
	Decision       EffectDecisionKind `json:"decision"`
	Code           ErrorCode          `json:"code,omitempty"`
	Detail         string             `json:"detail,omitempty"`
	IdempotencyKey string             `json:"idempotency_key"`
	Duplicate      bool               `json:"duplicate,omitempty"`
	Confirmed      bool               `json:"confirmed,omitempty"`
}

func (d EffectDecision) Validate() error {
	if d.EffectID < 1 {
		return fmt.Errorf("task: effect decision effect_id must be >= 1")
	}
	if !d.EffectType.Valid() {
		return fmt.Errorf("task: unknown effect type %q", truncateEcho(string(d.EffectType)))
	}
	if !d.Decision.Valid() {
		return fmt.Errorf("task: unknown effect decision %q", truncateEcho(string(d.Decision)))
	}
	if d.Code != "" && !d.Code.IsEffectCode() {
		return fmt.Errorf("task: effect decision code %q is not an effect code", truncateEcho(string(d.Code)))
	}
	if d.Decision == EffectAllow && d.Code != "" && d.Code != ErrCodeEffectDuplicate {
		return fmt.Errorf("task: allow decision carries decline code %q", d.Code)
	}
	if err := optionalText("effect decision detail", d.Detail, MaxReasonBytes); err != nil {
		return err
	}
	if !effectKeyPattern.MatchString(d.IdempotencyKey) {
		return fmt.Errorf("task: effect decision idempotency_key is malformed")
	}
	return nil
}

func ParseEffectDecision(payload []byte) (EffectDecision, error) {
	var decision EffectDecision
	if err := decodeStrict(payload, &decision); err != nil {
		return EffectDecision{}, err
	}
	if err := decision.Validate(); err != nil {
		return EffectDecision{}, err
	}
	return decision, nil
}

// EffectConfirmation is an effect.confirm payload: the member's
// execution receipt for an allowed effect, referencing the
// effect record by id and idempotency key.
type EffectConfirmation struct {
	EffectID       int64  `json:"effect_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Receipt        string `json:"receipt"`
	PlanRevision   int    `json:"plan_revision"`
}

func (c EffectConfirmation) Validate() error {
	if c.EffectID < 1 {
		return fmt.Errorf("task: effect confirmation effect_id must be >= 1")
	}
	if !effectKeyPattern.MatchString(c.IdempotencyKey) {
		return fmt.Errorf("task: effect confirmation idempotency_key is malformed")
	}
	if err := requireText("effect receipt", c.Receipt, MaxReasonBytes); err != nil {
		return err
	}
	if c.PlanRevision < 1 {
		return fmt.Errorf("task: effect confirmation plan_revision must be >= 1")
	}
	return nil
}

func ParseEffectConfirmation(payload []byte) (EffectConfirmation, error) {
	var confirmation EffectConfirmation
	if err := decodeStrict(payload, &confirmation); err != nil {
		return EffectConfirmation{}, err
	}
	if err := confirmation.Validate(); err != nil {
		return EffectConfirmation{}, err
	}
	return confirmation, nil
}
