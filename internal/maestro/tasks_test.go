package maestro

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

func assignParams(id, member string, class task.SideEffectClass) AssignTaskParams {
	return AssignTaskParams{
		TaskID: id, Member: member,
		Assign: task.Assign{
			Title: "Task " + id, Goal: "do it", ScopeOfWork: "bounded",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "routine", SideEffectClass: class,
			Deliverable: "result with evidence",
		},
	}
}

func (f *fixture) submitFrom(t *testing.T, from *protocol.Identity, id string,
	typ protocol.MessageType, taskID string, payload []byte) SubmitResult {
	t.Helper()
	env := sealedEnv(t, from, f.maestro.Public(), id, typ, taskID, payload, f.now)
	result, err := f.svc.Submit(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAssignAcceptProgressResultLifecycle(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	created, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable))
	if err != nil || created.State != store.TaskAssigned {
		t.Fatalf("created = %+v err=%v", created, err)
	}
	// The assign envelope was relayed to the worker's mailbox, sealed.
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox = %d, want 1 assign", got)
	}
	// Retry with the same ID+params is a duplicate, not a second task/envelope.
	again, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable))
	if err != nil || again.ID != "task-1" {
		t.Fatalf("retry = %+v err=%v", again, err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after retry = %d, want 1", got)
	}
	// Same ID, different work: conflict.
	changed := assignParams("task-1", "worker-a", task.SideEffectRepeatable)
	changed.Assign.Goal = "different"
	if _, err := f.svc.AssignTask(ctx, changed); err == nil {
		t.Fatal("task ID reuse with different goal accepted")
	}

	f.now = t0.Add(time.Minute)
	acceptEnv := sealedEnv(t, f.worker, f.maestro.Public(), "env-accept-1",
		protocol.MessageTaskAccept, "task-1", []byte(`{"accepted":true,"plan_revision":1}`), f.now)
	result, err := f.svc.Submit(ctx, acceptEnv)
	if err != nil {
		t.Fatal(err)
	}
	if result.TaskOutcome == nil || !result.TaskOutcome.Accepted {
		t.Fatalf("accept outcome = %+v", result.TaskOutcome)
	}
	got, _, err := f.st.GetTask("task-1")
	if err != nil || got.State != store.TaskRunning {
		t.Fatalf("task = %+v err=%v", got, err)
	}
	// Maestro confirmed the accept back to the member (note to the maestro notice).
	if got := f.mailbox.inboxCount("worker-a"); got != 2 {
		t.Fatalf("worker inbox = %d, want assign + accept confirmation", got)
	}
	// Duplicate redelivery of the accept (same wire form): no
	// double transition.
	dup, err := f.svc.Submit(ctx, acceptEnv)
	if err != nil || !dup.Duplicate {
		t.Fatalf("duplicate accept = %+v err=%v", dup, err)
	}

	f.now = t0.Add(10 * time.Minute)
	f.submitFrom(t, f.worker, "env-progress-1", protocol.MessageTaskProgress,
		"task-1", []byte(`{"state":"running","done":"half","next":"rest","plan_revision":1}`))
	f.now = t0.Add(20 * time.Minute)
	result = f.submitFrom(t, f.worker, "env-result-1", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done","evidence":"tests green","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
	if result.TaskOutcome == nil || result.TaskOutcome.Disposition != store.ResultPendingReview {
		t.Fatalf("result outcome = %+v", result.TaskOutcome)
	}
	got, _, _ = f.st.GetTask("task-1")
	if got.State != store.TaskAwaitingReview || got.ResultEnvelopeID != "env-result-1" {
		t.Fatalf("task = %+v", got)
	}
	// Late second result: logged, alert raised, pending result kept.
	f.now = t0.Add(21 * time.Minute)
	result = f.submitFrom(t, f.worker, "env-result-2", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"better","evidence":"more","open_risks":[],"plan_revision":1}`))
	if result.TaskOutcome == nil || result.TaskOutcome.Disposition != store.ResultLate {
		t.Fatalf("late outcome = %+v", result.TaskOutcome)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	foundLate := false
	for _, alert := range alerts {
		if alert.Kind == "task_result_late" {
			foundLate = true
		}
	}
	if !foundLate {
		t.Fatalf("late result alert missing: %+v", alerts)
	}
	// Review acceptance (Task 8): the result auto-opened a round
	// with reviewer-a; their accept verdict wins it. Direct
	// acceptance without a round is not accepted.
	if _, err := f.svc.RecordAcceptedResult("task-1", "env-result-1", "maestro"); err == nil {
		t.Fatal("direct acceptance went around the review quorum")
	}
	f.now = t0.Add(22 * time.Minute)
	f.submitFrom(t, f.reviewer, "env-verdict-1", protocol.MessageReviewVerdict, "task-1",
		[]byte(`{"verdict":"accept","reason":"evidence holds","findings":[],"result_ref":"env-result-1","round":1}`))
	accepted, found, err := f.st.GetTask("task-1")
	if err != nil || !found || accepted.State != store.TaskAccepted {
		t.Fatalf("accepted = %+v err=%v", accepted, err)
	}
}

func TestAvailableQueueDispatchesToAvailableMember(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	params := assignParams("task-avail", "", task.SideEffectRepeatable)
	params.Candidates = []string{"worker-a", "reviewer-a"}
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	// Both candidates were registered at t0 and seen then: the first
	// available candidate is dispatched immediately.
	if created.State != store.TaskAssigned || created.Assignee == "" {
		t.Fatalf("created = %+v, want dispatched", created)
	}
	first := created.Assignee

	// A second available task waits while the only recently-seen
	// candidate is busy... make both candidates unavailable: first
	// accepts (running), the other goes stale.
	identity := f.worker
	if first == "reviewer-a" {
		identity = f.reviewer
	}
	f.submitFrom(t, identity, "env-acc-avail", protocol.MessageTaskAccept,
		"task-avail", []byte(`{"accepted":true,"plan_revision":1}`))
	f.now = t0.Add(time.Hour)
	params2 := assignParams("task-avail-2", "", task.SideEffectRepeatable)
	params2.Candidates = []string{"worker-a", "reviewer-a"}
	created2, err := f.svc.AssignTask(ctx, params2)
	if err != nil {
		t.Fatal(err)
	}
	if created2.State != store.TaskAvailable {
		t.Fatalf("created2 = %+v, want waiting in available queue", created2)
	}
	// The busy member finishes; the result envelope itself is
	// authenticated activity, so the member is present again and
	// dispatch on result frees + assigns immediately (presence,
	// 2026-12-13) — no separate heartbeat needed.
	f.submitFrom(t, identity, "env-res-avail", protocol.MessageTaskResult,
		"task-avail", []byte(`{"outcome":"done","evidence":"x","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-avail","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
	dispatched, err := f.svc.DispatchAvailable(ctx)
	if err != nil || dispatched != 0 {
		t.Fatalf("dispatched = %d err=%v, want 0 (already dispatched on result)", dispatched, err)
	}
	got, _, _ := f.st.GetTask("task-avail-2")
	if got.State != store.TaskAssigned || got.Assignee != first {
		t.Fatalf("task-avail-2 = %+v", got)
	}
}

func TestStuckEscalatesBeforeReassignAndNeverAutoRetryBlocks(t *testing.T) {
	f := newFixture(t, Config{
		TaskAcceptTimeout: 15 * time.Minute, TaskProgressTimeout: 30 * time.Minute,
		TaskHeartbeatTimeout: 10 * time.Minute,
	})
	f.registerDirect(t)
	ctx := context.Background()

	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-a1", protocol.MessageTaskAccept, "task-1", []byte(`{"accepted":true,"plan_revision":1}`))
	// Reassign while running is not accepted: note to the maestro first.
	if _, err := f.svc.ReassignTask(ctx, "task-1", "reviewer-a", "impatient"); err == nil {
		t.Fatal("reassign of running task accepted without stuck note to the maestro")
	}
	// Member vanishes: heartbeat + progress both stale.
	f.now = t0.Add(51 * time.Minute)
	stuck, err := f.svc.CheckStuck(ctx)
	if err != nil || len(stuck) != 1 || stuck[0].State != store.TaskStuck {
		t.Fatalf("stuck = %+v err=%v", stuck, err)
	}
	alerts, _ := f.st.ListAlerts(true)
	found := false
	for _, alert := range alerts {
		if alert.Kind == "task_stuck" && strings.Contains(alert.Detail, "task-1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("task_stuck alert missing: %+v", alerts)
	}
	// CheckStuck again: no double note to the maestro.
	stuck, err = f.svc.CheckStuck(ctx)
	if err != nil || len(stuck) != 0 {
		t.Fatalf("second CheckStuck = %+v err=%v", stuck, err)
	}
	// Now the maestro may reassign; old assignee is notified to stop.
	reassigned, err := f.svc.ReassignTask(ctx, "task-1", "reviewer-a", "worker vanished, noted to the maestro")
	if err != nil || reassigned.Assignee != "reviewer-a" {
		t.Fatalf("reassigned = %+v err=%v", reassigned, err)
	}
	// Late result from the old assignee: logged, not substituted.
	result := f.submitFrom(t, f.worker, "env-late-1", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done anyway","evidence":"x","open_risks":[],"plan_revision":1}`))
	if result.TaskOutcome == nil || result.TaskOutcome.Disposition != store.ResultLate {
		t.Fatalf("late = %+v", result.TaskOutcome)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.Assignee != "reviewer-a" || got.State != store.TaskAssigned {
		t.Fatalf("task after late = %+v", got)
	}

	// never-auto-retry: disappearance blocks reassignment until the
	// outcome is resolved.
	f.now = t0.Add(2 * time.Hour)
	if _, err := f.svc.AssignTask(ctx, assignParams("task-pay", "worker-a", task.SideEffectNeverAutoRetry)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-a2", protocol.MessageTaskAccept, "task-pay", []byte(`{"accepted":true,"plan_revision":1}`))
	f.now = t0.Add(3 * time.Hour)
	stuck, err = f.svc.CheckStuck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// task-1 (reassigned, never accepted) also notes to the maestro by accept
	// timeout; task-pay must be outcome_unknown.
	foundUnknown := false
	for _, escalated := range stuck {
		if escalated.ID == "task-pay" && escalated.State == store.TaskOutcomeUnknown {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("never-auto stuck missing outcome_unknown: %+v", stuck)
	}
	if _, err := f.svc.ReassignTask(ctx, "task-pay", "reviewer-a", "retry it"); !errors.Is(err, store.ErrOutcomeUnknown) {
		t.Fatalf("reassign blocked err = %v", err)
	}
	resolved, err := f.svc.ResolveOutcome("task-pay", store.OutcomeDidNotHappen, "maestro",
		"provider confirms no charge")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.State != store.TaskAwaitingOwnerApproval {
		t.Fatalf("resolved = %+v, want owner gate before retry", resolved)
	}
	if _, err := f.svc.ReassignTask(ctx, "task-pay", "reviewer-a", "safe after resolution"); err == nil {
		t.Fatal("reassigned before owner retry approval")
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, resolved.OwnerApprovalID, true, "retry approved"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ReassignTask(ctx, "task-pay", "reviewer-a", "safe after resolution"); err != nil {
		t.Fatal(err)
	}
}

func TestTaskPayloadAndDirectionGuards(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	// Malformed result payload: answered with a clear note, not queued, task untouched.
	env := sealedEnv(t, f.worker, f.maestro.Public(), "env-bad-result",
		protocol.MessageTaskResult, "task-1", []byte(`{"outcome":"done"}`), f.now)
	if _, err := f.svc.Submit(ctx, env); !errors.Is(err, task.ErrInvalidPayload) {
		t.Fatalf("malformed result err = %v", err)
	}
	// A member cannot assign work (only the maestro assigns).
	env = sealedEnv(t, f.worker, f.reviewer.Public(), "env-assign-peer",
		protocol.MessageTaskAssign, "task-2",
		[]byte(`{"title":"x","goal":"y","scope_of_work":"z","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`), f.now)
	if _, err := f.svc.Submit(ctx, env); !errors.Is(err, task.ErrInvalidPayload) {
		t.Fatalf("peer assign err = %v", err)
	}
	// Lifecycle mail to a peer sits outside the maestro record: not accepted.
	env = sealedEnv(t, f.worker, f.reviewer.Public(), "env-result-peer",
		protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"done","evidence":"x","open_risks":[],"plan_revision":1}`), f.now)
	if _, err := f.svc.Submit(ctx, env); !errors.Is(err, task.ErrInvalidPayload) {
		t.Fatalf("peer result err = %v", err)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.State != store.TaskAssigned {
		t.Fatalf("task moved by refused mail: %+v", got)
	}
	// Generic maestro send of an assign is not accepted: assignment
	// goes through the lifecycle record, never around it.
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageTaskAssign,
		"task-9", protocol.ScopePairwise, "", []byte(`{"title":"x"}`)); err == nil {
		t.Fatal("generic send went around the task record")
	}
}
