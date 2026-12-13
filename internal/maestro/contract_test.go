package maestro

import (
	"context"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Agent Contract Protocol (ADR-0008): the maestro fills a default
// contract when the caller omits one, the verification gate
// returns an unverified result with a structured code (member
// notified, false commit logged, no review opened), and a
// corrected result passes into review.
func TestDefaultContractAndVerificationGateReturn(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	created, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a",
		task.SideEffectRepeatable))
	if err != nil {
		t.Fatal(err)
	}
	assign, err := task.ParseAssign(created.AssignPayload)
	if err != nil {
		t.Fatal(err)
	}
	if assign.Contract == nil || assign.Contract.ContextHandle != "ctx-task-1" ||
		len(assign.Contract.RequiredEvidence) != 1 ||
		assign.Contract.RequiredEvidence[0] != task.EvidenceExecutionReceipt ||
		len(assign.Contract.FileScope) == 0 || len(assign.Contract.Tools) == 0 ||
		len(assign.Contract.AllowedActions) == 0 ||
		assign.Contract.TimeBudgetSeconds <= 0 {
		t.Fatalf("stored contract = %+v", assign.Contract)
	}

	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-1", protocol.MessageTaskAccept,
		"task-1", []byte(`{"accepted":true,"plan_revision":1}`))
	inboxBefore := f.mailbox.inboxCount("worker-a")

	// Result without handle/evidence: returned, not pending review.
	f.now = t0.Add(10 * time.Minute)
	result := f.submitFrom(t, f.worker, "env-result-1", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done","evidence":"trust me","open_risks":[],"plan_revision":1}`))
	if result.TaskOutcome == nil ||
		result.TaskOutcome.Disposition != store.ResultReturnedUnverified ||
		result.TaskOutcome.ErrorCode != task.ErrCodeContextMismatch {
		t.Fatalf("returned outcome = %+v", result.TaskOutcome)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.State != store.TaskRunning {
		t.Fatalf("task state = %s, want running after return", got.State)
	}
	// Member notified with the code; false commit logged + alerted.
	if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
		t.Fatalf("worker inbox = %d, want %d (return notice)", n, inboxBefore+1)
	}
	if n, err := f.svc.CountFalseCommits("task-1"); err != nil || n != 1 {
		t.Fatalf("false commits = %d err=%v", n, err)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "task_false_commit" {
			found = true
		}
	}
	if !found {
		t.Fatalf("false-commit alert missing: %+v", alerts)
	}
	// No review round opened for a returned result.
	if rounds, err := f.st.ReviewRounds("task-1"); err != nil || len(rounds) != 0 {
		t.Fatalf("review rounds = %+v err=%v", rounds, err)
	}

	// Corrected result echoing the handle with the required
	// evidence passes into review.
	f.now = t0.Add(12 * time.Minute)
	result = f.submitFrom(t, f.worker, "env-result-2", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done","evidence":"ran it","open_risks":[],"plan_revision":1,`+
			`"context_handle":"ctx-task-1",`+
			`"verification":[{"kind":"execution_receipt","detail":"audit run, output attached"}]}`))
	if result.TaskOutcome == nil ||
		result.TaskOutcome.Disposition != store.ResultPendingReview {
		t.Fatalf("verified outcome = %+v", result.TaskOutcome)
	}
	got, _, _ = f.st.GetTask("task-1")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("task state = %s, want awaiting_review", got.State)
	}
}
