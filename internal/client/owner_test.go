package client_test

import (
	"context"
	"testing"

	"wakilmesh/internal/client"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Owner-gate direction at the member end: a member never sends
// owner.override or an assign, owner-gate maestro notes go to the
// maestro alone, a pending sensitive assign is rejected visibly,
// and the strict report helpers build valid shapes.
func TestOwnerGateDirectionAtClient(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageOwnerOverride, TaskID: "task-1",
		Payload: []byte(`{"action":"pause","detail":"stop"}`),
	}); err == nil {
		t.Fatal("member-sent owner.override accepted")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "reviewer-b", Type: protocol.MessageEscalate, TaskID: "task-1",
		Payload: []byte(`{"kind":"owner-override-direct","task_id":"task-1","action":"pause","detail":"owner said stop"}`),
	}); err == nil {
		t.Fatal("direct report to a peer sent")
	}
	if _, err := f.client.ReportDirect(ctx, "task-1", task.DirectPause,
		"owner told me to stop", "", "", "direct-1"); err != nil {
		t.Fatalf("direct report not accepted: %v", err)
	}
	if _, err := f.client.RequestOwnerApproval(ctx, "task-1",
		"about to pay", []task.SensitiveAction{task.SensitiveMoney}, "approval-1"); err != nil {
		t.Fatalf("approval request not accepted: %v", err)
	}
	if _, err := f.client.RequestOwnerApproval(ctx, "task-1",
		"nothing named", nil, "approval-2"); err == nil {
		t.Fatal("approval request without sensitive actions sent")
	}

	// Pending sensitive assign never queues as work.
	f.deliverFromMaestro("assign-pending", protocol.MessageTaskAssign, "task-9",
		[]byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"sensitive","classification_reason":"money","sensitive_actions":["money"],"owner_approval":"pending","plan_revision":1,"side_effect_class":"never-auto-retry","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.deliverFromMaestro("override-good", protocol.MessageOwnerOverride, "task-1",
		[]byte(`{"action":"narrow","detail":"owner narrowed","narrowed_scope":"summary only"}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pending, ok := f.queueByID("assign-pending")
	if !ok || pending.State != client.StateRejected || pending.Reason != "owner_approval_pending" {
		t.Fatalf("pending sensitive assign = %+v ok=%v", pending, ok)
	}
	override, ok := f.queueByID("override-good")
	if !ok || override.State != client.StatePending {
		t.Fatalf("relayed override not queued: %+v ok=%v", override, ok)
	}
}

// Note to the maestro senders set the structured code where one applies
// (ADR-0008): approval request and sensitivity raise default to
// permission_denied, a direct note to the maestro report to blocked, an
// explicit code wins, and a wrong-category code is not accepted
// before sealing.
func TestOwnerEscalateCodesSetBySender(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, err := f.client.RequestOwnerApproval(ctx, "task-1",
		"about to pay", []task.SensitiveAction{task.SensitiveMoney},
		"approval-code-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.RaiseSensitivityWithCode(ctx, "task-1",
		"touches payments", []task.SensitiveAction{task.SensitiveMoney},
		task.ErrCodeBlockerOwner, "raise-code-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.ReportDirect(ctx, "task-1", task.DirectEscalate,
		"owner said note to the maestro", "", "", "direct-code-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.RequestOwnerApprovalWithCode(ctx, "task-1",
		"about to pay", []task.SensitiveAction{task.SensitiveMoney},
		task.ErrCodeHonestError, "approval-code-bad"); err == nil {
		t.Fatal("gate code accepted as maestro-note code")
	}

	codes := map[string]task.ErrorCode{}
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type != protocol.MessageEscalate {
			continue
		}
		plain, err := env.OpenPayload(f.maestro)
		if err != nil {
			t.Fatal(err)
		}
		esc, err := task.ParseEscalate(plain)
		if err != nil {
			continue // non-owner-gate note to the maestro notices
		}
		codes[esc.Kind] = esc.Code
	}
	if codes[task.EscalateOwnerApproval] != task.ErrCodePermissionDenied ||
		codes[task.EscalateSensitivityRaise] != task.ErrCodeBlockerOwner ||
		codes[task.EscalateOwnerOverrideDirect] != task.ErrCodeBlocked {
		t.Fatalf("maestro-note codes on the wire = %v", codes)
	}
}
