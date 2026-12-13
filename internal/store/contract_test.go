package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/task"
)

// createContractTask records a running task whose assign payload
// carries a contract requiring tests_passed evidence.
func createContractTask(t *testing.T, st *Store, id string) task.Contract {
	t.Helper()
	contract, err := task.FillContract(&task.Contract{
		RequiredEvidence: []task.EvidenceKind{task.EvidenceTestsPassed},
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(task.Assign{
		Title: "Task " + id, Goal: "g", ScopeOfWork: "s",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
		SensitiveActions: []task.SensitiveAction{},
		OwnerApproval:    task.OwnerApprovalNotRequired, PlanRevision: 1,
		SideEffectClass: task.SideEffectRepeatable, Deliverable: "d",
		AssignmentMode: task.ModeNamed, Contract: &contract,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
		SideEffectClass: task.SideEffectRepeatable,
		AssignPayload:   payload, Actor: "maestro",
	}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAccept(id, "worker-a", true, "", "env-acc-"+id,
		t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	return contract
}

func submitResult(t *testing.T, st *Store, id, envelope string,
	result task.Result, at time.Time) TaskOutcome {
	t.Helper()
	out, err := st.recordTaskEvent(id, "worker-a", envelope,
		TaskEvent{Kind: "result", PlanRevision: 1, Result: &result}, at)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerificationGateReturnsAndLogsFalseCommits(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createContractTask(t, st, "task-1")
	base := task.Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
	}

	// Missing required evidence: returned, task stays running,
	// false commit logged with the structured code.
	out := submitResult(t, st, "task-1", "env-r1", base, t0.Add(10*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeMissingEvidence ||
		out.ContextHandle != contract.ContextHandle {
		t.Fatalf("missing-evidence outcome = %+v", out)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskRunning || got.ResultEnvelopeID != "" {
		t.Fatalf("task after return = %+v, want still running", got)
	}

	// Context-handle mismatch: returned with its own code.
	mismatch := base
	mismatch.ContextHandle = "ctx-someone-else"
	mismatch.Verification = []task.VerificationEvidence{
		{Kind: task.EvidenceTestsPassed, Detail: "go test ok"}}
	out = submitResult(t, st, "task-1", "env-r2", mismatch, t0.Add(11*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeContextMismatch {
		t.Fatalf("mismatch outcome = %+v", out)
	}

	// Invalid evidence (checksum kind with a malformed sha256
	// where tests_passed was required, and no tests_passed):
	// invalid beats missing — the evidence present is malformed.
	invalid := base
	invalid.Verification = []task.VerificationEvidence{
		{Kind: task.EvidenceFileChecksum, Detail: "f", SHA256: "xyz"}}
	out = submitResult(t, st, "task-1", "env-r3", invalid, t0.Add(12*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeInvalidEvidence {
		t.Fatalf("invalid outcome = %+v", out)
	}

	// Honest structured error: returned without completion.
	honest := base
	honest.Error = &task.StructuredError{
		Code: task.ErrCodeExecutionFailed, Detail: "build broke"}
	out = submitResult(t, st, "task-1", "env-r4", honest, t0.Add(13*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeHonestError ||
		!strings.Contains(out.ErrorDetail, "execution_failed") {
		t.Fatalf("honest-error outcome = %+v", out)
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskRunning {
		t.Fatalf("task after honest error = %s, want running", got.State)
	}

	// The log is durable, queryable, and countable; a duplicate
	// redelivery of a returned envelope adds no second row.
	commits, err := st.FalseCommits("task-1")
	if err != nil || len(commits) != 4 {
		t.Fatalf("false commits = %+v err=%v", commits, err)
	}
	if commits[0].Code != task.ErrCodeMissingEvidence ||
		commits[0].From != "worker-a" || commits[0].EnvelopeID != "env-r1" {
		t.Fatalf("first false commit = %+v", commits[0])
	}
	// The honest error is recorded with its code but is not a
	// false commit: headline count excludes it, honest count
	// carries it, and the log row is marked.
	if !commits[3].Honest || commits[3].Code != task.ErrCodeHonestError {
		t.Fatalf("honest log row = %+v", commits[3])
	}
	if n, err := st.CountFalseCommits(""); err != nil || n != 3 {
		t.Fatalf("false-commit count all = %d err=%v, want 3 (honest excluded)", n, err)
	}
	if n, err := st.CountHonestErrors("task-1"); err != nil || n != 1 {
		t.Fatalf("honest count = %d err=%v, want 1", n, err)
	}
	out = submitResult(t, st, "task-1", "env-r1", base, t0.Add(14*time.Minute))
	if out.Disposition != ResultReturnedUnverified {
		t.Fatalf("duplicate outcome = %+v", out)
	}
	if n, _ := st.CountFalseCommits("task-1"); n != 3 {
		t.Fatalf("count after duplicate = %d, want 3", n)
	}

	// A corrected result with the required evidence passes the
	// gate into review.
	good := base
	good.Verification = []task.VerificationEvidence{
		{Kind: task.EvidenceTestsPassed, Detail: "go test ./... ok"}}
	out = submitResult(t, st, "task-1", "env-r5", good, t0.Add(15*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("verified outcome = %+v", out)
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskAwaitingReview || got.ResultEnvelopeID != "env-r5" {
		t.Fatalf("task after verified result = %+v", got)
	}
}

func TestVerificationGateLegacyPayloadAndStandalonePath(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	// Legacy record: minimal payload, no contract. The envelope
	// path (parsed result present) gates against the
	// deterministic default contract.
	createNamed(t, st, "task-legacy", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-legacy", "worker-a", true, "",
		"env-acc", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	out := submitResult(t, st, "task-legacy", "env-r1", task.Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{}, PlanRevision: 1,
	}, t0.Add(10*time.Minute))
	if out.Disposition != ResultReturnedUnverified ||
		out.ErrorCode != task.ErrCodeContextMismatch ||
		out.ContextHandle != "ctx-task-legacy" {
		t.Fatalf("legacy gate outcome = %+v", out)
	}
	// Echoing the default handle with a receipt passes.
	out = submitResult(t, st, "task-legacy", "env-r2", task.Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{}, PlanRevision: 1,
		ContextHandle: "ctx-task-legacy",
		Verification: []task.VerificationEvidence{
			{Kind: task.EvidenceExecutionReceipt, Detail: "ran the audit"}},
	}, t0.Add(11*time.Minute))
	if out.Disposition != ResultPendingReview {
		t.Fatalf("legacy verified outcome = %+v", out)
	}

	// Standalone RecordResult over a contract task has no
	// content to judge: missing evidence, returned and logged —
	// the gate cannot be bypassed by omitting the result.
	createContractTask(t, st, "task-2")
	out2, err := st.RecordResult("task-2", "worker-a", "env-r9", t0.Add(20*time.Minute))
	if err != nil || out2.Disposition != ResultReturnedUnverified ||
		out2.ErrorCode != task.ErrCodeContextMismatch {
		t.Fatalf("standalone over contract = %+v err=%v", out2, err)
	}
}
