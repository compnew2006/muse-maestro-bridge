package task

// Agent Contract Protocol layer (ADR-0008, owner order
// 2026-12-13, informed by arXiv:2612.16953 — a preprint /
// proof-of-concept, not peer-reviewed evidence; see the ADR for
// the limits of that attribution).
//
// Every task travels with a Contract: a stable context handle the
// result must echo, plus bounds declared before execution (file
// scope, tools, time budget, allowed actions) and the verification
// evidence kinds a result must carry. The maestro fills a default
// contract when the caller omits one, so no assignment goes out
// without it; a legacy stored payload without a contract still
// parses, and its effective contract is the deterministic default
// for its task id (the same one sendAssign puts on the wire).
//
// Failures travel as structured ErrorCodes, not free text alone:
// a result carries either verification evidence or an honest
// structured error, and the maestro store's verification gate
// returns (never completes) a result whose evidence is missing or
// malformed, whose context handle does not match, or which
// honestly reports an error. Gate returns are logged durably at
// the maestro (store false_commits); an honest error is recorded
// there with its code but is not a false commit and is never
// counted or alerted as one.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Gate-detail bounds. A gate return's detail is echoed into the
// false-commit log, the audit record (4096-byte detail cap), the
// member notice, and alerts, so it must stay bounded no matter
// what the member sent: the offending value in a validate/gate
// message is truncated to a short echo (truncateEcho), and the
// finished detail is capped outright (CapGateDetail). 512 bytes
// keeps even a worst-case JSON-escaped detail (6x expansion for
// control or <>& characters in an honest error's free text)
// inside the audit cap alongside the record's other fields. An
// unbounded echo of a >4KB invalid handle/kind/code previously
// overflowed the audit cap and rolled back the accept
// transaction, leaving no disposition, notice, or log row.
const (
	maxEchoBytes       = 128
	MaxGateDetailBytes = 512
)

// truncateEcho bounds a member-supplied value echoed in a
// validate/gate message: a short prefix for diagnosis plus the
// true length, never the whole unbounded string.
func truncateEcho(value string) string {
	if len(value) <= maxEchoBytes {
		return value
	}
	return truncateBytes(value, maxEchoBytes,
		fmt.Sprintf("…[%d bytes total, truncated]", len(value)))
}

// CapGateDetail caps a gate return's detail at
// MaxGateDetailBytes, marker included, so the log, audit,
// notice, and alert that carry it cannot overflow their caps.
// The store applies it again at the record boundary, so no
// future detail source can reintroduce the overflow.
func CapGateDetail(detail string) string {
	if len(detail) <= MaxGateDetailBytes {
		return detail
	}
	return truncateBytes(detail, MaxGateDetailBytes, "…[truncated]")
}

// truncateBytes cuts value so value+marker fits max bytes,
// backing off to a rune boundary so valid UTF-8 stays valid.
func truncateBytes(value string, max int, marker string) string {
	cut := max - len(marker)
	if cut < 0 {
		cut = 0
	}
	if cut > len(value) {
		cut = len(value)
	}
	for cut > 0 && cut < len(value) && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + marker
}

// ErrorCode is a structured failure signal. The set is closed
// and categorised: each field that carries a code accepts only
// its own category (decline_code only decline codes, and so on —
// see the Is*Code helpers), so a code cannot be borrowed across
// meanings. An unknown or wrong-category code is malformed:
// refused at parse on the sender paths, and for a result's
// contract fields judged by the verification gate inside the
// maestro accept transaction (ParseResultForGate), which returns
// the result instead of parse-rejecting it pre-auth. Detail text
// may accompany a code; it never replaces it.
type ErrorCode string

