// Package task is the task-lifecycle payload contract (Tasks 7-9):
// the strict shapes for task.assign / task.accept / task.progress /
// task.result, review.request / review.verdict, the relayed
// owner.override and the owner-gate note to the maestro shapes, the sensitivity
// classification (reason + approved-list actions, Task 9) and
// side-effect classes the maestro records at assignment, and the
// assignment modes (named member by default, or the available queue).
//
// Payloads travel sealed to the recipient, so structure is
// validated at the two ends that can read them — the sender before
// sealing and the recipient after opening — exactly like the
// RoMem-lite memory shapes. The maestro is the lifecycle record:
// assign flows maestro → member, accept/progress/result flow
// member → maestro, and the maestro service does not accept the reverse
// directions so no transition happens off-record.
package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
)

// ErrInvalidPayload marks a task payload that fails its strict
// shape or travels in a direction the lifecycle does not allow:
// answered with a clear note at whichever end can read it, audited as a
// rejection, never queued as work and never a state transition.
var ErrInvalidPayload = errors.New("task: invalid payload")

// Payload size caps. A task brief and a result are working
// documents, not dumps; anything larger belongs in files (Task 10),
// and the mailbox envelope cap binds first anyway.
const (
	MaxTitleBytes          = 200
	MaxGoalBytes           = 4000
	MaxScopeBytes          = 4000
	MaxDeliverableBytes    = 2000
	MaxReasonBytes         = 1000
	MaxStateBytes          = 100
	MaxProgressBytes       = 2000
	MaxBlockerBytes        = 1000
	MaxOutcomeBytes        = 8000
	MaxEvidenceBytes       = 8000
	MaxFiles               = 64
	MaxFileBytes           = 512
	MaxOpenRisks           = 32
	MaxRiskBytes           = 1000
	MaxClassificationBytes = 1000
	MaxCriteriaBytes       = 4000
	MaxFindings            = 32
	MaxFindingBytes        = 1000
)

// Sensitivity is the maestro's classification at assignment
// (ADR-0006): normal work needs one reviewer, large or sensitive
// work two independent reviewers, and sensitive work also carries
// the owner approval gate (Task 9). Any member may raise it to
// sensitive; only the owner may lower it.
type Sensitivity string

const (
	SensitivityNormal    Sensitivity = "normal"
	SensitivityLarge     Sensitivity = "large"
	SensitivitySensitive Sensitivity = "sensitive"
)

func (s Sensitivity) Valid() bool {
	switch s {
	case SensitivityNormal, SensitivityLarge, SensitivitySensitive:
		return true
	}
	return false
}

// RequiredReviewers is the review quorum for the classification:
// one for normal work, two independent reviewers for large or
// sensitive work. The store enforces it at round opening and at
// verdict counting; it never silently drops.
func (s Sensitivity) RequiredReviewers() int {
	if s == SensitivityNormal {
		return 1
	}
	return 2
}

// SideEffectClass decides what a disappearance mid-task means.
// Repeatable work may be reassigned after stuck note to the maestro;
// idempotent-keyed work may too, its key preventing double
// execution; never-auto-retry work (external send, payment,
// deletion) blocks reassignment until the maestro/owner resolves
// whether the first attempt happened.
type SideEffectClass string

const (
	SideEffectRepeatable      SideEffectClass = "repeatable"
	SideEffectIdempotentKeyed SideEffectClass = "idempotent-keyed"
	SideEffectNeverAutoRetry  SideEffectClass = "never-auto-retry"
)

func (c SideEffectClass) Valid() bool {
	switch c {
	case SideEffectRepeatable, SideEffectIdempotentKeyed, SideEffectNeverAutoRetry:
		return true
	}
	return false
}

// AssignmentMode: named is the default (the maestro picks the
// member); available puts the task in the available queue and the
// maestro dispatches it to the first eligible member who is
// actually available — no broadcast, no claim race, and the
// one-running-task rule is checked before dispatch and again at
// accept.
type AssignmentMode string

const (
	ModeNamed     AssignmentMode = "named"
	ModeAvailable AssignmentMode = "available"
)

func (m AssignmentMode) Valid() bool {
	return m == ModeNamed || m == ModeAvailable
}

