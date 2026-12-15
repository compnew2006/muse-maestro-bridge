package client_test

import (
	"context"
	"testing"

	"wakilmesh/internal/client"
	"wakilmesh/internal/protocol"
)

// Task lifecycle payloads are validated at both ends that can read
// them, like memory payloads: a malformed accept/progress/result
// never leaves this account, and a malformed or misdirected assign
// is rejected visibly instead of queued as work.
func TestTaskPayloadValidatedAtBothEnds(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskAccept, TaskID: "task-1",
		Payload: []byte(`{"accepted":false}`), // decline without reason
	}); err == nil {
		t.Fatal("reasonless decline sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Payload: []byte(`{"outcome":"done"}`), // no evidence/open_risks
	}); err == nil {
		t.Fatal("evidence-free result sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskAccept, TaskID: "task-1",
		Payload: []byte(`{"accepted":true,"plan_revision":1}`),
	}); err != nil {
		t.Fatalf("valid accept not accepted: %v", err)
	}

	// Inbound: a well-formed assign from the maestro queues as work;
	// a malformed one is rejected visibly.
	f.deliverFromMaestro("assign-good", protocol.MessageTaskAssign, "task-1",
		[]byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.deliverFromMaestro("assign-bad", protocol.MessageTaskAssign, "task-2",
		[]byte(`{"title":"t","goal":"g"}`))
	// A well-formed but contract-less assign (pre-contract
	// maestro) is answered with a clear note: unbounded work does not queue.
	f.deliverFromMaestro("assign-nocontract", protocol.MessageTaskAssign, "task-3",
		[]byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`))
	// Lifecycle replies addressed to a member are misdirected: the
	// maestro is the lifecycle record.
	f.deliverFromMaestro("result-misdirected", protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"done","evidence":"x","open_risks":[],"plan_revision":1}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	good, ok := f.queueByID("assign-good")
	if !ok || good.State != client.StatePending {
		t.Fatalf("valid assign not queued: %+v ok=%v", good, ok)
	}
	bad, ok := f.queueByID("assign-bad")
	if !ok || bad.State != client.StateRejected || bad.Reason != "invalid_task_payload" {
		t.Fatalf("malformed assign not visibly rejected: %+v ok=%v", bad, ok)
	}
	nc, ok := f.queueByID("assign-nocontract")
	if !ok || nc.State != client.StateRejected || nc.Reason != "contract_missing" {
		t.Fatalf("contract-less assign not visibly rejected: %+v ok=%v", nc, ok)
	}
	misdirected, ok := f.queueByID("result-misdirected")
	if !ok || misdirected.State != client.StateRejected {
		t.Fatalf("misdirected result not rejected: %+v ok=%v", misdirected, ok)
	}
}

// Review payloads (Task 8) follow the same both-ends rule, plus
// direction: requests come only from the maestro, verdicts go only
// to the maestro — a verdict to another reviewer would break
// verdict independence and never leaves this account.
func TestReviewPayloadValidatedAtBothEnds(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	verdict := []byte(`{"verdict":"accept","reason":"evidence holds","findings":[],"result_ref":"env-r1","round":1}`)
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "reviewer-b", Type: protocol.MessageReviewVerdict, TaskID: "task-1",
		Payload: verdict,
	}); err == nil {
		t.Fatal("verdict to another reviewer sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageReviewVerdict, TaskID: "task-1",
		Payload: []byte(`{"verdict":"repair","reason":"r","findings":[],"result_ref":"env-r1","round":1}`),
	}); err == nil {
		t.Fatal("repair verdict without findings sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageReviewVerdict, TaskID: "task-1",
		Payload: verdict,
	}); err != nil {
		t.Fatalf("valid verdict to maestro not accepted: %v", err)
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageReviewRequest, TaskID: "task-1",
		Payload: []byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"normal","round":1,"result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`),
	}); err == nil {
		t.Fatal("member-originated review request sent")
	}

	f.deliverFromMaestro("review-good", protocol.MessageReviewRequest, "task-1",
		[]byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"sensitive","round":1,"result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`))
	f.deliverFromMaestro("verdict-misdirected", protocol.MessageReviewVerdict, "task-1", verdict)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	good, ok := f.queueByID("review-good")
	if !ok || good.State != client.StatePending {
		t.Fatalf("valid review request not queued: %+v ok=%v", good, ok)
	}
	misdirected, ok := f.queueByID("verdict-misdirected")
	if !ok || misdirected.State != client.StateRejected {
		t.Fatalf("misdirected verdict not rejected: %+v ok=%v", misdirected, ok)
	}
}