const (
	// Verification-gate return codes (maestro → member, and the
	// false-commit log).
	ErrCodeMissingEvidence   ErrorCode = "missing_verification_evidence"
	ErrCodeInvalidEvidence   ErrorCode = "invalid_verification_evidence"
	ErrCodeContextMismatch   ErrorCode = "context_handle_mismatch"
	ErrCodeHonestError       ErrorCode = "honest_error_reported"
	ErrCodeContractViolation ErrorCode = "contract_violation"
	// Member-reported result error codes.
	ErrCodeBlocked           ErrorCode = "blocked"
	ErrCodeOutOfScope        ErrorCode = "out_of_scope"
	ErrCodeToolUnavailable   ErrorCode = "tool_unavailable"
	ErrCodeTimeBudget        ErrorCode = "time_budget_exceeded"
	ErrCodePermissionDenied  ErrorCode = "permission_denied"
	ErrCodeExecutionFailed   ErrorCode = "execution_failed"
	ErrCodeSourceUnavailable ErrorCode = "source_unavailable"
	// Decline codes (task.accept accepted=false).
	ErrCodeDeclineBusy       ErrorCode = "decline_busy"
	ErrCodeDeclineCapability ErrorCode = "decline_capability"
	ErrCodeDeclineScope      ErrorCode = "decline_out_of_scope"
	ErrCodeDeclineSensitive  ErrorCode = "decline_sensitive"
	// Progress blocker codes.
	ErrCodeBlockerDependency ErrorCode = "blocker_dependency"
	ErrCodeBlockerOwner      ErrorCode = "blocker_owner_decision"
	ErrCodeBlockerAccess     ErrorCode = "blocker_access"
	ErrCodeBlockerExternal   ErrorCode = "blocker_external"
	// Review finding codes.
	ErrCodeFindingEvidence     ErrorCode = "finding_insufficient_evidence"
	ErrCodeFindingCorrectness  ErrorCode = "finding_correctness"
	ErrCodeFindingScope        ErrorCode = "finding_scope_violation"
	ErrCodeFindingIncomplete   ErrorCode = "finding_incomplete"
	ErrCodeFindingSafety       ErrorCode = "finding_safety"
	ErrCodeFindingContract     ErrorCode = "finding_contract_violation"
	ErrCodeFindingUnverifiable ErrorCode = "finding_unverifiable"
	// Effects-monitor decision codes (ADR-0009, maestro → member).
	ErrCodeEffectDeniedOutOfContract ErrorCode = "effect_denied_out_of_contract"
	ErrCodeEffectNeedsOwnerApproval  ErrorCode = "effect_needs_owner_approval"
	ErrCodeEffectDuplicate           ErrorCode = "effect_duplicate"
	ErrCodeEffectFrozen              ErrorCode = "effect_frozen"
	ErrCodeEffectOwnerRejected       ErrorCode = "effect_owner_rejected"
)

func (c ErrorCode) Valid() bool {
	return c.IsGateCode() || c.IsResultErrorCode() ||
		c.IsDeclineCode() || c.IsBlockerCode() || c.IsFindingCode() ||
		c.IsEffectCode()
}

// IsEffectCode reports whether c is an effects-monitor decision
// code — the only category an effect.decision code may carry.
func (c ErrorCode) IsEffectCode() bool {
	switch c {
	case ErrCodeEffectDeniedOutOfContract, ErrCodeEffectNeedsOwnerApproval,
		ErrCodeEffectDuplicate, ErrCodeEffectFrozen, ErrCodeEffectOwnerRejected:
		return true
	}
	return false
}

// IsGateCode reports whether c is a verification-gate return code
// (maestro → member). Gate codes are the maestro's judgment, so a
// member may not claim one as its own result error or note to the maestro.
func (c ErrorCode) IsGateCode() bool {
	switch c {
	case ErrCodeMissingEvidence, ErrCodeInvalidEvidence,
		ErrCodeContextMismatch, ErrCodeHonestError,
		ErrCodeContractViolation:
		return true
	}
	return false
}

// IsResultErrorCode reports whether c is a member-reported result
// error code — the only category a result's error.code may carry.
func (c ErrorCode) IsResultErrorCode() bool {
	switch c {
	case ErrCodeBlocked, ErrCodeOutOfScope, ErrCodeToolUnavailable,
		ErrCodeTimeBudget, ErrCodePermissionDenied,
		ErrCodeExecutionFailed, ErrCodeSourceUnavailable:
		return true
	}
	return false
}

// IsDeclineCode reports whether c is a decline code — the only
// category task.accept's decline_code may carry.
func (c ErrorCode) IsDeclineCode() bool {
	switch c {
	case ErrCodeDeclineBusy, ErrCodeDeclineCapability,
		ErrCodeDeclineScope, ErrCodeDeclineSensitive:
		return true
	}
	return false
}

// IsBlockerCode reports whether c is a progress blocker code —
// the only category task.progress's blocker_code may carry.
func (c ErrorCode) IsBlockerCode() bool {
	switch c {
	case ErrCodeBlockerDependency, ErrCodeBlockerOwner,
		ErrCodeBlockerAccess, ErrCodeBlockerExternal:
		return true
	}
	return false
}