// Assign is a task.assign payload: what, why, bounds, classification,
// and what counts as delivered. Deadline is optional RFC3339.
// ClassificationReason and SensitiveActions are the maestro's
// recorded classification (ADR-0006): a listed sensitive action is
// sensitive by itself, and OwnerApproval carries the gate state —
// the envelope is only sent to the member once sensitive work is
// approved. PlanRevision binds lifecycle replies to the current
// plan: after a narrowing resume the revision moves and replies
// answering the old plan are not accepted as stale.
type Assign struct {
	Title                string             `json:"title"`
	Goal                 string             `json:"goal"`
	ScopeOfWork          string             `json:"scope_of_work"`
	Sensitivity          Sensitivity        `json:"sensitivity"`
	ClassificationReason string             `json:"classification_reason"`
	SensitiveActions     []SensitiveAction  `json:"sensitive_actions"`
	OwnerApproval        OwnerApprovalState `json:"owner_approval"`
	PlanRevision         int                `json:"plan_revision"`
	SideEffectClass      SideEffectClass    `json:"side_effect_class"`
	Deliverable          string             `json:"deliverable"`
	Deadline             string             `json:"deadline,omitempty"`
	AssignmentMode       AssignmentMode     `json:"assignment_mode"`
	// Contract is the Agent Contract Protocol bounds (ADR-0008):
	// stable context handle, pre-declared file scope/tools/time
	// budget/allowed actions, required verification evidence.
	// The maestro fills a default when the caller omits it, so an
	// assignment on the wire always carries one; the field stays
	// optional at parse so legacy stored payloads still parse
	// (their effective contract is the deterministic default).
	Contract *Contract `json:"contract,omitempty"`
}

// Accept is a task.accept payload. Declining requires a reason: the
// maestro reassigns on evidence, not silence.
type Accept struct {
	Accepted     bool      `json:"accepted"`
	Reason       string    `json:"reason,omitempty"`
	DeclineCode  ErrorCode `json:"decline_code,omitempty"`
	PlanRevision int       `json:"plan_revision"`
}

// Progress is a task.progress payload: where the work stands, what
// is done, what is next, and any blocker. Progress timestamps are
// half of the stuck definition (with heartbeat), so silence is
// itself a signal.
type Progress struct {
	State        string    `json:"state"`
	Done         string    `json:"done"`
	Next         string    `json:"next"`
	Blocker      string    `json:"blocker,omitempty"`
	BlockerCode  ErrorCode `json:"blocker_code,omitempty"`
	PlanRevision int       `json:"plan_revision"`
}

// Result is a task.result payload: outcome with evidence, not
// assertion. OpenRisks must be present (empty is a claim too).
// CitedInsights carries memory.answer envelope IDs actually used
// (the RoMem-lite reuse instrument, Task 6).
type Result struct {
	Outcome       string   `json:"outcome"`
	Evidence      string   `json:"evidence"`
	Files         []string `json:"files,omitempty"`
	OpenRisks     []string `json:"open_risks"`
	CitedInsights []string `json:"cited_insights,omitempty"`
	PlanRevision  int      `json:"plan_revision"`
	// Contract fields (ADR-0008): the context handle echoed from
	// the assign contract, the verification evidence backing the
	// outcome, or an honest structured error instead of a
	// completion claim. The maestro gate returns a result whose
	// handle mismatches, whose required evidence is missing or
	// malformed, or which carries Error.
	ContextHandle string                 `json:"context_handle,omitempty"`
	Verification  []VerificationEvidence `json:"verification,omitempty"`
	Error         *StructuredError       `json:"error,omitempty"`
	// ExecutedEffects names the effect-log records this result
	// claims were executed (ADR-0009 phase 4): every effect the
	// member confirmed for this task, by id. Optional and
	// additive — absent claims nothing, which passes exactly as
	// before when the task has no confirmed effects; the
	// maestro gate compares the claim against the log in both
	// directions (a claimed id must be this task's, allowed,
	// and confirmed; a confirmed effect left unclaimed returns
	// the result too). An honest Error result is not judged on
	// it: reporting failure is not a completion claim.
	ExecutedEffects []int64 `json:"executed_effects,omitempty"`
}

