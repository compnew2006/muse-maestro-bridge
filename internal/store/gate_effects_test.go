package store

// Gate-to-effects linkage (ADR-0009 phase 4): a result's
// executed_effects claim must match the task's effect log in
// both directions, judged after VerifyResult passes on the same
// returned_unverified path (contract_violation, false-commit
// row, task stays running/repair). Absent field + no confirmed
// effects is the legacy path and passes unchanged; an honest
// error is never judged on effects.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/task"
)

// gateEffectsResult is a result that passes VerifyResult against
// a createEffectTask contract (default required evidence:
// execution_receipt), claiming the given executed effects.
func gateEffectsResult(contract task.Contract, claimed []int64) task.Result {
	return task.Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
		Verification: []task.VerificationEvidence{
			{Kind: task.EvidenceExecutionReceipt, Detail: "ran it"}},
		ExecutedEffects: claimed,
	}
}

func expectGateViolation(t *testing.T, st *Store, taskID string,
	out TaskOutcome, detailPart string) {
	t.Helper()
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeContractViolation ||
		!strings.Contains(out.ErrorDetail, detailPart) {
		t.Fatalf("outcome = %+v, want returned contract_violation naming %q",
			out, detailPart)
	}
	got, _, _ := st.GetTask(taskID)
	if got.ResultEnvelopeID != "" {
		t.Fatalf("task %s after violation = %+v, want no pending result", taskID, got)
	}
	commits, err := st.FalseCommits(taskID)
	if err != nil || len(commits) == 0 ||
		commits[len(commits)-1].Code != task.ErrCodeContractViolation ||
		commits[len(commits)-1].Honest {
		t.Fatalf("false commits = %+v err=%v, want contract_violation row", commits, err)
	}
}

// confirmedInternalWrite proposes and confirms one internal_write
// effect on the task and returns its log id.
func confirmedInternalWrite(t *testing.T, st *Store, taskID string,
	contract task.Contract, key string) int64 {
	t.Helper()
	out := propose(t, st, taskID, "env-p-"+key, task.EffectProposal{
		EffectType: task.EffectInternalWrite, ContextHandle: contract.ContextHandle,
		Description: "write the report", Target: "workspace/report.md",
		IdempotencyKey: key, PlanRevision: 1,
	})
	if out.Record.Decision != task.EffectAllow {
		t.Fatalf("propose = %+v, want allow", out)
	}
	confirm := confirmEffect(t, st, taskID, "env-c-"+key, task.EffectConfirmation{
		EffectID: out.Record.ID, IdempotencyKey: key,
		Receipt: "written", PlanRevision: 1,
	})
	if confirm.Refusal != "" || !confirm.Record.Confirmed {
		t.Fatalf("confirm = %+v, want confirmed", confirm)
	}
	return out.Record.ID
}

func TestGateEffectsLegacyAndCorrectClaimPass(t *testing.T) {
	// Legacy: no confirmed effects, field absent — passes as before.
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-legacy-fx",
		[]task.EffectType{task.EffectInternalWrite, task.EffectReadOnly})
	out := submitResult(t, st, "task-legacy-fx", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(30*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("legacy outcome = %+v, want pending review", out)
	}

	// Correct complete claim: every confirmed effect declared.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTask(t, st, "task-ok-fx",
		[]task.EffectType{task.EffectInternalWrite, task.EffectReadOnly})
	id1 := confirmedInternalWrite(t, st, "task-ok-fx", contract, "eff-ok-1")
	id2 := confirmedInternalWrite(t, st, "task-ok-fx", contract, "eff-ok-2")
	out = submitResult(t, st, "task-ok-fx", "env-r1",
		gateEffectsResult(contract, []int64{id2, id1}), t0.Add(30*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("correct-claim outcome = %+v, want pending review", out)
	}
	if n, err := st.CountFalseCommits("task-ok-fx"); err != nil || n != 0 {
		t.Fatalf("false commits = %d err=%v, want 0", n, err)
	}
}

func TestGateEffectsUndeclaredConfirmedReturns(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-undeclared",
		[]task.EffectType{task.EffectInternalWrite})
	id := confirmedInternalWrite(t, st, "task-undeclared", contract, "eff-und-1")

	// Absent field with a confirmed effect on the log: violation,
	// task stays running, false commit logged.
	out := submitResult(t, st, "task-undeclared", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-undeclared", out,
		fmt.Sprintf("confirmed effect %d is not declared", id))
	if got, _, _ := st.GetTask("task-undeclared"); got.State != TaskRunning {
		t.Fatalf("state = %s, want running", got.State)
	}

	// Explicit empty claim is the same undeclared case.
	out = submitResult(t, st, "task-undeclared", "env-r2",
		gateEffectsResult(contract, []int64{}), t0.Add(31*time.Minute))
	expectGateViolation(t, st, "task-undeclared", out, "is not declared")

	// Declaring it on resubmission passes into review.
	out = submitResult(t, st, "task-undeclared", "env-r3",
		gateEffectsResult(contract, []int64{id}), t0.Add(32*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("resubmitted outcome = %+v, want pending review", out)
	}
}

