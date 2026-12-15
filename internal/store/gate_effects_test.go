package store

// Gate-to-effects linkage (ADR-0009 phase 4): a result's
// executed_effects claim must match the task's effect log in
// both directions, judged after VerifyResult passes on the same
// returned_unverified path (contract_violation, false-commit
// row, task stays running/repair). Absent field + no confirmed
// effects is the legacy path and passes unchanged; an honest
// error is never judged on effects.

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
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
	if confirm.Decline != "" || !confirm.Record.Confirmed {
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

// confirmEffectAs is confirmEffect from a named member (the
// shared helper always confirms as worker-a).
func confirmEffectAs(t *testing.T, st *Store, taskID, member, envelope string,
	c task.EffectConfirmation) EffectOutcome {
	t.Helper()
	var out EffectOutcome
	err := st.withTxAudited(func(tx *sql.Tx) error {
		var err error
		out, err = applyEffectEventTx(tx,
			protocol.Envelope{ID: envelope, From: member, TaskID: taskID},
			EffectEvent{Confirmation: &c}, t0.Add(25*time.Minute))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func submitResultAs(t *testing.T, st *Store, taskID, member, envelope string,
	result task.Result, at time.Time) TaskOutcome {
	t.Helper()
	out, err := st.recordTaskEvent(taskID, member, envelope,
		TaskEvent{Kind: "result", PlanRevision: 1, Result: &result}, at)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Review fix P0: confirmation (and duplicate re-issuing an allow)
// after the result entered review would create a confirmed effect
// the reviewed result never declared. Both are not accepted/denied
// without consuming anything; a late owner approval does not
// change that.
func TestGateEffectsConfirmBlockedInReview(t *testing.T) {
	// Unconfirmed allow, result with empty claim passes, then
	// confirm during review is not accepted and stays unconfirmed.
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-review-fx",
		[]task.EffectType{task.EffectInternalWrite})
	prop := task.EffectProposal{
		EffectType: task.EffectInternalWrite, ContextHandle: contract.ContextHandle,
		Description: "write", Target: "workspace/report.md",
		IdempotencyKey: "eff-review-1", PlanRevision: 1,
	}
	allowed := propose(t, st, "task-review-fx", "env-p1", prop)
	if allowed.Record.Decision != task.EffectAllow {
		t.Fatalf("propose = %+v, want allow", allowed)
	}
	out := submitResult(t, st, "task-review-fx", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(30*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("result = %+v, want pending review", out)
	}
	confirm := confirmEffect(t, st, "task-review-fx", "env-c1", task.EffectConfirmation{
		EffectID: allowed.Record.ID, IdempotencyKey: "eff-review-1",
		Receipt: "written", PlanRevision: 1,
	})
	if confirm.Decline != "task_not_executing" {
		t.Fatalf("confirm in review = %+v, want task_not_executing decline", confirm)
	}
	if effects, err := st.Effects("task-review-fx"); err != nil ||
		len(effects) != 1 || effects[0].Confirmed {
		t.Fatalf("effects = %+v err=%v, want still unconfirmed", effects, err)
	}
	// Duplicate proposal in review must not re-issue the allow.
	dup := propose(t, st, "task-review-fx", "env-p1-dup", prop)
	if !dup.Duplicate || dup.Record.Decision != task.EffectDeny ||
		dup.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("duplicate in review = %+v, want deny effect_frozen", dup)
	}

	// Late owner approval during review: duplicate does not hand
	// back allow, confirm is not accepted, approval stays unconsumed.
	st, _ = openTemp(t)
	seedTeam(t, st)
	contract = createEffectTask(t, st, "task-late-appr",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	send := task.EffectProposal{
		EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
		Description: "send", Target: "client@example.com",
		IdempotencyKey: "eff-late-1", PlanRevision: 1,
	}
	pending := propose(t, st, "task-late-appr", "env-p1", send)
	if pending.Record.Decision != task.EffectNeedsApproval {
		t.Fatalf("propose = %+v, want needs_approval", pending)
	}
	out = submitResult(t, st, "task-late-appr", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(30*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("result = %+v, want pending review", out)
	}
	if _, _, err := st.DecideOwnerApproval(pending.Record.ApprovalID, true,
		"owner", "send it", t0.Add(31*time.Minute)); err != nil {
		t.Fatal(err)
	}
	dup = propose(t, st, "task-late-appr", "env-p1-dup", send)
	if !dup.Duplicate || dup.Record.Decision != task.EffectDeny ||
		dup.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("duplicate after late approval = %+v, want deny effect_frozen", dup)
	}
	confirm = confirmEffect(t, st, "task-late-appr", "env-c1", task.EffectConfirmation{
		EffectID: pending.Record.ID, IdempotencyKey: "eff-late-1",
		Receipt: "sent", PlanRevision: 1,
	})
	if confirm.Decline != "task_not_executing" {
		t.Fatalf("confirm after late approval = %+v, want decline", confirm)
	}
	if req, found, err := st.GetApproval(pending.Record.ApprovalID); err != nil ||
		!found || req.State != ApprovalApproved {
		t.Fatalf("approval = %+v found=%v err=%v, want still approved unconsumed",
			req, found, err)
	}
}

// Review fix P1: a successor assignee inherits the task-scoped
// confirmed set with no log access of their own, so one return
// must name every undeclared confirmed effect; declaring them
// all then passes. Exactly one false commit for the discovery.
func TestGateEffectsReassignPredecessorConfirmedNamed(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-reassign-fx",
		[]task.EffectType{task.EffectInternalWrite})
	id1 := confirmedInternalWrite(t, st, "task-reassign-fx", contract, "eff-pre-1")
	id2 := confirmedInternalWrite(t, st, "task-reassign-fx", contract, "eff-pre-2")
	if _, changed, err := st.MarkStuck("task-reassign-fx",
		"heartbeat_and_progress_timeout", t0.Add(40*time.Minute)); err != nil || !changed {
		t.Fatalf("mark stuck changed=%v err=%v", changed, err)
	}
	if _, err := st.ReassignTask("task-reassign-fx", "reviewer-a", "maestro",
		"worker disappeared", t0.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAccept("task-reassign-fx", "reviewer-a", true, "",
		"env-acc-reviewer", t0.Add(42*time.Minute)); err != nil {
		t.Fatal(err)
	}
	out := submitResultAs(t, st, "task-reassign-fx", "reviewer-a", "env-r1",
		gateEffectsResult(contract, nil), t0.Add(43*time.Minute))
	expectGateViolation(t, st, "task-reassign-fx", out,
		fmt.Sprintf("confirmed effects %d, %d are not declared", id1, id2))
	if n, err := st.CountFalseCommits("task-reassign-fx"); err != nil || n != 1 {
		t.Fatalf("false commits = %d err=%v, want exactly 1 discovery return", n, err)
	}
	out = submitResultAs(t, st, "task-reassign-fx", "reviewer-a", "env-r2",
		gateEffectsResult(contract, []int64{id1, id2}), t0.Add(44*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("declared outcome = %+v, want pending review", out)
	}
}

// Review fix P1: only the proposer confirms. A successor cannot
// confirm a predecessor's effect or spend the approval bound to
// the predecessor; the approval stays unconsumed.
func TestGateEffectsConfirmOnlyProposer(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-proposer-fx",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	send := task.EffectProposal{
		EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
		Description: "send", Target: "client@example.com",
		IdempotencyKey: "eff-prop-1", PlanRevision: 1,
	}
	pending := propose(t, st, "task-proposer-fx", "env-p1", send)
	if _, _, err := st.DecideOwnerApproval(pending.Record.ApprovalID, true,
		"owner", "send it", t0.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := st.MarkStuck("task-proposer-fx",
		"heartbeat_and_progress_timeout", t0.Add(40*time.Minute)); err != nil || !changed {
		t.Fatalf("mark stuck changed=%v err=%v", changed, err)
	}
	if _, err := st.ReassignTask("task-proposer-fx", "reviewer-a", "maestro",
		"worker disappeared", t0.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAccept("task-proposer-fx", "reviewer-a", true, "",
		"env-acc-reviewer", t0.Add(42*time.Minute)); err != nil {
		t.Fatal(err)
	}
	confirm := confirmEffectAs(t, st, "task-proposer-fx", "reviewer-a", "env-c1",
		task.EffectConfirmation{
			EffectID: pending.Record.ID, IdempotencyKey: "eff-prop-1",
			Receipt: "sent", PlanRevision: 1,
		})
	if confirm.Decline != "not_proposer" {
		t.Fatalf("successor confirm = %+v, want not_proposer decline", confirm)
	}
	if req, found, err := st.GetApproval(pending.Record.ApprovalID); err != nil ||
		!found || req.State != ApprovalApproved {
		t.Fatalf("approval = %+v found=%v err=%v, want still approved unconsumed",
			req, found, err)
	}
	if effects, err := st.Effects("task-proposer-fx"); err != nil ||
		len(effects) != 1 || effects[0].Confirmed {
		t.Fatalf("effects = %+v err=%v, want still unconfirmed", effects, err)
	}
}

// insertConfirmedEffects writes n confirmed allow rows directly
// (boundary tests; the propose/confirm path is covered above).
func insertConfirmedEffects(t *testing.T, st *Store, taskID string, n int) []int64 {
	t.Helper()
	var ids []int64
	err := st.withTx(func(tx *sql.Tx) error {
		for i := 0; i < n; i++ {
			key := fmt.Sprintf("eff-bulk-%d", i)
			res, err := tx.Exec(
				`INSERT INTO effects (task_id, envelope_id, from_member, effect_type,
					description, target, idempotency_key, decision, code, rule, at)
				 VALUES (?, ?, 'worker-a', 'internal_write', 'w', 'f', ?, 'allow', '', 'bulk', ?)`,
				taskID, "env-"+key, key, nanos(t0))
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(
				`INSERT INTO effect_confirmations (effect_seq, task_id, envelope_id,
					from_member, receipt, at) VALUES (?, ?, ?, 'worker-a', 'done', ?)`,
				id, taskID, "env-c-"+key, nanos(t0)); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// Review fix P2: no fixed cap can make a correct result
// impossible — a task with more confirmed effects than
// MaxExecutedEffects completes by declaring them all, while a
// claim longer than the log justifies is still not accepted. The
// undeclared detail stays bounded with a count at scale.
func TestGateEffectsClaimBoundScalesWithLog(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-bulk-fx",
		[]task.EffectType{task.EffectInternalWrite})
	ids := insertConfirmedEffects(t, st, "task-bulk-fx", task.MaxExecutedEffects+1)

	// Absent claim: detail enumerates boundedly with total count.
	out := submitResult(t, st, "task-bulk-fx", "env-r0",
		gateEffectsResult(contract, nil), t0.Add(30*time.Minute))
	expectGateViolation(t, st, "task-bulk-fx", out,
		fmt.Sprintf("(%d total)", len(ids)))
	if len(out.ErrorDetail) > task.MaxGateDetailBytes {
		t.Fatalf("detail %d bytes, cap %d", len(out.ErrorDetail), task.MaxGateDetailBytes)
	}

	// One entry more than the confirmed count: refused by bound.
	over := append(append([]int64{}, ids...), 999999)
	out = submitResult(t, st, "task-bulk-fx", "env-r1",
		gateEffectsResult(contract, over), t0.Add(31*time.Minute))
	expectGateViolation(t, st, "task-bulk-fx", out,
		fmt.Sprintf("has %d entries, cap is %d", len(over), len(ids)))

	// The full correct claim above the old fixed cap passes.
	out = submitResult(t, st, "task-bulk-fx", "env-r2",
		gateEffectsResult(contract, ids), t0.Add(32*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("bulk correct claim = %+v, want pending review", out)
	}
}
