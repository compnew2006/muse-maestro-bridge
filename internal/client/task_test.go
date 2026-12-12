package client_test

import (
	"context"
	"testing"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/protocol"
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
		Payload: []byte(`{"accepted":true}`),
	}); err != nil {
		t.Fatalf("valid accept refused: %v", err)
	}

	// Inbound: a well-formed assign from the maestro queues as work;
	// a malformed one is rejected visibly.
	f.deliverFromMaestro("assign-good", protocol.MessageTaskAssign, "task-1",
		[]byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`))
	f.deliverFromMaestro("assign-bad", protocol.MessageTaskAssign, "task-2",
		[]byte(`{"title":"t","goal":"g"}`))
	// Lifecycle replies addressed to a member are misdirected: the
	// maestro is the lifecycle record.
	f.deliverFromMaestro("result-misdirected", protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"done","evidence":"x","open_risks":[]}`))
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
	misdirected, ok := f.queueByID("result-misdirected")
	if !ok || misdirected.State != client.StateRejected {
		t.Fatalf("misdirected result not rejected: %+v ok=%v", misdirected, ok)
	}
}