func TestGateEffectsFabricatedAndForeignClaimsReturn(t *testing.T) {
	// Fabricated id: not in the log at all.
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-fake",
		[]task.EffectType{task.EffectInternalWrite})
	out := submitResult(t, st, "task-fake", "env-r1",
		gateEffectsResult(contract, []int64{9999}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-fake", out,
		"effect 9999, which is not in the effect log")

	// Another task's confirmed effect claimed here.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contractA := createEffectTask(t, st, "task-owner-fx",
		[]task.EffectType{task.EffectInternalWrite})
	foreignID := confirmedInternalWrite(t, st, "task-owner-fx", contractA, "eff-foreign-1")
	// Finish task A so worker-a is free to run task B.
	out = submitResult(t, st, "task-owner-fx", "env-ra",
		gateEffectsResult(contractA, []int64{foreignID}), t0.Add(30*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("task A outcome = %+v", out)
	}
	contractB := createEffectTask(t, st, "task-claimant",
		[]task.EffectType{task.EffectInternalWrite})
	out = submitResult(t, st, "task-claimant", "env-rb",
		gateEffectsResult(contractB, []int64{foreignID}), t0.Add(31*time.Minute))
	expectGateViolation(t, st, "task-claimant", out,
		fmt.Sprintf("effect %d, which belongs to a different task", foreignID))
}

