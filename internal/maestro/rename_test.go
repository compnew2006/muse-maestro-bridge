package maestro

import (
	"context"
	"testing"

	"wakilmesh/internal/protocol"
)

// After a rename, the member stays connected in every
// intermediate state: announce/heartbeat under the old name land
// on the new roster row, maestro mail addressed to the old name
// seals to the new one, and a mailbox sender that already moved
// to the new name may carry an envelope signed under the old.
func TestRenameKeepsMemberConnected(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	req, err := f.st.RequestMemberRename("worker-a", "worker-b", "maestro", "owner order", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ExecuteMemberRename(req.ID, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	// Mailbox D1 rename: same token, new member_id.
	f.mailbox.mu.Lock()
	for token, member := range f.mailbox.tokens {
		if member == "worker-a" {
			f.mailbox.tokens[token] = "worker-b"
		}
	}
	f.mailbox.mu.Unlock()

	// Announce under the old name (client not renamed yet).
	announce, err := protocol.NewAnnounceEnvelope(f.worker, "maestro",
		"ann-old", "ann-old", protocol.CurrentSkillVersion, []string{"go"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Submit(ctx, announce); err != nil {
		t.Fatalf("old-name announce: %v", err)
	}
	member, ok, err := f.st.GetMember("worker-b")
	if err != nil || !ok || member.LastAnnounceAt == nil || !member.Confirmed {
		t.Fatalf("worker-b after old announce = %+v ok=%v err=%v", member, ok, err)
	}

	// Maestro mail addressed to the old name seals to the new.
	sent, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageEscalate, "",
		protocol.ScopePairwise, "notice-1", []byte(`{"kind":"notice","detail":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if sent.To != "worker-b" {
		t.Fatalf("sent.To = %s, want worker-b", sent.To)
	}
	if n := f.mailbox.inboxCount("worker-b"); n != 1 {
		t.Fatalf("mailbox worker-b inbox = %d, want 1", n)
	}

	// Heartbeat under the old name acks the new name's queue.
	heartbeat, err := protocol.NewHeartbeatEnvelope(f.worker, f.maestro.Public(),
		protocol.HeartbeatPayload{
			SkillVersion: protocol.CurrentSkillVersion,
			AckedIDs:     []string{sent.ID},
		}, "hb-old", "hb-old", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Submit(ctx, heartbeat); err != nil {
		t.Fatalf("old-name heartbeat: %v", err)
	}
	pending, err := f.st.PendingFor("worker-b", 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending worker-b = %d err=%v, want acked", len(pending), err)
	}

	// Envelope signed under the old name, transported by the
	// renamed mailbox row: poll accepts, not sender_mismatch.
	env := sealedEnv(t, f.worker, f.maestro.Public(), "esc-old",
		protocol.MessageEscalate, "", []byte(`{"kind":"notice","detail":"still here"}`), t0)
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.clientFor("worker-a").Send(ctx, "worker-a.esc-old", "maestro", string(wire)); err != nil {
		t.Fatal(err)
	}
	result, err := f.svc.PollMailbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Rejected != 0 || result.Routed != 1 {
		t.Fatalf("poll = %+v, want 1 routed 0 rejected", result)
	}
}

// Repair: alerts raised from an old-name envelope record the
// current name, so alert clearing/ownership never splits across
// the rename.
func TestRenameOldNameAlertRecordsCurrentName(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	req, err := f.st.RequestMemberRename("worker-a", "worker-b", "maestro", "owner order", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ExecuteMemberRename(req.ID, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-chat-unavailable-old", protocol.MessageChatUnavailable, "",
		[]byte(`{"topic":"After rename","reason_code":"no_side_chat_tool","detail":"old name envelope"}`))
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, alert := range alerts {
		if alert.Kind == "chat_unavailable" {
			if alert.Member != "worker-b" {
				t.Fatalf("chat_unavailable alert member = %q, want worker-b", alert.Member)
			}
			return
		}
	}
	t.Fatalf("chat_unavailable alert missing: %+v", alerts)
}
