package maestro

import (
	"context"
	"strings"
	"testing"

	"muse-maestro-bridge/internal/protocol"
)

// chat.open flows maestro → member only, sealed, with the strict
// topic/purpose[/task_id] shape; the member answers chat.opened or
// chat.unavailable to the maestro only.
func TestChatOpenRoundTrip(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	env, duplicate, err := f.svc.ChatOpen(ctx, "worker-a", "PrintFlow pricing",
		"verify the 9 pricing formulas", "task-1", "chat-open-1")
	if err != nil || duplicate {
		t.Fatalf("ChatOpen = %+v duplicate=%v err=%v", env, duplicate, err)
	}
	if env.Type != protocol.MessageChatOpen || env.To != "worker-a" || env.TaskID != "task-1" {
		t.Fatalf("chat.open envelope = %+v", env)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox = %d, want 1 chat.open", got)
	}
	// Retry with the same key+content: duplicate, no second copy.
	_, duplicate, err = f.svc.ChatOpen(ctx, "worker-a", "PrintFlow pricing",
		"verify the 9 pricing formulas", "task-1", "chat-open-1")
	if err != nil || !duplicate {
		t.Fatalf("ChatOpen retry duplicate=%v err=%v", duplicate, err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after retry = %d, want 1", got)
	}
	// Malformed requests never leave: blank topic, unknown member,
	// the maestro itself.
	if _, _, err := f.svc.ChatOpen(ctx, "worker-a", "  ", "p", "", ""); err == nil {
		t.Fatal("blank topic chat.open sent")
	}
	if _, _, err := f.svc.ChatOpen(ctx, "nobody", "t", "p", "", ""); err == nil {
		t.Fatal("chat.open to unknown member sent")
	}
	if _, _, err := f.svc.ChatOpen(ctx, "maestro", "t", "p", "", ""); err == nil {
		t.Fatal("chat.open to the maestro sent")
	}
	// Generic send cannot bypass the recorded chat-open path, and
	// the maestro never originates the member replies.
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageChatOpen,
		"", protocol.ScopePrivate, "", []byte(`{"topic":"t","purpose":"p"}`)); err == nil {
		t.Fatal("generic send carried chat.open")
	}
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageChatOpened,
		"", protocol.ScopePrivate, "", []byte(`{"topic":"t"}`)); err == nil {
		t.Fatal("maestro originated chat.opened")
	}

	// Member replies opened: accepted, queued for the maestro.
	f.submitFrom(t, f.worker, "env-chat-opened", protocol.MessageChatOpened, "task-1",
		[]byte(`{"topic":"PrintFlow pricing","chat_title":"PrintFlow pricing","task_id":"task-1"}`))
	// Member replies unavailable: accepted and raised as an alert —
	// the owner may have to open the chat, so it is never silent.
	f.submitFrom(t, f.worker, "env-chat-unavailable", protocol.MessageChatUnavailable, "",
		[]byte(`{"topic":"Other topic","reason_code":"no_side_chat_tool","detail":"working in the wake turn; owner asked to open the chat"}`))
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "chat_unavailable" && alert.Member == "worker-a" &&
			strings.Contains(alert.Detail, "Other topic") {
			found = true
		}
	}
	if !found {
		t.Fatalf("chat_unavailable alert missing: %+v", alerts)
	}
}

// Direction and shape are enforced at the maestro gate: a member
// cannot originate chat.open, replies cannot go to another member,
// malformed replies and task-binding mismatches are refused.
func TestChatDirectionAndShapeEnforced(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	memberOpen := sealedEnv(t, f.worker, f.reviewer.Public(), "env-chat-forged",
		protocol.MessageChatOpen, "", []byte(`{"topic":"t","purpose":"p"}`), f.now)
	if _, err := f.svc.Submit(ctx, memberOpen); err == nil {
		t.Fatal("member-originated chat.open accepted")
	}
	replyToPeer := sealedEnv(t, f.worker, f.reviewer.Public(), "env-chat-peer",
		protocol.MessageChatOpened, "", []byte(`{"topic":"t"}`), f.now)
	if _, err := f.svc.Submit(ctx, replyToPeer); err == nil {
		t.Fatal("chat.opened to another member accepted")
	}
	malformed := sealedEnv(t, f.worker, f.maestro.Public(), "env-chat-bad",
		protocol.MessageChatUnavailable, "", []byte(`{"topic":"t","reason_code":"busy"}`), f.now)
	if _, err := f.svc.Submit(ctx, malformed); err == nil {
		t.Fatal("malformed chat.unavailable accepted")
	}
	mismatch := sealedEnv(t, f.worker, f.maestro.Public(), "env-chat-mismatch",
		protocol.MessageChatOpened, "task-1",
		[]byte(`{"topic":"t","task_id":"task-2"}`), f.now)
	if _, err := f.svc.Submit(ctx, mismatch); err == nil {
		t.Fatal("chat.opened with envelope/payload task mismatch accepted")
	}
}