func decodeStrict(payload []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("task: invalid payload: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("task: trailing data after payload")
	}
	return nil
}

func requireText(name, value string, max int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("task: %s is required", name)
	}
	if len(value) > max {
		return fmt.Errorf("task: %s is %d bytes, cap is %d", name, len(value), max)
	}
	return nil
}

func optionalText(name, value string, max int) error {
	if len(value) > max {
		return fmt.Errorf("task: %s is %d bytes, cap is %d", name, len(value), max)
	}
	return nil
}

// ParseAssign strictly decodes and validates a task.assign payload.
// sensitive_actions must be present (empty is a claim the maestro
// checked the approved list); a listed action forces the effective
// sensitivity to sensitive whatever was declared, and the gate
// state must agree with the effective classification.
func ParseAssign(payload []byte) (Assign, error) {
	var raw struct {
		Title                string             `json:"title"`
		Goal                 string             `json:"goal"`
		ScopeOfWork          string             `json:"scope_of_work"`
		Sensitivity          Sensitivity        `json:"sensitivity"`
		ClassificationReason string             `json:"classification_reason"`
		SensitiveActions     *[]SensitiveAction `json:"sensitive_actions"`
		OwnerApproval        OwnerApprovalState `json:"owner_approval"`
		PlanRevision         int                `json:"plan_revision"`
		SideEffectClass      SideEffectClass    `json:"side_effect_class"`
		Deliverable          string             `json:"deliverable"`
		Deadline             string             `json:"deadline,omitempty"`
		AssignmentMode       AssignmentMode     `json:"assignment_mode"`
		Contract             *Contract          `json:"contract,omitempty"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return Assign{}, err
	}
	assign := Assign{
		Title: raw.Title, Goal: raw.Goal, ScopeOfWork: raw.ScopeOfWork,
		Sensitivity: raw.Sensitivity, ClassificationReason: raw.ClassificationReason,
		OwnerApproval: raw.OwnerApproval, PlanRevision: raw.PlanRevision,
		SideEffectClass: raw.SideEffectClass, Deliverable: raw.Deliverable,
		Deadline: raw.Deadline, AssignmentMode: raw.AssignmentMode,
		Contract: raw.Contract,
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"title", assign.Title, MaxTitleBytes},
		{"goal", assign.Goal, MaxGoalBytes},
		{"scope_of_work", assign.ScopeOfWork, MaxScopeBytes},
		{"classification_reason", assign.ClassificationReason, MaxClassificationBytes},
		{"deliverable", assign.Deliverable, MaxDeliverableBytes},
	} {
		if err := requireText(field.name, field.value, field.max); err != nil {
			return Assign{}, err
		}
	}
	if !assign.Sensitivity.Valid() {
		return Assign{}, fmt.Errorf("task: unknown sensitivity %q", assign.Sensitivity)
	}
	if raw.SensitiveActions == nil {
		return Assign{}, fmt.Errorf("task: sensitive_actions is required (empty list is a claim the approved list was checked)")
	}
	actions, err := NormalizeSensitiveActions(*raw.SensitiveActions)
	if err != nil {
		return Assign{}, err
	}
	assign.SensitiveActions = actions
	if len(actions) > 0 {
		// Listed actions are sensitive by themselves (ADR-0006):
		// classification cannot talk them down.
		assign.Sensitivity = SensitivitySensitive
	}
	if assign.Contract != nil {
		normalized, err := assign.Contract.Normalize()
		if err != nil {
			return Assign{}, err
		}
		assign.Contract = &normalized
		if normalized.HasSensitiveEffect() {
			// A contract declaring a sensitive effect is
			// sensitive work by itself (ADR-0009): the owner
			// gate and the skill floor apply exactly as for a
			// listed sensitive action, whatever sensitivity
			// was declared.
			assign.Sensitivity = SensitivitySensitive
		}
	}
	if !assign.OwnerApproval.Valid() {
		return Assign{}, fmt.Errorf("task: unknown owner_approval %q", assign.OwnerApproval)
	}
	if assign.Sensitivity == SensitivitySensitive {
		if assign.OwnerApproval != OwnerApprovalPending && assign.OwnerApproval != OwnerApprovalApproved {
			return Assign{}, fmt.Errorf("task: sensitive assign owner_approval must be pending or approved, got %q", assign.OwnerApproval)
		}
	} else if assign.OwnerApproval != OwnerApprovalNotRequired {
		return Assign{}, fmt.Errorf("task: %s assign owner_approval must be not_required, got %q", assign.Sensitivity, assign.OwnerApproval)
	}
	if assign.PlanRevision < 1 {
		return Assign{}, fmt.Errorf("task: plan_revision must be >= 1")
	}
	if !assign.SideEffectClass.Valid() {
		return Assign{}, fmt.Errorf("task: unknown side_effect_class %q", assign.SideEffectClass)
	}
	if !assign.AssignmentMode.Valid() {
		return Assign{}, fmt.Errorf("task: unknown assignment_mode %q", assign.AssignmentMode)
	}
	if assign.Deadline != "" {
		if _, err := time.Parse(time.RFC3339, assign.Deadline); err != nil {
			return Assign{}, fmt.Errorf("task: deadline %q is not RFC3339", assign.Deadline)
		}
	}
	return assign, nil
}

// ParseAccept strictly decodes a task.accept payload. The accepted
// field must be present — a missing field is not a decline.
func ParseAccept(payload []byte) (Accept, error) {
	var raw struct {
		Accepted     *bool     `json:"accepted"`
		Reason       string    `json:"reason,omitempty"`
		DeclineCode  ErrorCode `json:"decline_code,omitempty"`
		PlanRevision int       `json:"plan_revision"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return Accept{}, err
	}
	if raw.Accepted == nil {
		return Accept{}, fmt.Errorf("task: accepted is required")
	}
	if err := optionalText("reason", raw.Reason, MaxReasonBytes); err != nil {
		return Accept{}, err
	}
	if !*raw.Accepted && strings.TrimSpace(raw.Reason) == "" {
		return Accept{}, fmt.Errorf("task: declining requires a reason")
	}
	if raw.DeclineCode != "" {
		if *raw.Accepted {
			return Accept{}, fmt.Errorf("task: decline_code is only for a decline")
		}
		if !raw.DeclineCode.IsDeclineCode() {
			return Accept{}, fmt.Errorf("task: decline_code %q is not a decline code", raw.DeclineCode)
		}
	}
	if raw.PlanRevision < 1 {
		return Accept{}, fmt.Errorf("task: plan_revision must be >= 1")
	}
	return Accept{Accepted: *raw.Accepted, Reason: raw.Reason,
		DeclineCode: raw.DeclineCode, PlanRevision: raw.PlanRevision}, nil
}

