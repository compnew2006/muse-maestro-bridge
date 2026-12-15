package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// SensitiveAction is one item of the owner-approved sensitive list
// (ADR-0006, approved as written 2026-12-12 23:39). A task carrying
// any of these is sensitive by itself, whatever classification the
// maestro declared, and waits for recorded owner approval before
// execution — including while the owner sleeps.
type SensitiveAction string

const (
	SensitiveMoney              SensitiveAction = "money"
	SensitiveSecretsPermissions SensitiveAction = "secrets_permissions"
	SensitiveIrreversible       SensitiveAction = "irreversible_delete_overwrite"
	SensitiveExternalSend       SensitiveAction = "external_send_publish"
	SensitiveProductionSettings SensitiveAction = "production_settings_deploy"
	SensitiveDisclosureLegal    SensitiveAction = "disclosure_legal_commitment"
	SensitiveNeverRetryUnknown  SensitiveAction = "never_auto_retry_unresolved"
)

func (a SensitiveAction) Valid() bool {
	switch a {
	case SensitiveMoney, SensitiveSecretsPermissions, SensitiveIrreversible,
		SensitiveExternalSend, SensitiveProductionSettings,
		SensitiveDisclosureLegal, SensitiveNeverRetryUnknown:
		return true
	}
	return false
}