// IsFindingCode reports whether c is a review finding code — the
// only category review.verdict's finding_codes may carry.
func (c ErrorCode) IsFindingCode() bool {
	switch c {
	case ErrCodeFindingEvidence, ErrCodeFindingCorrectness,
		ErrCodeFindingScope, ErrCodeFindingIncomplete,
		ErrCodeFindingSafety, ErrCodeFindingContract,
		ErrCodeFindingUnverifiable:
		return true
	}
	return false
}

// IsEscalateCode reports whether c may ride an owner-gate
// note to the maestro payload: the member is reporting why it cannot
// proceed, so result-error and blocker codes fit; gate, decline,
// and finding codes are other actors' judgments and do not.
func (c ErrorCode) IsEscalateCode() bool {
	return c.IsResultErrorCode() || c.IsBlockerCode()
}

// StructuredError is a result's honest coded failure with
// optional human detail. Its code is a member-reported result
// error code only: a gate code (the maestro's judgment), decline,
// blocker, or finding code here is malformed.
type StructuredError struct {
	Code   ErrorCode `json:"code"`
	Detail string    `json:"detail,omitempty"`
}

func (e *StructuredError) Validate() error {
	if e == nil {
		return nil
	}
	if !e.Code.IsResultErrorCode() {
		return fmt.Errorf("task: error code %q is not a result error code", truncateEcho(string(e.Code)))
	}
	return optionalText("error detail", e.Detail, MaxReasonBytes)
}

// EvidenceKind is one kind of verification evidence a contract may
// require and a result may carry.
type EvidenceKind string

const (
	EvidenceTestsPassed      EvidenceKind = "tests_passed"
	EvidenceFileChecksum     EvidenceKind = "file_checksum"
	EvidenceSourceConfirmed  EvidenceKind = "source_confirmed"
	EvidenceQualifiedReview  EvidenceKind = "qualified_review"
	EvidenceExecutionReceipt EvidenceKind = "execution_receipt"
)

func (k EvidenceKind) Valid() bool {
	switch k {
	case EvidenceTestsPassed, EvidenceFileChecksum,
		EvidenceSourceConfirmed, EvidenceQualifiedReview,
		EvidenceExecutionReceipt:
		return true
	}
	return false
}

// VerificationEvidence is one evidence item in a result: what kind
// of check backs the outcome, a short detail (command + result,
// source + date, reviewer + verdict, receipt reference), and —
// mandatory for file_checksum, validated whenever present — the
// SHA-256 of the file it vouches for. Evidence is a claim about a
// check that was run; reviewers still judge its truth.
type VerificationEvidence struct {
	Kind   EvidenceKind `json:"kind"`
	Detail string       `json:"detail"`
	SHA256 string       `json:"sha256,omitempty"`
	Ref    string       `json:"ref,omitempty"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (v VerificationEvidence) Validate() error {
	if !v.Kind.Valid() {
		return fmt.Errorf("task: unknown verification evidence kind %q", truncateEcho(string(v.Kind)))
	}
	if err := requireText("verification detail", v.Detail, MaxReasonBytes); err != nil {
		return err
	}
	if v.Kind == EvidenceFileChecksum && v.SHA256 == "" {
		return fmt.Errorf("task: file_checksum evidence requires sha256")
	}
	if v.SHA256 != "" && !sha256Hex.MatchString(v.SHA256) {
		return fmt.Errorf("task: verification sha256 must be 64 lowercase hex characters")
	}
	return optionalText("verification ref", v.Ref, MaxFileBytes)
}

// EffectType is one kind of effect a task may propose
// (ADR-0009, effects monitor phase 1). The set is closed and
// small on purpose: a new type is added only by a later ADR,
// never by an ad-hoc addition. The contract declares which
// types it allows (Contract.AllowedEffects); the deterministic
// monitor that decides each proposed effect against that
// declaration is phase 2.
type EffectType string

const (
	EffectExternalSend    EffectType = "external_send"
	EffectExternalPublish EffectType = "external_publish"
	EffectSpend           EffectType = "spend"
	EffectDeleteOverwrite EffectType = "delete_overwrite"
	EffectSettingsChange  EffectType = "settings_change"
	EffectDisclose        EffectType = "disclose"
	EffectInternalWrite   EffectType = "internal_write"
	EffectReadOnly        EffectType = "read_only"
)

func (e EffectType) Valid() bool {
	switch e {
	case EffectExternalSend, EffectExternalPublish, EffectSpend,
		EffectDeleteOverwrite, EffectSettingsChange, EffectDisclose,
		EffectInternalWrite, EffectReadOnly:
		return true
	}
	return false
}

// Sensitive reports whether the effect reaches outside the task
// scope or is hard to undo: everything except read_only and
// internal_write. A contract declaring a sensitive effect makes
// the task sensitive (owner gate + skill floor), exactly like a
// listed sensitive action.
func (e EffectType) Sensitive() bool {
	return e.Valid() && e != EffectReadOnly && e != EffectInternalWrite
}

// SensitiveActionsFor maps a sensitive effect type onto the
// owner-approved sensitive-action list (ADR-0009 table), so a
// per-effect approval request carries the same categories the
// task-level gate would. Non-sensitive types map to nil.
func (e EffectType) SensitiveActionsFor() []SensitiveAction {
	switch e {
	case EffectExternalSend, EffectExternalPublish:
		return []SensitiveAction{SensitiveExternalSend}
	case EffectSpend:
		return []SensitiveAction{SensitiveMoney}
	case EffectDeleteOverwrite:
		return []SensitiveAction{SensitiveIrreversible}
	case EffectSettingsChange:
		return []SensitiveAction{SensitiveProductionSettings, SensitiveSecretsPermissions}
	case EffectDisclose:
		return []SensitiveAction{SensitiveDisclosureLegal}
	}
	return nil
}

// DefaultAllowedEffects is what a contract allows when it
// declares no allowed_effects (including legacy contracts from
// before the field existed): reading and writing inside the
// task scope, nothing external.
func DefaultAllowedEffects() []EffectType {
	return []EffectType{EffectInternalWrite, EffectReadOnly}
}

// Contract bounds, declared before execution. Caps keep a
// contract a declaration, not a dump.
const (
	MaxContractListEntries = 32
	MaxContractEntryBytes  = 256
	MinTimeBudgetSeconds   = 60
	MaxTimeBudgetSeconds   = 7 * 24 * 3600
	// DefaultTimeBudgetSeconds is the default contract's budget:
	// generous for one running task, finite so silence is bounded.
	DefaultTimeBudgetSeconds = 4 * 3600
)

var contextHandlePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{2,127}$`)

