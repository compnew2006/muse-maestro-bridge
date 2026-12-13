package maestro

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Task 13 failure drills. Each drill is a named test so the launch
// evidence is rerunnable: maestro restart mid-project, member
// offline then returns, stale skill blocked from sensitive work,
// revoked invite rejected.

func TestDrillMaestroRestartMidProject(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "maestro.db")
	mailbox := newFakeMailbox()
	server := httptest.NewServer(mailbox.handler())
	defer server.Close()
	maestroID := mustIdentity(t, "maestro", protocol.RoleMaestro)
	workerID := mustIdentity(t, "worker-a", protocol.RoleWorker)
	reviewerID := mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	tokens := map[string]string{}
	join := func(member string) {
		mailbox.seedInvite(member, "mailbox-invite-"+member)
		token, err := JoinMailbox(ctx, server.URL, member, "mailbox-invite-"+member, nil)
		if err != nil {
			t.Fatal(err)
		}
		tokens[member] = token
	}
	open := func() (*store.Store, *Service) {
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(st, maestroID,
			&MailboxClient{BaseURL: server.URL, Member: "maestro", Token: tokens["maestro"]},
			Config{Now: func() time.Time { return t0 }}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return st, svc
	}
	join("maestro")
	join("worker-a")
	join("reviewer-a")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []*protocol.Identity{maestroID, workerID, reviewerID} {
		if _, err := st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
			t.Fatal(err)
		}
		if err := st.ConfirmFingerprint(id.Member(), id.Fingerprint(), "owner", t0); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(st, maestroID,
		&MailboxClient{BaseURL: server.URL, Member: "maestro", Token: tokens["maestro"]},
		Config{Now: func() time.Time { return t0 }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProject(ctx, projectParams("proj-drill")); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox before restart=%d want 1", got)
	}
	// Maestro dies mid-project; a fresh process reopens the same
	// database and resumes. No step, checkpoint, or envelope may
	// duplicate, and the chain continues to acceptance.
	st.Close()
	st2, svc2 := open()
	defer st2.Close()
	results, err := svc2.ResumeProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || len(results[0].Started) != 0 {
		t.Fatalf("resume after restart duplicated start: %+v", results)
	}
	if got := mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after restart=%d want 1 (no duplicate assign)", got)
	}
	detail, found, err := st2.GetProject("proj-drill")
	if err != nil || !found || detail.Rollup.InFlight != 1 || detail.Rollup.Waiting != 2 {
		t.Fatalf("project after restart=%+v found=%v err=%v", detail.Rollup, found, err)
	}
	if err := st2.VerifyAudit(); err != nil {
		t.Fatalf("audit chain broken across restart: %v", err)
	}
}