// ParseProgress strictly decodes a task.progress payload.
func ParseProgress(payload []byte) (Progress, error) {
	var progress Progress
	if err := decodeStrict(payload, &progress); err != nil {
		return Progress{}, err
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"state", progress.State, MaxStateBytes},
		{"done", progress.Done, MaxProgressBytes},
		{"next", progress.Next, MaxProgressBytes},
	} {
		if err := requireText(field.name, field.value, field.max); err != nil {
			return Progress{}, err
		}
	}
	if err := optionalText("blocker", progress.Blocker, MaxBlockerBytes); err != nil {
		return Progress{}, err
	}
	if progress.BlockerCode != "" {
		if !progress.BlockerCode.IsBlockerCode() {
			return Progress{}, fmt.Errorf("task: blocker_code %q is not a blocker code", progress.BlockerCode)
		}
		// A code classifies a blocker; it does not replace
		// saying what is blocked.
		if strings.TrimSpace(progress.Blocker) == "" {
			return Progress{}, fmt.Errorf("task: blocker_code requires blocker text")
		}
	}
	if progress.PlanRevision < 1 {
		return Progress{}, fmt.Errorf("task: plan_revision must be >= 1")
	}
	return progress, nil
}

// ParseResult strictly decodes a task.result payload, contract
// fields included: this is the sender-side shape (client send,
// review request), where a malformed handle, evidence item, or
// error code is not accepted before sealing. open_risks must be
// present (possibly empty): unstated risk is how a result
// oversells itself.
func ParseResult(payload []byte) (Result, error) {
	return parseResult(payload, false)
}

