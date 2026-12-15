package maestro

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// TestTrialTwoReviewersRepairInterruptRecover is the rerunnable local
// protocol trial behind docs/two-reviewer-trial.md: one sensitive
// task, two independent reviewers, a repair round, a maestro
// restart mid-review, duplicate verdict redelivery, and acceptance
// exactly once. A second task proves the reject-and-close path.
// Local identities only: this proves the protocol, not a live
// two-account deployment.
func TestTrialTwoReviewersRepairInterruptRecover(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "maestro.db")
	mailbox := newFakeMailbox()
	server := httptest.NewServer(mailbox.handler())
	defer server.Close()
	ids := map[string]*protocol.Identity{
		"maestro":    mustIdentity(t, "maestro", protocol.RoleMaestro),
		"worker-a":   mustIdentity(t, "worker-a", protocol.RoleWorker),
		"reviewer-a": mustIdentity(t, "reviewer-a", protocol.RoleReviewer),
		"reviewer-b": mustIdentity(t, "reviewer-b", protocol.RoleReviewer),
	}
	tokens := map[string]string{}
	for member := range ids {
		mailbox.seedInvite(member, "mailbox-invite-"+member)
		token, err := JoinMailbox(ctx, server.URL, member, "mailbox-invite-"+member, nil)
		if err != nil {
			t.Fatal(err)
		}
		tokens[member] = token
	}
	now := t0
	open := func() (*store.Store, *Service) {
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(st, ids["maestro"],
			&MailboxClient{BaseURL: server.URL, Member: "maestro", Token: tokens["maestro"]},
			Config{Now: func() time.Time { return now }}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return st, svc
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, err := st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
			t.Fatal(err)
		}
		if err := st.ConfirmFingerprint(id.Member(), id.Fingerprint(), "owner", t0); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(st, ids["maestro"],
		&MailboxClient{BaseURL: server.URL, Member: "maestro", Token: tokens["maestro"]},
		Config{Now: func() time.Time { return now }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	submit := func(svc *Service, from, envID string, typ protocol.MessageType, taskID, payload string) {
		t.Helper()
		env := sealedEnv(t, ids[from], ids["maestro"].Public(), envID, typ, taskID, []byte(payload), now)
		if _, err := svc.Submit(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	assignSensitive := func(svc *Service, id string) {
		t.Helper()
		params := assignParams(id, "worker-a", task.SideEffectRepeatable)
		params.Assign.Sensitivity = task.SensitivitySensitive
		created, err := svc.AssignTask(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		if created.State != store.TaskAwaitingOwnerApproval {
			t.Fatalf("sensitive task go arounded owner gate: %+v", created)
		}
		if _, _, err := svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, true, "trial"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		submit(svc, "worker-a", "env-acc-"+id, protocol.MessageTaskAccept, id,
			`{"accepted":true,"plan_revision":1}`)
		now = now.Add(time.Minute)
		submit(svc, "worker-a", "env-result-"+id, protocol.MessageTaskResult, id,
			`{"outcome":"done","evidence":"trial","open_risks":[],"plan_revision":1,"context_handle":"ctx-`+id+`","verification":[{"kind":"execution_receipt","detail":"trial run"}]}`)
	}

	// Round 1: reviewer-a repairs, reviewer-b accepts. Neither
	// request names the other reviewer; the repair verdict wins a
	// repair round and the executor is told.
	assignSensitive(svc, "trial-accept")
	for _, member := range []string{"reviewer-a", "reviewer-b"} {
		if got := mailbox.inboxCount(member); got != 1 {
			t.Fatalf("%s inbox=%d want 1 review request", member, got)
		}
		// Content-level independence: open the sealed request as its
		// reviewer; it must not name the other reviewer or any verdict.
		mailbox.mu.Lock()
		var body string
		for _, mid := range mailbox.order {
			if m := mailbox.messages[mid]; m.Recipient == member && !m.Acked {
				body = m.Body
			}
		}
		mailbox.mu.Unlock()
		env, err := protocol.Decode([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		payload, err := env.OpenPayload(ids[member])
		if err != nil {
			t.Fatal(err)
		}
		other := "reviewer-b"
		if member == "reviewer-b" {
			other = "reviewer-a"
		}
		if strings.Contains(string(payload), other) || strings.Contains(string(payload), "verdict") {
			t.Fatalf("request to %s leaks the other reviewer: %s", member, payload)
		}
	}
	now = now.Add(time.Hour)
	submit(svc, "reviewer-a", "env-v1a", protocol.MessageReviewVerdict, "trial-accept",
		`{"verdict":"repair","reason":"evidence thin","findings":["add timing"],"result_ref":"env-result-trial-accept","round":1}`)
	if got := mailbox.inboxCount("reviewer-b"); got != 1 {
		t.Fatalf("repair verdict leaked to reviewer-b: inbox=%d", got)
	}
	submit(svc, "reviewer-b", "env-v1b", protocol.MessageReviewVerdict, "trial-accept",
		`{"verdict":"accept","reason":"ok","findings":[],"result_ref":"env-result-trial-accept","round":1}`)
	got, _, _ := st.GetTask("trial-accept")
	if got.State != store.TaskAwaitingTieBreak {
		t.Fatalf("split verdict = %+v, want awaiting_tiebreak", got)
	}
	if _, err := svc.DecideReview(ctx, "trial-accept", task.VerdictRepair, "maestro", "repair findings stand"); err != nil {
		t.Fatal(err)
	}
	got, _, _ = st.GetTask("trial-accept")
	if got.State != store.TaskRepair || got.RepairRounds != 1 {
		t.Fatalf("after round 1 = %+v, want repair round 1", got)
	}
	if mailbox.inboxCount("worker-a") == 0 {
		t.Fatal("executor was not told to repair")
	}

	// Round 2 resubmission, then the maestro dies mid-review after
	// reviewer-a's accept. Restart on the same database; the same
	// verdict redelivered must not double-count, and reviewer-b's
	// accept closes the task exactly once.
	now = now.Add(time.Hour)
	submit(svc, "worker-a", "env-result-2", protocol.MessageTaskResult, "trial-accept",
		`{"outcome":"done with timing","evidence":"trial","open_risks":[],"plan_revision":1,"context_handle":"ctx-trial-accept","verification":[{"kind":"execution_receipt","detail":"trial run 2"}]}`)
	now = now.Add(time.Hour)
	verdictA := sealedEnv(t, ids["reviewer-a"], ids["maestro"].Public(), "env-v2a",
		protocol.MessageReviewVerdict, "trial-accept",
		[]byte(`{"verdict":"accept","reason":"timing proven","findings":[],"result_ref":"env-result-2","round":2}`), now)
	if _, err := svc.Submit(ctx, verdictA); err != nil {
		t.Fatal(err)
	}
	st.Close() // interruption
	st2, svc2 := open()
	defer st2.Close()
	got, _, _ = st2.GetTask("trial-accept")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("after restart = %+v, want awaiting_review (verdict kept)", got)
	}
	// The recorded verdict itself must survive, not just the state:
	// reviewer-a's round-2 seat carries env-v2a before any redelivery.
	rounds, err := st2.ReviewRounds("trial-accept")
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, rd := range rounds {
		if rd.Round.Round != 2 {
			continue
		}
		for _, seat := range rd.Assignments {
			if seat.Reviewer == "reviewer-a" && seat.Verdict == task.VerdictAccept &&
				seat.VerdictEnvelopeID == "env-v2a" {
				kept = true
			}
		}
	}
	if !kept {
		t.Fatalf("reviewer-a round-2 verdict lost across restart: %+v", rounds)
	}
	// Byte-identical redelivery of the same sealed verdict.
	if _, err := svc2.Submit(ctx, verdictA); err != nil {
		t.Fatal(err)
	}
	got, _, _ = st2.GetTask("trial-accept")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("duplicate verdict closed the task: %+v", got)
	}
	now = now.Add(time.Hour)
	verdictB := sealedEnv(t, ids["reviewer-b"], ids["maestro"].Public(), "env-v2b",
		protocol.MessageReviewVerdict, "trial-accept",
		[]byte(`{"verdict":"accept","reason":"independent ok","findings":[],"result_ref":"env-result-2","round":2}`), now)
	if _, err := svc2.Submit(ctx, verdictB); err != nil {
		t.Fatal(err)
	}
	got, _, _ = st2.GetTask("trial-accept")
	if got.State != store.TaskAccepted || got.AcceptedResultEnvelopeID != "env-result-2" {
		t.Fatalf("final = %+v, want accepted env-result-2", got)
	}
	// Exactly once: redelivering the closing verdict changes nothing.
	if _, err := svc2.Submit(ctx, verdictB); err != nil {
		t.Fatal(err)
	}
	got, _, _ = st2.GetTask("trial-accept")
	if got.State != store.TaskAccepted || got.AcceptedResultEnvelopeID != "env-result-2" {
		t.Fatalf("after duplicate close = %+v", got)
	}

	// Reject-and-close: both reviewers reject a second task.
	assignSensitive(svc2, "trial-reject")
	now = now.Add(time.Hour)
	submit(svc2, "reviewer-a", "env-r1a", protocol.MessageReviewVerdict, "trial-reject",
		`{"verdict":"reject","reason":"wrong approach","findings":["redo"],"result_ref":"env-result-trial-reject","round":1}`)
	submit(svc2, "reviewer-b", "env-r1b", protocol.MessageReviewVerdict, "trial-reject",
		`{"verdict":"reject","reason":"agree, wrong","findings":["redo"],"result_ref":"env-result-trial-reject","round":1}`)
	got, _, _ = st2.GetTask("trial-reject")
	if got.State != store.TaskRejected {
		t.Fatalf("reject task = %+v, want rejected", got)
	}
	// Terminal: a late accept does not reopen a rejected task.
	now = now.Add(time.Hour)
	late := sealedEnv(t, ids["reviewer-a"], ids["maestro"].Public(), "env-late",
		protocol.MessageReviewVerdict, "trial-reject",
		[]byte(`{"verdict":"accept","reason":"changed my mind","findings":[],"result_ref":"env-result-trial-reject","round":1}`), now)
	_, _ = svc2.Submit(ctx, late)
	got, _, _ = st2.GetTask("trial-reject")
	if got.State != store.TaskRejected {
		t.Fatalf("late verdict reopened rejected task: %+v", got)
	}
	if err := st2.VerifyAudit(); err != nil {
		t.Fatalf("audit chain broken across trial: %v", err)
	}
}