func TestDrillMemberOfflineThenReturns(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	// Worker is offline: assignment queues durably at the maestro
	// and in the relay; nothing is lost and absence is alerted.
	if err := f.st.TouchMember("worker-a", protocol.CurrentSkillVersion, nil, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AssignTask(ctx, assignParams("task-offline", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if kinds := alertKinds(t, f); kinds["member_absent"] == "" {
		t.Fatalf("absence not alerted: %v", kinds)
	}
	depths, _, err := f.st.QueueDepths()
	if err != nil || depths["worker-a"] != 1 {
		t.Fatalf("queued for offline worker=%v err=%v", depths, err)
	}
	// Worker returns and announces: redelivery is idempotent in
	// the relay (still one copy), absence clears.
	f.now = t0.Add(5 * time.Minute)
	announce, err := protocol.NewAnnounceEnvelope(f.worker, "maestro",
		"ann-return", "ann-return", protocol.CurrentSkillVersion, nil, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, announce)
	if _, err := f.svc.PollMailbox(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after return=%d want exactly 1", got)
	}
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if kinds := alertKinds(t, f); kinds["member_absent"] != "" {
		t.Fatalf("absence alert not cleared after return: %v", kinds)
	}
}

func TestDrillStaleSkillBlockedFromSensitive(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if err := f.st.TouchMember("worker-a", "muse-bridge/1.7.0", nil, t0); err != nil {
		t.Fatal(err)
	}
	params := assignParams("task-sens", "worker-a", task.SideEffectRepeatable)
	params.Assign.Sensitivity = task.SensitivitySensitive
	params.Assign.ClassificationReason = "listed sensitive action"
	if _, err := f.svc.AssignTask(ctx, params); !errors.Is(err, store.ErrStaleSkill) {
		t.Fatalf("sensitive assign to stale err=%v want ErrStaleSkill", err)
	}
	if _, found, _ := f.st.GetTask("task-sens"); found {
		t.Fatal("sensitive task recorded for stale member")
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 0 {
		t.Fatalf("sensitive envelope sent to stale member: inbox=%d", got)
	}
	kinds := alertKinds(t, f)
	if detail := kinds["stale_skill"]; !strings.Contains(detail, "worker-a") {
		t.Fatalf("stale_skill alert=%q all=%v", detail, kinds)
	}
	// After updating and re-announcing, sensitive work flows to
	// the owner gate as usual.
	if err := f.st.TouchMember("worker-a", protocol.CurrentSkillVersion, nil, t0); err != nil {
		t.Fatal(err)
	}
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil || created.State != store.TaskAwaitingOwnerApproval {
		t.Fatalf("sensitive assign after update=%+v err=%v", created, err)
	}
}

func TestDrillRevokedInviteRejected(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	issued, err := issueInviteApproved(t, f.st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := f.st.RevokeInvite("worker-a", "owner", "drill: suspected leak", t0)
	if err != nil || !revoked {
		t.Fatalf("revoke=%v err=%v", revoked, err)
	}
	f.joinMailbox(t, "worker-a")
	joinEnv, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued.Secret, protocol.CurrentSkillVersion, nil, "join-revoked", "join-revoked", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, joinEnv)
	res, err := f.svc.PollMailbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Joined != 0 || res.Rejected != 1 {
		t.Fatalf("revoked invite poll=%+v want joined=0 rejected=1", res)
	}
	if _, found, _ := f.st.GetMember("worker-a"); found {
		t.Fatal("revoked invite registered a member")
	}
	// A fresh invite for the same member still works: revocation
	// is per-invite, not a ban.
	issued2, err := issueInviteApproved(t, f.st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	join2, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued2.Secret, protocol.CurrentSkillVersion, nil, "join-fresh", "join-fresh", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Join(join2); err != nil {
		t.Fatalf("fresh invite after revocation rejected: %v", err)
	}
}

// End-to-end launch drill (plan Task 13): a general owner task is
// assigned, executed, owner intervenes once mid-flight (relayed
// narrow), the team obeys and logs it, review accepts by
// sensitivity, and the accepted summary reaches the owner surface.
func TestDrillEndToEndOwnerTaskWithIntervention(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-e2e", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-e2e-acc", protocol.MessageTaskAccept, "task-e2e",
		[]byte(`{"accepted":true,"plan_revision":1}`))
	// Owner intervenes mid-flight: narrow to the summary only.
	updated, event, err := f.svc.RelayOwnerOverride(ctx, "task-e2e", "", "narrow",
		"owner: summary only", "only the summary")
	if err != nil || updated.State != store.TaskPausedOwner || event.EnvelopeID == "" {
		t.Fatalf("override = %+v event=%+v err=%v", updated, event, err)
	}
	// Old-plan progress is refused on record while paused.
	res := f.submitFrom(t, f.worker, "env-e2e-prog", protocol.MessageTaskProgress, "task-e2e",
		[]byte(`{"state":"running","done":"x","next":"y","plan_revision":1}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Refusal != "owner_paused" {
		t.Fatalf("progress while paused = %+v", res.TaskOutcome)
	}
	updated, err = f.svc.ResumeOwnerPause(ctx, "task-e2e", "maestro", "owner confirmed narrowed scope")
	if err != nil || updated.PlanRevision != 2 {
		t.Fatalf("resume = %+v err=%v", updated, err)
	}
	f.submitFrom(t, f.worker, "env-e2e-acc2", protocol.MessageTaskAccept, "task-e2e",
		[]byte(`{"accepted":true,"plan_revision":2}`))
	f.submitFrom(t, f.worker, "env-e2e-res", protocol.MessageTaskResult, "task-e2e",
		[]byte(`{"outcome":"summary done","evidence":"drill output","open_risks":[],"plan_revision":2,"context_handle":"ctx-task-e2e","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
	f.submitFrom(t, f.reviewer, "env-e2e-ver", protocol.MessageReviewVerdict, "task-e2e",
		[]byte(`{"verdict":"accept","reason":"evidence holds","findings":[],"result_ref":"env-e2e-res","round":1}`))
	got, found, err := f.st.GetTask("task-e2e")
	if err != nil || !found || got.State != store.TaskAccepted {
		t.Fatalf("final task = %+v found=%v err=%v", got, found, err)
	}
	kinds := alertKinds(t, f)
	if detail := kinds["task_accepted"]; !strings.Contains(detail, "task-e2e") ||
		!strings.Contains(detail, "summary done") {
		t.Fatalf("owner summary alert = %q all=%v", detail, kinds)
	}
	if err := f.st.VerifyAudit(); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}