// ParseResultForGate decodes a task.result payload for the
// maestro's envelope-accept path: strict everywhere except the
// contract fields (context_handle, verification entries, error
// code, executed_effects shape), whose validation is deferred
// to the verification gate inside the accept transaction
// (VerifyResult, then the effects-linkage check). A result
// with a malformed handle, unknown evidence kind, bad
// checksum, unknown error code, or malformed executed_effects
// therefore reaches the gate and returns as
// returned_unverified — member notified with the code, return
// logged — instead of being parse-rejected pre-auth in
// inspectLocalPayload with no disposition, notice, or log row.
// The deferral covers values of the right JSON type with bad
// content; a type-malformed field (executed_effects as strings,
// fractions, or an object) fails strict decoding here exactly
// as on the sender path and never reaches the gate. Only the
// maestro receive path may use this; senders keep the strict
// ParseResult.
func ParseResultForGate(payload []byte) (Result, error) {
	return parseResult(payload, true)
}

func parseResult(payload []byte, lenientContract bool) (Result, error) {
	var raw struct {
		Outcome         string                 `json:"outcome"`
		Evidence        string                 `json:"evidence"`
		Files           []string               `json:"files,omitempty"`
		OpenRisks       *[]string              `json:"open_risks"`
		CitedInsights   []string               `json:"cited_insights,omitempty"`
		PlanRevision    int                    `json:"plan_revision"`
		ContextHandle   string                 `json:"context_handle,omitempty"`
		Verification    []VerificationEvidence `json:"verification,omitempty"`
		Error           *StructuredError       `json:"error,omitempty"`
		ExecutedEffects []int64                `json:"executed_effects,omitempty"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return Result{}, err
	}
	if err := requireText("outcome", raw.Outcome, MaxOutcomeBytes); err != nil {
		return Result{}, err
	}
	if err := requireText("evidence", raw.Evidence, MaxEvidenceBytes); err != nil {
		return Result{}, err
	}
	if raw.OpenRisks == nil {
		return Result{}, fmt.Errorf("task: open_risks is required (empty list is a claim)")
	}
	if len(raw.Files) > MaxFiles {
		return Result{}, fmt.Errorf("task: files has %d entries, cap is %d", len(raw.Files), MaxFiles)
	}
	for _, file := range raw.Files {
		if err := requireText("files entry", file, MaxFileBytes); err != nil {
			return Result{}, err
		}
	}
	if len(*raw.OpenRisks) > MaxOpenRisks {
		return Result{}, fmt.Errorf("task: open_risks has %d entries, cap is %d", len(*raw.OpenRisks), MaxOpenRisks)
	}
	for _, risk := range *raw.OpenRisks {
		if err := requireText("open_risks entry", risk, MaxRiskBytes); err != nil {
			return Result{}, err
		}
	}
	if raw.PlanRevision < 1 {
		return Result{}, fmt.Errorf("task: plan_revision must be >= 1")
	}
	if !lenientContract {
		// Contract fields: strict here, deferred to the gate on
		// the maestro envelope path (ParseResultForGate).
		if raw.ContextHandle != "" &&
			!contextHandlePattern.MatchString(raw.ContextHandle) {
			return Result{}, fmt.Errorf("task: context_handle %q is malformed", truncateEcho(raw.ContextHandle))
		}
		if len(raw.Verification) > MaxContractListEntries {
			return Result{}, fmt.Errorf("task: verification has %d entries, cap is %d",
				len(raw.Verification), MaxContractListEntries)
		}
		for _, evidence := range raw.Verification {
			if err := evidence.Validate(); err != nil {
				return Result{}, err
			}
		}
		if err := raw.Error.Validate(); err != nil {
			return Result{}, err
		}
		if err := ValidateExecutedEffects(raw.ExecutedEffects); err != nil {
			return Result{}, err
		}
	}
	return Result{
		Outcome: raw.Outcome, Evidence: raw.Evidence, Files: raw.Files,
		OpenRisks: *raw.OpenRisks, CitedInsights: raw.CitedInsights,
		PlanRevision: raw.PlanRevision, ContextHandle: raw.ContextHandle,
		Verification: raw.Verification, Error: raw.Error,
		ExecutedEffects: raw.ExecutedEffects,
	}, nil
}

// Verdict is a reviewer's judgment on one result: accept it,
// return it for repair with findings, or reject it with findings.
type Verdict string

const (
	VerdictAccept Verdict = "accept"
	VerdictRepair Verdict = "repair"
	VerdictReject Verdict = "reject"
)

func (v Verdict) Valid() bool {
	switch v {
	case VerdictAccept, VerdictRepair, VerdictReject:
		return true
	}
	return false
}

// ReviewRequest is a review.request payload (maestro → reviewer).
// It carries the result under review itself — a bare reference is
// not reviewable and file transfer is a later task — plus the
// criteria and the round it belongs to. It deliberately names no
// other reviewer and no other verdict: independence is structural,
// each request is sealed to its reviewer alone.
type ReviewRequest struct {
	ResultRef   string      `json:"result_ref"`
	Criteria    string      `json:"criteria"`
	Sensitivity Sensitivity `json:"sensitivity"`
	Round       int         `json:"round"`
	Result      Result      `json:"result"`
	// Contract is the bounds the result was produced under
	// (ADR-0008), so the reviewer judges evidence against the
	// declared requirement, not taste. Optional at parse for
	// legacy requests; the maestro always fills it.
	Contract *Contract `json:"contract,omitempty"`
}

// ReviewVerdict is a review.verdict payload (reviewer → maestro,
// never reviewer → reviewer). It binds to exactly one result and
// round; repair and reject must carry findings the executor can
// act on. CitedInsights is the RoMem-lite reuse instrument.
type ReviewVerdict struct {
	Verdict       Verdict     `json:"verdict"`
	Reason        string      `json:"reason"`
	Findings      []string    `json:"findings"`
	FindingCodes  []ErrorCode `json:"finding_codes,omitempty"`
	ResultRef     string      `json:"result_ref"`
	Round         int         `json:"round"`
	CitedInsights []string    `json:"cited_insights,omitempty"`
}

// ParseReviewRequest strictly decodes a review.request payload,
// including the embedded result's own strict shape.
func ParseReviewRequest(payload []byte) (ReviewRequest, error) {
	var raw struct {
		ResultRef   string          `json:"result_ref"`
		Criteria    string          `json:"criteria"`
		Sensitivity Sensitivity     `json:"sensitivity"`
		Round       int             `json:"round"`
		Result      json.RawMessage `json:"result"`
		Contract    *Contract       `json:"contract,omitempty"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return ReviewRequest{}, err
	}
	if err := requireText("result_ref", raw.ResultRef, 128); err != nil {
		return ReviewRequest{}, err
	}
	if err := requireText("criteria", raw.Criteria, MaxCriteriaBytes); err != nil {
		return ReviewRequest{}, err
	}
	if !raw.Sensitivity.Valid() {
		return ReviewRequest{}, fmt.Errorf("task: unknown sensitivity %q", raw.Sensitivity)
	}
	if raw.Round < 1 {
		return ReviewRequest{}, fmt.Errorf("task: review round must be >= 1")
	}
	if len(raw.Result) == 0 {
		return ReviewRequest{}, fmt.Errorf("task: review request must carry the result under review")
	}
	result, err := ParseResult(raw.Result)
	if err != nil {
		return ReviewRequest{}, err
	}
	if raw.Contract != nil {
		normalized, err := raw.Contract.Normalize()
		if err != nil {
			return ReviewRequest{}, err
		}
		raw.Contract = &normalized
	}
	return ReviewRequest{
		ResultRef: raw.ResultRef, Criteria: raw.Criteria,
		Sensitivity: raw.Sensitivity, Round: raw.Round, Result: result,
		Contract: raw.Contract,
	}, nil
}

