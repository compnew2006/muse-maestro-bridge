package client_test

import (
	"context"
	"testing"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/protocol"
)

// Memory payloads are validated at both ends that can read them:
// the sender refuses a malformed/raw-carrying payload before
// sealing, and the recipient rejects one visibly instead of
// queueing it as work.
func TestMemoryPayloadValidatedAtBothEnds(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageMemoryAnswer, Scope: protocol.ScopePairwise,
		Payload: []byte(`{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise","raw_record":"transcript"}`),
	}); err == nil {
		t.Fatal("raw-carrying answer sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageMemoryRefuse, Scope: protocol.ScopePairwise,
		Payload: []byte(`{"ask_id":"a","reason":"the figure itself is sensitive"}`),
	}); err == nil {
		t.Fatal("free-text refusal sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageMemoryAsk, Scope: protocol.ScopePairwise,
		Payload: []byte(`{"question":"q","why_needed":"w"}`),
	}); err != nil {
		t.Fatalf("valid ask refused: %v", err)
	}

	// Inbound: a structured answer queues; a raw-carrying one is
	// rejected visibly with its reason.
	f.deliverFromMaestro("ans-good", protocol.MessageMemoryAnswer, "",
		[]byte(`{"ask_id":"a","answer":"scoped","source":"note","date":"2026-12-10","confidence":"medium","scope":"pairwise"}`))
	f.deliverFromMaestro("ans-raw", protocol.MessageMemoryAnswer, "",
		[]byte(`{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise","records":["raw"]}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	good, ok := f.queueByID("ans-good")
	if !ok || good.State != client.StatePending {
		t.Fatalf("structured answer not queued: %+v ok=%v", good, ok)
	}
	raw, ok := f.queueByID("ans-raw")
	if !ok || raw.State != client.StateRejected || raw.Reason != "invalid_memory_payload" {
		t.Fatalf("raw answer not visibly rejected: %+v ok=%v", raw, ok)
	}
}