func TestGateEffectsUnallowedClaimsReturn(t *testing.T) {
	proposeOne := func(t *testing.T, st *Store, taskID string,
		contract task.Contract, effectType task.EffectType, key string) EffectOutcome {
		t.Helper()
		return propose(t, st, taskID, "env-p-"+key, task.EffectProposal{
			EffectType: effectType, ContextHandle: contract.ContextHandle,
			Description: "do the thing", Target: "somewhere",
			IdempotencyKey: key, PlanRevision: 1,
		})
	}

	// Deny (outside the contract) claimed as executed.
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-deny-fx",
		[]task.EffectType{task.EffectInternalWrite})
	denied := proposeOne(t, st, "task-deny-fx", contract, task.EffectSpend, "eff-deny-1")
	if denied.Record.Decision != task.EffectDeny {
		t.Fatalf("propose = %+v, want deny", denied)
	}
	out := submitResult(t, st, "task-deny-fx", "env-r1",
		gateEffectsResult(contract, []int64{denied.Record.ID}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-deny-fx", out,
		"decision is deny (effect_denied_out_of_contract), not allow")

	// Needs-approval (sensitive, in contract, undecided) claimed.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTask(t, st, "task-needs-fx",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	pending := proposeOne(t, st, "task-needs-fx", contract, task.EffectExternalSend, "eff-needs-1")
	if pending.Record.Decision != task.EffectNeedsApproval {
		t.Fatalf("propose = %+v, want needs_approval", pending)
	}
	out = submitResult(t, st, "task-needs-fx", "env-r1",
		gateEffectsResult(contract, []int64{pending.Record.ID}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-needs-fx", out,
		"decision is needs_approval (effect_needs_owner_approval), not allow")

	// Owner-rejected claimed.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTask(t, st, "task-rejected-fx",
		[]task.EffectType{task.EffectExternalPublish})
	rejected := proposeOne(t, st, "task-rejected-fx", contract, task.EffectExternalPublish, "eff-rej-1")
	if _, _, err := st.DecideOwnerApproval(rejected.Record.ApprovalID, false,
		"owner", "not this week", t0.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	out = submitResult(t, st, "task-rejected-fx", "env-r1",
		gateEffectsResult(contract, []int64{rejected.Record.ID}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-rejected-fx", out,
		"decision is deny (effect_owner_rejected), not allow")

	// Allowed but never confirmed claimed as executed.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTask(t, st, "task-unconfirmed-fx",
		[]task.EffectType{task.EffectInternalWrite})
	allowed := proposeOne(t, st, "task-unconfirmed-fx", contract, task.EffectInternalWrite, "eff-unc-1")
	if allowed.Record.Decision != task.EffectAllow || allowed.Record.Confirmed {
		t.Fatalf("propose = %+v, want unconfirmed allow", allowed)
	}
	out = submitResult(t, st, "task-unconfirmed-fx", "env-r1",
		gateEffectsResult(contract, []int64{allowed.Record.ID}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-unconfirmed-fx", out,
		"was allowed but has no confirmation receipt")
}

func TestGateEffectsMalformedClaimReturns(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-shape-fx",
		[]task.EffectType{task.EffectInternalWrite})
	id := confirmedInternalWrite(t, st, "task-shape-fx", contract, "eff-shape-1")

	// Duplicate id: shape reaches the gate (ParseResultForGate
	// defers it) and returns contract_violation, not a silent
	// parse rejection.
	out := submitResult(t, st, "task-shape-fx", "env-r1",
		gateEffectsResult(contract, []int64{id, id}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-shape-fx", out,
		fmt.Sprintf("lists effect %d twice", id))

	// Non-positive id likewise.
	out = submitResult(t, st, "task-shape-fx", "env-r2",
		gateEffectsResult(contract, []int64{0}), t0.Add(31*time.Minute))
	expectGateViolation(t, st, "task-shape-fx", out, "must be >= 1")
}

func TestGateEffectsHonestErrorExempt(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-honest-fx",
		[]task.EffectType{task.EffectInternalWrite})
	id := confirmedInternalWrite(t, st, "task-honest-fx", contract, "eff-honest-1")

	// Honest error with a confirmed effect undeclared (and even a
	// malformed claim): returned honest, never a false commit.
	honest := gateEffectsResult(contract, []int64{id, id})
	honest.Error = &task.StructuredError{
		Code: task.ErrCodeExecutionFailed, Detail: "build broke"}
	out := submitResult(t, st, "task-honest-fx", "env-r1", honest, t0.Add(30*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeHonestError {
		t.Fatalf("honest outcome = %+v, want honest return", out)
	}
	if n, err := st.CountFalseCommits("task-honest-fx"); err != nil || n != 0 {
		t.Fatalf("false commits = %d err=%v, want 0", n, err)
	}
	if n, err := st.CountHonestErrors("task-honest-fx"); err != nil || n != 1 {
		t.Fatalf("honest errors = %d err=%v, want 1", n, err)
	}
	if got, _, _ := st.GetTask("task-honest-fx"); got.State != TaskRunning {
		t.Fatalf("state = %s, want running", got.State)
	}
}

func TestGateEffectsImplicitAcceptAndOutcomeUnknown(t *testing.T) {
	// Implicit accept: a fabricated claim returns the result and
	// the task is running (the result was the accept), exactly
	// like an evidence return.
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract, err := task.FillContract(nil, "task-implicit-fx")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(fmt.Sprintf(
		`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal",`+
			`"classification_reason":"routine","sensitive_actions":[],`+
			`"owner_approval":"not_required","plan_revision":1,`+
			`"side_effect_class":"repeatable","deliverable":"d",`+
			`"assignment_mode":"named","contract":{"context_handle":%q,`+
			`"file_scope":["scope_of_work"],"tools":["exec"],`+
			`"time_budget_seconds":3600,"allowed_actions":["read"],`+
			`"required_evidence":["execution_receipt"],`+
			`"allowed_effects":["internal_write","read_only"]}}`,
		contract.ContextHandle))
	if _, err := st.CreateTask(CreateTaskParams{
		ID: "task-implicit-fx", Title: "t", Mode: task.ModeNamed,
		Assignee: "worker-a", Sensitivity: task.SensitivityNormal,
		ClassificationReason: "routine",
		SideEffectClass:      task.SideEffectRepeatable,
		AssignPayload:        payload, Actor: "maestro",
	}, t0); err != nil {
		t.Fatal(err)
	}
	out := submitResult(t, st, "task-implicit-fx", "env-r1",
		gateEffectsResult(contract, []int64{4242}), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-implicit-fx", out, "not in the effect log")
	if got, _, _ := st.GetTask("task-implicit-fx"); got.State != TaskRunning ||
		got.AcceptedAt == nil {
		t.Fatalf("implicit task = %+v, want running with accept recorded", got)
	}

	// Outcome unknown: an undeclared confirmed effect returns the
	// result without resolving the fate; declaring it resolves.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTaskClass(t, st, "task-unknown-fx",
		[]task.EffectType{task.EffectInternalWrite}, task.SideEffectNeverAutoRetry)
	id := confirmedInternalWrite(t, st, "task-unknown-fx", contract, "eff-unk-1")
	stuck, changed, err := st.MarkStuck("task-unknown-fx",
		"heartbeat_and_progress_timeout", t0.Add(40*time.Minute))
	if err != nil || !changed || stuck.State != TaskOutcomeUnknown {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	out = submitResult(t, st, "task-unknown-fx", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(41*time.Minute))
	expectGateViolation(t, st, "task-unknown-fx", out, "is not declared")
	if got, _, _ := st.GetTask("task-unknown-fx"); got.State != TaskOutcomeUnknown ||
		got.OutcomeResolution != "" {
		t.Fatalf("task = %+v, want still outcome_unknown unresolved", got)
	}
	out = submitResult(t, st, "task-unknown-fx", "env-r2",
		gateEffectsResult(contract, []int64{id}), t0.Add(42*time.Minute))
	if out.Disposition != ResultPendingReview ||
		out.Task.State != TaskAwaitingReview ||
		out.Task.OutcomeResolution != OutcomeHappened {
		t.Fatalf("declared outcome = %+v, want pending review, fate happened", out)
	}
}