// ParseReviewVerdict strictly decodes a review.verdict payload.
// findings must be present; repair/reject findings must be
// non-empty — a return without actionable findings is a decline
// to review, not a verdict.
func ParseReviewVerdict(payload []byte) (ReviewVerdict, error) {
	var raw struct {
		Verdict       Verdict     `json:"verdict"`
		Reason        string      `json:"reason"`
		Findings      *[]string   `json:"findings"`
		FindingCodes  []ErrorCode `json:"finding_codes,omitempty"`
		ResultRef     string      `json:"result_ref"`
		Round         int         `json:"round"`
		CitedInsights []string    `json:"cited_insights,omitempty"`
	}
	if err := decodeStrict(payload, &raw); err != nil {
		return ReviewVerdict{}, err
	}
	if !raw.Verdict.Valid() {
		return ReviewVerdict{}, fmt.Errorf("task: unknown verdict %q", raw.Verdict)
	}
	if err := requireText("reason", raw.Reason, MaxReasonBytes); err != nil {
		return ReviewVerdict{}, err
	}
	if raw.Findings == nil {
		return ReviewVerdict{}, fmt.Errorf("task: findings is required (empty list is a claim)")
	}
	if raw.Verdict != VerdictAccept && len(*raw.Findings) == 0 {
		return ReviewVerdict{}, fmt.Errorf("task: %s verdict requires findings", raw.Verdict)
	}
	if len(*raw.Findings) > MaxFindings {
		return ReviewVerdict{}, fmt.Errorf("task: findings has %d entries, cap is %d", len(*raw.Findings), MaxFindings)
	}
	for _, finding := range *raw.Findings {
		if err := requireText("findings entry", finding, MaxFindingBytes); err != nil {
			return ReviewVerdict{}, err
		}
	}
	if raw.Verdict == VerdictAccept && len(raw.FindingCodes) > 0 {
		return ReviewVerdict{}, fmt.Errorf(
			"task: finding_codes are only for a repair/reject verdict, not accept")
	}
	if len(raw.FindingCodes) > len(*raw.Findings) {
		return ReviewVerdict{}, fmt.Errorf(
			"task: finding_codes has %d entries for %d findings",
			len(raw.FindingCodes), len(*raw.Findings))
	}
	for _, code := range raw.FindingCodes {
		if !code.IsFindingCode() {
			return ReviewVerdict{}, fmt.Errorf("task: finding code %q is not a finding code", code)
		}
	}
	if err := requireText("result_ref", raw.ResultRef, 128); err != nil {
		return ReviewVerdict{}, err
	}
	if raw.Round < 1 {
		return ReviewVerdict{}, fmt.Errorf("task: review round must be >= 1")
	}
	return ReviewVerdict{
		Verdict: raw.Verdict, Reason: raw.Reason, Findings: *raw.Findings,
		FindingCodes: raw.FindingCodes,
		ResultRef:    raw.ResultRef, Round: raw.Round, CitedInsights: raw.CitedInsights,
	}, nil
}