// NormalizeSensitiveActions validates, deduplicates, and sorts a
// sensitive-action list so records and payloads compare canonically.
func NormalizeSensitiveActions(actions []SensitiveAction) ([]SensitiveAction, error) {
	seen := map[SensitiveAction]bool{}
	out := []SensitiveAction{}
	for _, action := range actions {
		if !action.Valid() {
			return nil, fmt.Errorf("task: unknown sensitive action %q", action)
		}
		if !seen[action] {
			seen[action] = true
			out = append(out, action)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// OwnerApprovalState is the gate state carried in an assign payload
// and recorded on the task. Sensitive work is pending until the
// owner approves; the assign envelope is only sent once approved.
type OwnerApprovalState string

const (
	OwnerApprovalNotRequired OwnerApprovalState = "not_required"
	OwnerApprovalPending     OwnerApprovalState = "pending"
	OwnerApprovalApproved    OwnerApprovalState = "approved"
	OwnerApprovalRejected    OwnerApprovalState = "rejected"
	// OwnerApprovalSuperseded is a store-record state only (a
	// pending request replaced or mooted); it never appears in
	// an assign payload.
	OwnerApprovalSuperseded OwnerApprovalState = "superseded"
)

func (s OwnerApprovalState) Valid() bool {
	switch s {
	case OwnerApprovalNotRequired, OwnerApprovalPending,
		OwnerApprovalApproved, OwnerApprovalRejected:
		return true
	}
	return false
}

// OverrideAction is a relayed owner override (owner.override,
// maestro → member). ADR-0006: the envelope proves the maestro
// claims the owner intervened, not the intervention itself, so the
// action set is the safe direction only — pause, narrow, note to the maestro.
// Approve/resume/widen/lower are not representable here at all.
type OverrideAction string

const (
	OverridePause    OverrideAction = "pause"
	OverrideNarrow   OverrideAction = "narrow"
	OverrideEscalate OverrideAction = "escalate"
)

func (a OverrideAction) Valid() bool {
	switch a {
	case OverridePause, OverrideNarrow, OverrideEscalate:
		return true
	}
	return false
}

// OwnerOverride is the strict owner.override payload. NarrowedScope
// is required for narrow and outside the agreed scope otherwise: a relayed claim
// may only ever shrink the work.
type OwnerOverride struct {
	Action        OverrideAction `json:"action"`
	Detail        string         `json:"detail"`
	NarrowedScope string         `json:"narrowed_scope,omitempty"`
}

// ParseOwnerOverride strictly decodes a relayed override payload.
func ParseOwnerOverride(payload []byte) (OwnerOverride, error) {
	var override OwnerOverride
	if err := decodeStrict(payload, &override); err != nil {
		return OwnerOverride{}, err
	}
	if !override.Action.Valid() {
		return OwnerOverride{}, fmt.Errorf(
			"task: relayed owner override action %q refused; relayed claims may only pause, narrow, or raise it with the maestro — never approve, resume, widen, or lower",
			override.Action)
	}
	if err := requireText("detail", override.Detail, MaxReasonBytes); err != nil {
		return OwnerOverride{}, err
	}
	if override.Action == OverrideNarrow {
		if err := requireText("narrowed_scope", override.NarrowedScope, MaxScopeBytes); err != nil {
			return OwnerOverride{}, err
		}
	} else if strings.TrimSpace(override.NarrowedScope) != "" {
		return OwnerOverride{}, fmt.Errorf("task: narrowed_scope is only for action narrow")
	}
	return override, nil
}

// DirectAction is what the owner ordered directly in a member's own
// chat, as reported by that member to the maestro. Direct is the
// highest authority (ADR-0006): it may pause, narrow, resume,
// cancel, approve or reject sensitive work, or lower sensitivity.
// The report itself is a skill-level agreement — the bridge cannot
// see the owner's chat — and the record says who reported it.
type DirectAction string

const (
	DirectPause            DirectAction = "pause"
	DirectNarrow           DirectAction = "narrow"
	DirectResume           DirectAction = "resume"
	DirectCancel           DirectAction = "cancel"
	DirectApproveSensitive DirectAction = "approve_sensitive"
	DirectRejectSensitive  DirectAction = "reject_sensitive"
	DirectLowerSensitivity DirectAction = "lower_sensitivity"
	DirectEscalate         DirectAction = "escalate"
)

func (a DirectAction) Valid() bool {
	switch a {
	case DirectPause, DirectNarrow, DirectResume, DirectCancel,
		DirectApproveSensitive, DirectRejectSensitive,
		DirectLowerSensitivity, DirectEscalate:
		return true
	}
	return false
}

// Note to the maestro kinds with strict shapes (Task 9). Other note to the maestro kinds
// (lifecycle notices, refusals) keep the free-form notice shape.
const (
	EscalateOwnerApproval       = "owner-approval"
	EscalateOwnerOverrideDirect = "owner-override-direct"
	EscalateSensitivityRaise    = "sensitivity-raise"
)

// Note to the maestro is the strict shape for owner-gate maestro notes a member
// sends the maestro: an approval request at the gate, a direct
// owner intervention report, or a sensitivity raise. TaskID binds
// it to the task record; the envelope task_id must match. Code is
// the optional structured reason (result-error or blocker
// category, ADR-0008); the maestro carries it into the task
// event and audit record.
type Escalate struct {
	Kind             string            `json:"kind"`
	TaskID           string            `json:"task_id"`
	Detail           string            `json:"detail"`
	Needs            string            `json:"needs,omitempty"`
	Code             ErrorCode         `json:"code,omitempty"`
	Action           DirectAction      `json:"action,omitempty"`
	NarrowedScope    string            `json:"narrowed_scope,omitempty"`
	Sensitivity      Sensitivity       `json:"sensitivity,omitempty"`
	SensitiveActions []SensitiveAction `json:"sensitive_actions,omitempty"`
}

// EscalateKind reports the kind field of a note to the maestro payload
// without validating the rest, so callers can route strict kinds
// to ParseEscalate and leave notices free-form.
func EscalateKind(payload []byte) string {
	var probe struct {
		Kind string `json:"kind"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if err := dec.Decode(&probe); err != nil {
		return ""
	}
	return probe.Kind
}

// IsOwnerEscalateKind reports whether kind carries a strict
// owner-gate shape.
func IsOwnerEscalateKind(kind string) bool {
	switch kind {
	case EscalateOwnerApproval, EscalateOwnerOverrideDirect, EscalateSensitivityRaise:
		return true
	}
	return false
}

// ParseEscalate strictly decodes an owner-gate note to the maestro payload.
func ParseEscalate(payload []byte) (Escalate, error) {
	var raw struct {
		Kind             string             `json:"kind"`
		TaskID           string             `json:"task_id"`
		Detail           string             `json:"detail"`
		Needs            string             `json:"needs,omitempty"`
		Code             ErrorCode          `json:"code,omitempty"`
		Action           DirectAction       `json:"action,omitempty"`
		NarrowedScope    string             `json:"narrowed_scope,omitempty"`
		Sensitivity      Sensitivity        `json:"sensitivity,omitempty"`
		SensitiveActions *[]SensitiveAction `json:"sensitive_actions,omitempty"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return Escalate{}, err
	}
	if !IsOwnerEscalateKind(raw.Kind) {
		return Escalate{}, fmt.Errorf("task: note to the maestro kind %q has no strict owner-gate shape", raw.Kind)
	}
	if err := requireText("task_id", raw.TaskID, 128); err != nil {
		return Escalate{}, err
	}
	if err := requireText("detail", raw.Detail, MaxReasonBytes); err != nil {
		return Escalate{}, err
	}
	if err := optionalText("needs", raw.Needs, MaxReasonBytes); err != nil {
		return Escalate{}, err
	}
	if raw.Code != "" && !raw.Code.IsEscalateCode() {
		return Escalate{}, fmt.Errorf(
			"task: maestro-note code %q is not a result-error or blocker code", raw.Code)
	}
	esc := Escalate{
		Kind: raw.Kind, TaskID: raw.TaskID, Detail: raw.Detail,
		Needs: raw.Needs, Code: raw.Code, Action: raw.Action,
		NarrowedScope: raw.NarrowedScope, Sensitivity: raw.Sensitivity,
	}
	if raw.SensitiveActions != nil {
		actions, err := NormalizeSensitiveActions(*raw.SensitiveActions)
		if err != nil {
			return Escalate{}, err
		}
		esc.SensitiveActions = actions
	}
	switch raw.Kind {
	case EscalateOwnerApproval:
		if len(esc.SensitiveActions) == 0 {
			return Escalate{}, fmt.Errorf(
				"task: owner-approval request must name the sensitive actions waiting")
		}
		if raw.Action != "" || raw.Sensitivity != "" || raw.NarrowedScope != "" {
			return Escalate{}, fmt.Errorf("task: owner-approval request carries no action/sensitivity/narrowed_scope")
		}
	case EscalateSensitivityRaise:
		if raw.Action != "" || raw.Sensitivity != "" || raw.NarrowedScope != "" {
			return Escalate{}, fmt.Errorf("task: sensitivity-raise carries no action/sensitivity/narrowed_scope")
		}
	case EscalateOwnerOverrideDirect:
		if !raw.Action.Valid() {
			return Escalate{}, fmt.Errorf("task: direct owner action %q is not representable", raw.Action)
		}
		if raw.Action == DirectNarrow {
			if err := requireText("narrowed_scope", raw.NarrowedScope, MaxScopeBytes); err != nil {
				return Escalate{}, err
			}
		} else if strings.TrimSpace(raw.NarrowedScope) != "" {
			return Escalate{}, fmt.Errorf("task: narrowed_scope is only for direct action narrow")
		}
		if raw.Action == DirectLowerSensitivity {
			if raw.Sensitivity != SensitivityNormal && raw.Sensitivity != SensitivityLarge {
				return Escalate{}, fmt.Errorf(
					"task: direct lower_sensitivity needs sensitivity normal|large, got %q", raw.Sensitivity)
			}
		} else if raw.Sensitivity != "" {
			return Escalate{}, fmt.Errorf("task: sensitivity is only for direct action lower_sensitivity")
		}
	}
	return esc, nil
}