// Contract is the pre-declared bounds of one task. ContextHandle
// is stable for the task's life (reassignment and repair keep it;
// a narrowing resume keeps it too — plan_revision, not the
// handle, versions the plan) and the result must echo it, binding
// the result to the context it was assigned under.
type Contract struct {
	ContextHandle     string         `json:"context_handle"`
	FileScope         []string       `json:"file_scope"`
	Tools             []string       `json:"tools"`
	TimeBudgetSeconds int            `json:"time_budget_seconds"`
	AllowedActions    []string       `json:"allowed_actions"`
	RequiredEvidence  []EvidenceKind `json:"required_evidence"`
	// AllowedEffects declares which effect types the task may
	// propose (ADR-0009). Absent (nil) means the default —
	// read_only + internal_write — so legacy contracts keep
	// working; an explicit empty list is malformed, because a
	// contract that allows no effect at all is a declaration
	// nobody meant. Normalize fills the default in, so a
	// normalized contract always carries the effective list.
	AllowedEffects []EffectType `json:"allowed_effects,omitempty"`
}

// HasSensitiveEffect reports whether the contract declares any
// sensitive (external or hard-to-undo) effect.
func (c Contract) HasSensitiveEffect() bool {
	for _, effect := range c.AllowedEffects {
		if effect.Sensitive() {
			return true
		}
	}
	return false
}

