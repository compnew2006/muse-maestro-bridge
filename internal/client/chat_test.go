package client_test

import (
	"context"
	"testing"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/protocol"
)

// chat.open is maestro-originated work: a valid request queues for
// the woken agent, a malformed one is rejected visibly, and the
// member replies (chat.opened / chat.unavailable) go to the maestro
// only, strictly shaped, never originated by a member as chat.open.
func TestChatPayloadValidatedAtBothEnds(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageChatOpen,
		Payload: []byte(`{"topic":"t","purpose":"p"}`),
	}); err == nil {
		t.Fatal("member-originated chat.open sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "reviewer-b", Type: protocol.MessageChatOpened,
		Payload: []byte(`{"topic":"t"}`),
	}); err == nil {
		t.Fatal("chat.opened to another member sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageChatUnavailable,
		Payload: []byte(`{"topic":"t","reason_code":"busy"}`),
	}); err == nil {
		t.Fatal("malformed chat.unavailable sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageChatOpened, TaskID: "task-1",
		Payload: []byte(`{"topic":"t","task_id":"task-2"}`),
	}); err == nil {
		t.Fatal("chat.opened with envelope/payload task mismatch sent")
	}
	if _, err := f.client.ReplyChatUnavailable(ctx, "PrintFlow pricing", "task-1",
		"no_side_chat_tool", "working in the wake turn; owner asked to open the chat", "chat-reply-1"); err != nil {
		t.Fatalf("valid chat.unavailable reply refused: %v", err)
	}
	if _, err := f.client.ReplyChatOpened(ctx, "PrintFlow pricing", "task-1",
		"PrintFlow pricing", "", "chat-reply-2"); err != nil {
		t.Fatalf("valid chat.opened reply refused: %v", err)
	}

	f.deliverFromMaestro("chat-open-good", protocol.MessageChatOpen, "task-1",
		[]byte(`{"topic":"PrintFlow pricing","purpose":"verify formulas","task_id":"task-1"}`))
	f.deliverFromMaestro("chat-open-bad", protocol.MessageChatOpen, "",
		[]byte(`{"topic":"t"}`))
	f.deliverFromMaestro("chat-opened-misdirected", protocol.MessageChatOpened, "",
		[]byte(`{"topic":"t"}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	good, ok := f.queueByID("chat-open-good")
	if !ok || good.State != client.StatePending {
		t.Fatalf("valid chat.open not queued: %+v ok=%v", good, ok)
	}
	bad, ok := f.queueByID("chat-open-bad")
	if !ok || bad.State != client.StateRejected {
		t.Fatalf("malformed chat.open not visibly rejected: %+v ok=%v", bad, ok)
	}
	misdirected, ok := f.queueByID("chat-opened-misdirected")
	if !ok || misdirected.State != client.StateRejected {
		t.Fatalf("misdirected chat.opened not rejected: %+v ok=%v", misdirected, ok)
	}
}
