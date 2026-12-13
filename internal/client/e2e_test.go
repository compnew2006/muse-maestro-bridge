package client_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/maestro"
	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

func issueInviteApproved(t *testing.T, st *store.Store, member string, role protocol.Role, ttl time.Duration, now time.Time) (protocol.IssuedInvite, error) {
	t.Helper()
	req, err := st.RequestInvite(member, role, ttl, "maestro", "test invite", now)
	if err != nil {
		return protocol.IssuedInvite{}, err
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	return st.IssueApprovedInvite(req.ID, "maestro", now)
}

// End to end against the real maestro service (Task 3) over a relay
// mirroring the Worker: invite join, owner fingerprint confirmation,
// announce, heartbeat, task delivery, wake claim, result, and
// heartbeat ack clearing the maestro queue. The live second-account
// check needs the owner's account and invites; this is the local
// proof that both sides speak the same protocol.
func TestEndToEndWithMaestroService(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil)

	// Maestro side: store + service joined to the same relay.
	st, err := store.Open(filepath.Join(t.TempDir(), "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.RegisterMember(f.maestro.Public(), "skill-1", nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("maestro", f.maestro.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	f.mailbox.seedInvite("maestro", "mailbox-invite-maestro")
	maestroToken, err := maestro.JoinMailbox(ctx, f.server.URL, "maestro", "mailbox-invite-maestro", nil)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := maestro.NewService(st, f.maestro,
		&maestro.MailboxClient{BaseURL: f.server.URL, Member: "maestro", Token: maestroToken},
		maestro.Config{Now: func() time.Time { return f.now }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}

	// Client joins: mailbox invite, then sealed protocol join.
	f.mailbox.seedInvite("worker-a", "mailbox-invite-worker")
	if err := f.client.JoinMailbox(ctx, "mailbox-invite-worker"); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Join(ctx, issued.Secret); err != nil {
		t.Fatal(err)
	}
	res, err := svc.PollMailbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Joined != 1 || res.Rejected != 0 {
		t.Fatalf("maestro poll join: %+v", res)
	}
	member, ok, err := st.GetMember("worker-a")
	if err != nil || !ok {
		t.Fatalf("member: ok=%v err=%v", ok, err)
	}
	if member.Confirmed {
		t.Fatal("member confirmed before owner fingerprint check")
	}
	if member.Fingerprint != f.client.Fingerprint() || member.SkillVersion != "skill-1" ||
		len(member.Capabilities) != 2 {
		t.Fatalf("joined member: %+v", member)
	}
	// Owner confirms the fingerprint read from the member's chat.
	if err := st.ConfirmFingerprint("worker-a", f.client.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}

	// Announce on connect + heartbeat: roster refresh, last seen.
	if err := f.client.Announce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	res, err = svc.PollMailbox(ctx)
	if err != nil || res.Rejected != 0 {
		t.Fatalf("maestro poll announce/heartbeat: %+v err=%v", res, err)
	}
	member, _, _ = st.GetMember("worker-a")
	if member.LastSeenAt == nil {
		t.Fatal("last seen not updated by announce/heartbeat")
	}

	// Maestro assigns work through the lifecycle record; client
	// polls, queues durably, claims once.
	if _, err := svc.AssignTask(ctx, maestro.AssignTaskParams{
		TaskID: "task-1", Member: "worker-a",
		Assign: task.Assign{
			Title: "t", Goal: "summarize the report", ScopeOfWork: "s",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "routine", SideEffectClass: task.SideEffectRepeatable,
			Deliverable: "d",
		},
	}); err != nil {
		t.Fatal(err)
	}
	poll, err := f.client.PollOnce(ctx)
	if err != nil || poll.Accepted != 1 {
		t.Fatalf("client poll task: %+v err=%v", poll, err)
	}
	claimed, err := f.client.ClaimNext()
	if err != nil || claimed == nil ||
		!strings.Contains(string(claimed.Payload), "summarize the report") {
		t.Fatalf("claimed task: %+v err=%v", claimed, err)
	}
	if again, _ := f.client.ClaimNext(); again != nil {
		t.Fatalf("task claimed twice: %+v", again)
	}

	// Accept, then result, both sealed via the maestro; heartbeat
	// acks the task so the maestro stops redelivering it.
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskAccept, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"accepted":true,"plan_revision":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PollMailbox(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"outcome":"summary done","evidence":"e","open_risks":[],"plan_revision":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Done(claimed.EnvelopeID); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	res, err = svc.PollMailbox(ctx)
	if err != nil || res.Rejected != 0 {
		t.Fatalf("maestro poll result/heartbeat: %+v err=%v", res, err)
	}
	// The accept-confirmation notice is queued for the worker;
	// poll + heartbeat acks it too.
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PollMailbox(ctx); err != nil {
		t.Fatal(err)
	}
	depths, _, err := st.QueueDepths()
	if err != nil {
		t.Fatal(err)
	}
	if depths["worker-a"] != 0 {
		t.Fatalf("worker queue depth after heartbeat ack: %d", depths["worker-a"])
	}
	pending, err := st.PendingFor("maestro", 10)
	if err != nil {
		t.Fatal(err)
	}
	foundResult := false
	for _, item := range pending {
		if item.Envelope.Type == protocol.MessageTaskResult && item.Envelope.From == "worker-a" {
			foundResult = true
			plain, err := item.Envelope.OpenPayload(f.maestro)
			if err != nil || !strings.Contains(string(plain), "summary done") {
				t.Fatalf("result payload: %q err=%v", plain, err)
			}
		}
	}
	if !foundResult {
		t.Fatal("task result not queued for maestro")
	}
	if !strings.Contains(f.client.Fingerprint(), "-") {
		t.Fatal("fingerprint not grouped for owner reading")
	}
}