// ValidatePayload validates a payload if its type is a task
// lifecycle type; other types belong to their own schemas and pass.
// Both send paths and both receive paths call this, so a malformed
// lifecycle payload is answered with a clear note at whichever end can read it.
func ValidatePayload(typ protocol.MessageType, payload []byte) error {
	var err error
	switch typ {
	case protocol.MessageTaskAssign:
		_, err = ParseAssign(payload)
	case protocol.MessageTaskAccept:
		_, err = ParseAccept(payload)
	case protocol.MessageTaskProgress:
		_, err = ParseProgress(payload)
	case protocol.MessageTaskResult:
		_, err = ParseResult(payload)
	case protocol.MessageReviewRequest:
		_, err = ParseReviewRequest(payload)
	case protocol.MessageReviewVerdict:
		_, err = ParseReviewVerdict(payload)
	case protocol.MessageOwnerOverride:
		_, err = ParseOwnerOverride(payload)
	case protocol.MessageEffectPropose:
		_, err = ParseEffectProposal(payload)
	case protocol.MessageEffectDecision:
		_, err = ParseEffectDecision(payload)
	case protocol.MessageEffectConfirm:
		_, err = ParseEffectConfirmation(payload)
	case protocol.MessageEscalate:
		// Owner-gate note to the maestro kinds are strict; lifecycle notices
		// keep their free-form shape.
		if IsOwnerEscalateKind(EscalateKind(payload)) {
			_, err = ParseEscalate(payload)
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	return nil
}
