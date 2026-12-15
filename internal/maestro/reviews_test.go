package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

func (f *fixture) addReviewerB(t *testing.T) *protocol.Identity {
	t.Helper()
	id := mustIdentity(t, "reviewer-b", protocol.RoleReviewer)
	if _, err := f.st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmFingerprint("reviewer-b", id.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	f.joinMailbox(t, "reviewer-b")
	return id
}

// driveToResult assigns, accepts, and submits a result; the review
// dispatch that follows is what these tests observe.
func (f *fixture) driveToResult(t *testing.T, id string, sens task.Sensitivity) {
	t.Helper()
	params := assignParams(id, "worker-a", task.SideEffectRepeatable)
	params.Assign.Sensitivity = sens
	created, err := f.svc.AssignTask(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	if created.State == store.TaskAwaitingOwnerApproval {
		if _, _, err := f.svc.DecideOwnerApproval(context.Background(),
			created.OwnerApprovalID, true, "owner approved"); err != nil {
			t.Fatal(err)
		}
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-acc-"+id, protocol.MessageTaskAccept, id,
		[]byte(`{"accepted":true,"plan_revision":1}`))
	f.now = t0.Add(2 * time.Minute)
	f.submitFrom(t, f.worker, "env-result-"+id, protocol.MessageTaskResult, id,
		[]byte(`{"outcome":"done","evidence":"tests green","open_risks":[],"plan_revision":1,"context_handle":"ctx-`+id+`","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
}

func (f *fixture) mailboxBodies(member string) []string {
	f.mailbox.mu.Lock()
	defer f.mailbox.mu.Unlock()
	var bodies []string
	for _, id := range f.mailbox.order {
		if m := f.mailbox.messages[id]; m.Recipient == member && !m.Acked {
			bodies = append(bodies, m.Body)
		}
	}
	return bodies
}

// Sensitive work: two independent review requests, neither naming
// the other reviewer; the first verdict sends nothing to the
// second reviewer; acceptance waits for both, then the owner gets
// a persisted summary alert and the executor is told.
func TestSensitiveReviewIndependenceAndAcceptance(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	reviewerB := f.addReviewerB(t)
	f.driveToResult(t, "task-s", task.SensitivitySensitive)

	if got := f.mailbox.inboxCount("reviewer-a"); got != 1 {
		t.Fatalf("reviewer-a inbox=%d, want 1 review request", got)
	}
	if got := f.mailbox.inboxCount("reviewer-b"); got != 1 {
		t.Fatalf("reviewer-b inbox=%d, want 1 review request", got)
	}
	// Requests are sealed; open each as its reviewer and check the
	// payload carries the result and no trace of the other reviewer.
	for member, id := range map[string]*protocol.Identity{
		"reviewer-a": f.reviewer, "reviewer-b": reviewerB,
	} {
		bodies := f.mailboxBodies(member)
		env, err := protocol.Decode([]byte(bodies[0]))
		if err != nil {
			t.Fatal(err)
		}
		if env.Type != protocol.MessageReviewRequest || env.From != "maestro" {
			t.Fatalf("%s got %s from %s", member, env.Type, env.From)
		}
		payload, err := env.OpenPayload(id)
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
		req, err := task.ParseReviewRequest(payload)
		if err != nil || req.ResultRef != "env-result-task-s" || req.Result.Outcome != "done" {
			t.Fatalf("request = %+v err=%v", req, err)
		}
	}

	f.now = t0.Add(time.Hour)
	f.submitFrom(t, f.reviewer, "env-v1", protocol.MessageReviewVerdict, "task-s",
		[]byte(`{"verdict":"accept","reason":"evidence holds","findings":[],"result_ref":"env-result-task-s","round":1}`))
	if got := f.mailbox.inboxCount("reviewer-b"); got != 1 {
		t.Fatalf("first verdict leaked to reviewer-b: inbox=%d", got)
	}
	got, _, _ := f.st.GetTask("task-s")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("accepted on one of two verdicts: %+v", got)
	}

	f.now = t0.Add(2 * time.Hour)
	f.submitFrom(t, reviewerB, "env-v2", protocol.MessageReviewVerdict, "task-s",
		[]byte(`{"verdict":"accept","reason":"independent check ok","findings":[],"result_ref":"env-result-task-s","round":1}`))
	got, _, _ = f.st.GetTask("task-s")
	if got.State != store.TaskAccepted || got.AcceptedResultEnvelopeID != "env-result-task-s" {
		t.Fatalf("task = %+v, want accepted", got)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "task_accepted" && strings.Contains(alert.Detail, "task-s") &&
			strings.Contains(alert.Detail, "env-result-task-s") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no owner summary alert for accepted task: %+v", alerts)
	}
}

// Normal work needs one reviewer; a repair verdict returns the
// findings to the executor, who resubmits into a fresh round.
func TestNormalReviewRepairLoop(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	f.driveToResult(t, "task-n", task.SensitivityNormal)
	if got := f.mailbox.inboxCount("reviewer-a"); got != 1 {
		t.Fatalf("reviewer inbox=%d, want 1", got)
	}
	workerBefore := f.mailbox.inboxCount("worker-a")
	f.now = t0.Add(time.Hour)
	f.submitFrom(t, f.reviewer, "env-v1", protocol.MessageReviewVerdict, "task-n",
		[]byte(`{"verdict":"repair","reason":"evidence thin","findings":["run the race detector"],"result_ref":"env-result-task-n","round":1}`))
	got, _, _ := f.st.GetTask("task-n")
	if got.State != store.TaskRepair || got.RepairRounds != 1 {
		t.Fatalf("task = %+v, want repair round 1", got)
	}
	if f.mailbox.inboxCount("worker-a") != workerBefore+1 {
		t.Fatal("executor was not told to repair")
	}
	// The repair notice carries the finding, sealed to the executor.
	bodies := f.mailboxBodies("worker-a")
	env, err := protocol.Decode([]byte(bodies[len(bodies)-1]))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := env.OpenPayload(f.worker)
	if err != nil || !strings.Contains(string(payload), "race detector") {
		t.Fatalf("repair notice = %s err=%v", payload, err)
	}
	// Resubmission opens round 2 with the same single reviewer.
	f.now = t0.Add(2 * time.Hour)
	f.submitFrom(t, f.worker, "env-result-2", protocol.MessageTaskResult, "task-n",
		[]byte(`{"outcome":"done, race clean","evidence":"go test -race ok","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-n","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
	got, _, _ = f.st.GetTask("task-n")
	if got.State != store.TaskAwaitingReview || got.ResultEnvelopeID != "env-result-2" {
		t.Fatalf("task after resubmit = %+v", got)
	}
	if got := f.mailbox.inboxCount("reviewer-a"); got != 2 {
		t.Fatalf("reviewer inbox=%d, want round-2 request", got)
	}
	f.now = t0.Add(3 * time.Hour)
	f.submitFrom(t, f.reviewer, "env-v2", protocol.MessageReviewVerdict, "task-n",
		[]byte(`{"verdict":"accept","reason":"now proven","findings":[],"result_ref":"env-result-2","round":2}`))
	got, _, _ = f.st.GetTask("task-n")
	if got.State != store.TaskAccepted || got.AcceptedResultEnvelopeID != "env-result-2" {
		t.Fatalf("task = %+v, want accepted round-2 result", got)
	}
}

// Sensitive work with only one eligible reviewer waits visibly:
// no silent quorum drop, a persisted alert, and manual dispatch
// reports the shortage.
func TestSensitiveReviewInsufficientReviewersAlerts(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t) // only reviewer-a
	f.driveToResult(t, "task-s", task.SensitivitySensitive)
	got, _, _ := f.st.GetTask("task-s")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("task = %+v", got)
	}
	if n := f.mailbox.inboxCount("reviewer-a"); n != 0 {
		t.Fatalf("review request sent despite missing quorum: %d", n)
	}
	alerts, _ := f.st.ListAlerts(true)
	found := false
	for _, alert := range alerts {
		if strings.HasPrefix(alert.Kind, "review_unassigned") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no review_unassigned alert: %+v", alerts)
	}
	if _, err := f.svc.DispatchReview(context.Background(), "task-s", nil, ""); err == nil {
		t.Fatal("dispatch with insufficient reviewers succeeded")
	}
	// Once a second reviewer exists, dispatch opens the round.
	f.addReviewerB(t)
	detail, err := f.svc.DispatchReview(context.Background(), "task-s", nil, "")
	if err != nil || len(detail.Assignments) != 2 {
		t.Fatalf("dispatch = %+v err=%v", detail, err)
	}
}

// Verdicts travel reviewer → maestro only: a verdict addressed to
// another reviewer (independence breach) and a generic maestro
// send that sits outside the review record are both not accepted.
func TestReviewDirectionEnforced(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	reviewerB := f.addReviewerB(t)
	f.driveToResult(t, "task-s", task.SensitivitySensitive)

	peer := sealedEnv(t, f.reviewer, reviewerB.Public(), "env-peer",
		protocol.MessageReviewVerdict, "task-s",
		[]byte(`{"verdict":"accept","reason":"r","findings":[],"result_ref":"env-result-task-s","round":1}`), f.now)
	if _, err := f.svc.Submit(context.Background(), peer); err == nil {
		t.Fatal("verdict to another reviewer was relayed")
	}
	if got := f.mailbox.inboxCount("reviewer-b"); got != 1 {
		t.Fatalf("peer verdict reached reviewer-b: inbox=%d", got)
	}
	if _, _, err := f.svc.SendAsMaestro(context.Background(), "reviewer-a",
		protocol.MessageReviewRequest, "task-s", protocol.ScopePairwise, "",
		[]byte(`{"result_ref":"env-result-task-s","criteria":"c","sensitivity":"sensitive","round":1,"result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`)); err == nil {
		t.Fatal("generic send went around the review record")
	}
	// Self-review verdict from the executor is not accepted on record.
	res := f.submitFrom(t, f.worker, "env-self", protocol.MessageReviewVerdict, "task-s",
		[]byte(`{"verdict":"accept","reason":"mine is great","findings":[],"result_ref":"env-result-task-s","round":1}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Decline != "self_review" {
		t.Fatalf("self verdict outcome = %+v", res.TaskOutcome)
	}
}

// Owner exception close at the service surface: a sensitive result
// with one eligible reviewer for a quorum of two waits with a
// review_unassigned alert; the owner's recorded exception accepts
// it, clears that alert, raises the exception alert, and notifies
// the executor.
func TestOwnerExceptionCloseServiceNotifiesAndAlerts(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t) // only reviewer-a
	f.driveToResult(t, "task-s", task.SensitivitySensitive)
	workerBefore := f.mailbox.inboxCount("worker-a")
	f.now = t0.Add(time.Hour)
	updated, err := f.svc.OwnerExceptionClose(context.Background(), "task-s",
		task.VerdictAccept, "only one reviewer exists; owner accepts the evidence")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != store.TaskAccepted ||
		updated.AcceptedResultEnvelopeID != "env-result-task-s" {
		t.Fatalf("updated = %+v", updated)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != workerBefore+1 {
		t.Fatalf("executor inbox=%d, want one owner-exception notice", got)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	var exceptionAlert, staleAlert bool
	for _, alert := range alerts {
		if alert.Kind == "review_owner_exception_closed:task-s" &&
			strings.Contains(alert.Detail, "task-s") &&
			strings.Contains(alert.Detail, "1 structurally eligible") &&
			strings.Contains(alert.Detail, "outcome: done") {
			exceptionAlert = true
		}
		if strings.HasPrefix(alert.Kind, "review_unassigned") {
			staleAlert = true
		}
	}
	if !exceptionAlert || staleAlert {
		t.Fatalf("alerts = %+v (exception=%v stale_unassigned=%v)",
			alerts, exceptionAlert, staleAlert)
	}
}