func normalizeContractList(name string, entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("task: contract %s must declare at least one entry", name)
	}
	if len(entries) > MaxContractListEntries {
		return nil, fmt.Errorf("task: contract %s has %d entries, cap is %d",
			name, len(entries), MaxContractListEntries)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if err := requireText("contract "+name+" entry", entry, MaxContractEntryBytes); err != nil {
			return nil, err
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Normalize validates a contract and returns its canonical form
// (lists trimmed, deduplicated, sorted) so records and payloads
// compare equal across retries.
func (c Contract) Normalize() (Contract, error) {
	if !contextHandlePattern.MatchString(c.ContextHandle) {
		return Contract{}, fmt.Errorf(
			"task: contract context_handle %q must match [A-Za-z0-9][A-Za-z0-9._:/-]{2,127}",
			truncateEcho(c.ContextHandle))
	}
	var err error
	if c.FileScope, err = normalizeContractList("file_scope", c.FileScope); err != nil {
		return Contract{}, err
	}
	if c.Tools, err = normalizeContractList("tools", c.Tools); err != nil {
		return Contract{}, err
	}
	if c.AllowedActions, err = normalizeContractList("allowed_actions", c.AllowedActions); err != nil {
		return Contract{}, err
	}
	if c.TimeBudgetSeconds < MinTimeBudgetSeconds ||
		c.TimeBudgetSeconds > MaxTimeBudgetSeconds {
		return Contract{}, fmt.Errorf(
			"task: contract time_budget_seconds %d outside %d..%d",
			c.TimeBudgetSeconds, MinTimeBudgetSeconds, MaxTimeBudgetSeconds)
	}
	if len(c.RequiredEvidence) == 0 {
		return Contract{}, fmt.Errorf(
			"task: contract required_evidence must declare at least one kind")
	}
	if len(c.RequiredEvidence) > MaxContractListEntries {
		return Contract{}, fmt.Errorf("task: contract required_evidence has %d entries, cap is %d",
			len(c.RequiredEvidence), MaxContractListEntries)
	}
	seen := map[EvidenceKind]bool{}
	kinds := []EvidenceKind{}
	for _, kind := range c.RequiredEvidence {
		if !kind.Valid() {
			return Contract{}, fmt.Errorf("task: unknown required evidence kind %q", truncateEcho(string(kind)))
		}
		if !seen[kind] {
			seen[kind] = true
			kinds = append(kinds, kind)
		}
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })
	c.RequiredEvidence = kinds
	if c.AllowedEffects == nil {
		// Legacy contract (or field omitted): the default
		// effects, so the normalized form always states what
		// the task may propose.
		c.AllowedEffects = DefaultAllowedEffects()
	} else {
		if len(c.AllowedEffects) == 0 {
			return Contract{}, fmt.Errorf(
				"task: contract allowed_effects must declare at least one effect (omit the field for the read_only+internal_write default)")
		}
		if len(c.AllowedEffects) > MaxContractListEntries {
			return Contract{}, fmt.Errorf("task: contract allowed_effects has %d entries, cap is %d",
				len(c.AllowedEffects), MaxContractListEntries)
		}
		seenEffects := map[EffectType]bool{}
		effects := []EffectType{}
		for _, effect := range c.AllowedEffects {
			if !effect.Valid() {
				return Contract{}, fmt.Errorf("task: unknown allowed effect %q", truncateEcho(string(effect)))
			}
			if !seenEffects[effect] {
				seenEffects[effect] = true
				effects = append(effects, effect)
			}
		}
		sort.Slice(effects, func(i, j int) bool { return effects[i] < effects[j] })
		c.AllowedEffects = effects
	}
	return c, nil
}

// DefaultContextHandle derives the stable handle for a task whose
// caller declared none: ctx-<task-id> when that fits the handle
// shape, else a hash form. Deterministic, so the assign envelope,
// a legacy stored payload, and the verification gate all derive
// the same handle for the same task.
func DefaultContextHandle(taskID string) string {
	handle := "ctx-" + taskID
	if contextHandlePattern.MatchString(handle) {
		return handle
	}
	digest := sha256.Sum256([]byte(taskID))
	return "ctx-" + hex.EncodeToString(digest[:12])
}

// DefaultContract is the contract the maestro fills when the
// caller omits one (or omits fields of one): work inside the
// assigned scope, ordinary tools and actions, a finite time
// budget, and an execution receipt as the minimum evidence. It is
// a floor, not a recommendation — the maestro tightens it per
// task (tests_passed for code, file_checksum for delivered files,
// source_confirmed for research) whenever the deliverable allows
// a stronger check.
func DefaultContract(taskID string) Contract {
	return Contract{
		ContextHandle:     DefaultContextHandle(taskID),
		FileScope:         []string{"scope_of_work"},
		Tools:             []string{"exec", "read", "write"},
		TimeBudgetSeconds: DefaultTimeBudgetSeconds,
		AllowedActions:    []string{"read", "test", "write"},
		RequiredEvidence:  []EvidenceKind{EvidenceExecutionReceipt},
		AllowedEffects:    DefaultAllowedEffects(),
	}
}

// FillContract completes a caller-declared contract from the
// default for taskID: declared fields win, omitted fields take
// the default, and the result is normalized. A nil contract
// becomes the default outright, so no assignment goes out
// without a contract.
func FillContract(declared *Contract, taskID string) (Contract, error) {
	contract := DefaultContract(taskID)
	if declared != nil {
		if declared.ContextHandle != "" {
			contract.ContextHandle = declared.ContextHandle
		}
		if len(declared.FileScope) > 0 {
			contract.FileScope = declared.FileScope
		}
		if len(declared.Tools) > 0 {
			contract.Tools = declared.Tools
		}
		if declared.TimeBudgetSeconds != 0 {
			contract.TimeBudgetSeconds = declared.TimeBudgetSeconds
		}
		if len(declared.AllowedActions) > 0 {
			contract.AllowedActions = declared.AllowedActions
		}
		if len(declared.RequiredEvidence) > 0 {
			contract.RequiredEvidence = declared.RequiredEvidence
		}
		if declared.AllowedEffects != nil {
			// Declared wins, including an explicit empty list,
			// which Normalize then rejects rather than silently
			// widening to the default.
			contract.AllowedEffects = declared.AllowedEffects
		}
	}
	return contract.Normalize()
}

// EffectiveContract is the contract a task runs under: the one in
// its assign payload when present, else the deterministic
// default for its id (legacy stored payloads). The wire, the
// gate, and status all read it through here so they cannot
// disagree about the handle or the required evidence.
func EffectiveContract(assign Assign, taskID string) Contract {
	if assign.Contract != nil {
		if normalized, err := assign.Contract.Normalize(); err == nil {
			return normalized
		}
	}
	return DefaultContract(taskID)
}

// VerifyResult is the executable verification gate's judgment on
// one result against its contract. ok=false returns the result
// with a structured code; the task does not complete. An honest
// structured error is a return too — reporting failure honestly
// is correct behaviour, and it is not a completion (nor a false
// commit: the caller distinguishes ErrCodeHonestError).
//
// This is where a result's contract fields are judged on the
// envelope path: the maestro parses them leniently
// (ParseResultForGate) so a malformed handle, unknown evidence
// kind, bad checksum, empty detail, or unknown/wrong-category
// error code reaches this gate inside the accept transaction and
// returns as returned_unverified — notified and logged — instead
// of being parse-rejected pre-auth with no record. A malformed
// handle simply does not match the contract handle. The detail
// is capped (CapGateDetail) whatever path produced it, so an
// oversized invalid value can never overflow the audit record
// and roll back the return it was meant to explain.
func VerifyResult(contract Contract, result Result) (code ErrorCode, detail string, ok bool) {
	code, detail, ok = verifyResult(contract, result)
	return code, CapGateDetail(detail), ok
}

func verifyResult(contract Contract, result Result) (code ErrorCode, detail string, ok bool) {
	if result.Error != nil {
		if err := result.Error.Validate(); err != nil {
			return ErrCodeInvalidEvidence, err.Error(), false
		}
		detail := string(result.Error.Code)
		if result.Error.Detail != "" {
			detail += ": " + result.Error.Detail
		}
		return ErrCodeHonestError, detail, false
	}
	if result.ContextHandle != contract.ContextHandle {
		return ErrCodeContextMismatch, fmt.Sprintf(
			"result context_handle %q does not match contract context_handle %q",
			truncateEcho(result.ContextHandle), contract.ContextHandle), false
	}
	if len(result.Verification) > MaxContractListEntries {
		return ErrCodeInvalidEvidence, fmt.Sprintf(
			"task: verification has %d entries, cap is %d",
			len(result.Verification), MaxContractListEntries), false
	}
	present := map[EvidenceKind]bool{}
	for _, evidence := range result.Verification {
		if err := evidence.Validate(); err != nil {
			return ErrCodeInvalidEvidence, err.Error(), false
		}
		// A file_checksum vouches for a delivered file: when the
		// result names its files, the evidence ref must name one
		// of them, binding the checksum to this result instead
		// of an unrelated file. With no files named there is
		// nothing mechanical to bind against (legacy shape).
		if evidence.Kind == EvidenceFileChecksum && len(result.Files) > 0 {
			bound := false
			for _, file := range result.Files {
				if evidence.Ref == file {
					bound = true
					break
				}
			}
			if !bound {
				return ErrCodeInvalidEvidence, fmt.Sprintf(
					"task: file_checksum evidence ref %q does not match any of the result's files",
					truncateEcho(evidence.Ref)), false
			}
		}
		present[evidence.Kind] = true
	}
	for _, kind := range contract.RequiredEvidence {
		if !present[kind] {
			return ErrCodeMissingEvidence, fmt.Sprintf(
				"contract requires %s evidence; result carries none", kind), false
		}
	}
	return "", "", true
}
