package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Sensitive work waits at the owner gate: no assign envelope
// before recorded owner approval, alert persisted; approval sends
// it; rejection cancels. Normal work proceeds unattended.
func TestSensitiveAssignWaitsForOwnerApproval(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	params := assignParams("task-pay", "worker-a", task.SideEffectNeverAutoRetry)
	params.Assign.SensitiveActions = []task.SensitiveAction{task.SensitiveMoney}
	params.Assign.ClassificationReason = "money leaves the account"
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if created.State != store.TaskAwaitingOwnerApproval ||
		created.Sensitivity != task.SensitivitySensitive || created.OwnerApprovalID == "" {
		t.Fatalf("created = %+v, want gated sensitive", created)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 0 {
		t.Fatalf("assign envelope sent before owner approval: inbox=%d", got)
	}
	alerts, _ := f.st.ListAlerts(true)
	found := false
	for _, alert := range alerts {
		if strings.HasPrefix(alert.Kind, "owner_approval_needed:") &&
			strings.Contains(alert.Detail, created.OwnerApprovalID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no owner gate alert: %+v", alerts)
	}
	// Maestro cannot approve its own gate (store actor check via
	// a second decision after approval also refuses).
	if _, _, err := f.svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, true, "owner approved payment"); err != nil {
		t.Fatal(err)
	}
	// Assign envelope plus the explicit owner-approved resume notice.
	if got := f.mailbox.inboxCount("worker-a"); got != 2 {
		t.Fatalf("assign+resume after approval: inbox=%d, want 2", got)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, true, "again"); err == nil {
		t.Fatal("approval decided twice")
	}

	// Rejection cancels and notifies.
	params = assignParams("task-send", "worker-a", task.SideEffectRepeatable)
	params.Assign.Sensitivity = task.SensitivitySensitive
	params.Assign.ClassificationReason = "external send"
	created, err = f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	before := f.mailbox.inboxCount("worker-a")
	if _, taskAfter, err := f.svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, false, "owner said no"); err != nil ||
		taskAfter.State != store.TaskCancelled {
		t.Fatalf("reject = %+v err=%v", taskAfter, err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != before+1 {
		t.Fatalf("rejection notice inbox=%d, want %d", got, before+1)
	}

	// Normal proceeds unattended.
	created, err = f.svc.AssignTask(ctx, assignParams("task-normal", "worker-a", task.SideEffectRepeatable))
	if err != nil || created.State != store.TaskAssigned {
		t.Fatalf("normal = %+v err=%v", created, err)
	}
}

// Relayed override pauses/narrows only, is recorded before
// sending, and generic send cannot bypass the record. Direct
// intervention alerts immediately and cannot be resumed by
// maestro/relayed claim.
func TestRelayedAndDirectOverrideAuthority(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-acc", protocol.MessageTaskAccept, "task-1",
		[]byte(`{"accepted":true,"plan_revision":1}`))

	// Generic send bypass refused.
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageOwnerOverride,
		"task-1", protocol.ScopePairwise, "",
		[]byte(`{"action":"pause","detail":"stop"}`)); err == nil {
		t.Fatal("generic send bypassed override record")
	}
	// Relayed approve is not representable.
	if _, _, err := f.svc.RelayOwnerOverride(ctx, "task-1", "", "approve", "go", ""); err == nil {
		t.Fatal("relayed approve accepted")
	}
	updated, event, err := f.svc.RelayOwnerOverride(ctx, "task-1", "", "narrow",
		"owner narrowed it", "only the summary")
	if err != nil || updated.State != store.TaskPausedOwner ||
		updated.PauseSource != store.PauseSourceRelayed || event.EnvelopeID == "" {
		t.Fatalf("relayed narrow = %+v event=%+v err=%v", updated, event, err)
	}
	// Progress while paused refused on record.
	res := f.submitFrom(t, f.worker, "env-prog", protocol.MessageTaskProgress, "task-1",
		[]byte(`{"state":"running","done":"x","next":"y","plan_revision":1}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Refusal != "owner_paused" {
		t.Fatalf("progress while paused = %+v", res.TaskOutcome)
	}
	// Maestro resumes relayed pause: narrowed plan, re-accept.
	updated, err = f.svc.ResumeOwnerPause(ctx, "task-1", "maestro", "owner confirmed narrowed scope")
	if err != nil || updated.State != store.TaskAssigned || updated.PlanRevision != 2 {
		t.Fatalf("resume narrowed = %+v err=%v", updated, err)
	}
	res = f.submitFrom(t, f.worker, "env-acc-old", protocol.MessageTaskAccept, "task-1",
		[]byte(`{"accepted":true,"plan_revision":1}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Refusal != "stale_plan" {
		t.Fatalf("stale accept = %+v", res.TaskOutcome)
	}
	f.submitFrom(t, f.worker, "env-acc2", protocol.MessageTaskAccept, "task-1",
		[]byte(`{"accepted":true,"plan_revision":2}`))

	// Direct intervention: member reports owner pause.
	res = f.submitFrom(t, f.worker, "env-direct", protocol.MessageEscalate, "task-1",
		[]byte(`{"kind":"owner-override-direct","task_id":"task-1","action":"pause","detail":"owner told me to stop"}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Task.State != store.TaskPausedOwner ||
		res.TaskOutcome.Task.PauseSource != store.PauseSourceDirect {
		t.Fatalf("direct pause = %+v", res.TaskOutcome)
	}
	alerts, _ := f.st.ListAlerts(true)
	found := false
	for _, alert := range alerts {
		if strings.HasPrefix(alert.Kind, "owner_override_direct:") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no immediate direct-intervention alert: %+v", alerts)
	}
	if _, err := f.svc.ResumeOwnerPause(ctx, "task-1", "maestro", "resume anyway"); err == nil {
		t.Fatal("maestro resumed direct pause")
	}
	if _, _, err := f.svc.RelayOwnerOverride(ctx, "task-1", "", "pause", "relayed too", ""); err != nil {
		t.Fatal(err)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.PauseSource != store.PauseSourceDirect {
		t.Fatalf("relayed pause downgraded direct: %+v", got)
	}
	if _, err := f.svc.ResumeOwnerPause(ctx, "task-1", "maestro", "resume anyway"); err == nil {
		t.Fatal("maestro resumed direct pause after relayed claim")
	}
	// Direct resume releases.
	res = f.submitFrom(t, f.worker, "env-direct2", protocol.MessageEscalate, "task-1",
		[]byte(`{"kind":"owner-override-direct","task_id":"task-1","action":"resume","detail":"owner said continue"}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Task.State != store.TaskRunning {
		t.Fatalf("direct resume = %+v", res.TaskOutcome)
	}
	if err := f.st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// A member approval request at the sensitive-action point
// reopens the gate; a sensitivity raise parks execution. Only
// owner approval/lowering releases.
func TestMemberApprovalRequestAndRaiseGate(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-acc", protocol.MessageTaskAccept, "task-1",
		[]byte(`{"accepted":true,"plan_revision":1}`))
	f.now = t0.Add(time.Hour)
	res := f.submitFrom(t, f.worker, "env-req", protocol.MessageEscalate, "task-1",
		[]byte(`{"kind":"owner-approval","task_id":"task-1","detail":"about to send externally","sensitive_actions":["external_send_publish"]}`))
	if res.TaskOutcome == nil || res.TaskOutcome.Task.State != store.TaskAwaitingOwnerApproval ||
		res.TaskOutcome.ApprovalID == "" {
		t.Fatalf("approval request = %+v", res.TaskOutcome)
	}
	if _, err := f.svc.ResumeOwnerPause(ctx, "task-1", "owner", "resume"); err == nil {
		t.Fatal("resume bypassed pending gate")
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, res.TaskOutcome.ApprovalID, true, "owner approved send"); err != nil {
		t.Fatal(err)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.State != store.TaskRunning {
		t.Fatalf("after approval = %+v, want running", got)
	}
	// Listed action cannot be lowered away, even by owner.
	if _, err := f.svc.LowerSensitivity(ctx, "task-1", task.SensitivityNormal, "owner lowers"); err == nil {
		t.Fatal("listed sensitive action lowered away")
	}
}

// Regression (PR #13 review): raise while assigned, then owner
// approval — the member must actually receive the resumed assign.
// The re-sent assign carries the new sensitive/approved content, so
// its idempotency key must distinguish it from the original assign;
// an identical retry still dedups.
func TestRaiseWhileAssignedThenApprovalResendsAssign(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("initial assign inbox=%d, want 1", got)
	}
	raised, err := f.svc.RaiseSensitivity(ctx, "task-1", "reviewer-a", "touches payments")
	if err != nil || raised.State != store.TaskAwaitingOwnerApproval ||
		raised.PausedFrom != store.TaskAssigned || raised.OwnerApprovalID == "" {
		t.Fatalf("raised = %+v err=%v", raised, err)
	}
	before := f.mailbox.inboxCount("worker-a") // assign + stop notice
	if _, _, err := f.svc.DecideOwnerApproval(ctx, raised.OwnerApprovalID, true, "owner approved"); err != nil {
		t.Fatal(err)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.State != store.TaskAssigned || got.OwnerApprovalState != task.OwnerApprovalApproved {
		t.Fatalf("after approval = %+v, want assigned approved", got)
	}
	// A new assign envelope (sensitive, approved) plus a resume
	// notice reach the member; the original assign does not swallow
	// them by idempotency.
	assigns := 0
	resumes := 0
	for _, body := range f.mailboxBodies("worker-a") {
		env, err := protocol.Decode([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		payload, err := env.OpenPayload(f.worker)
		if err != nil {
			t.Fatal(err)
		}
		switch env.Type {
		case protocol.MessageTaskAssign:
			assigns++
			assign, err := task.ParseAssign(payload)
			if err != nil {
				t.Fatal(err)
			}
			if assigns == 2 && (assign.Sensitivity != task.SensitivitySensitive ||
				assign.OwnerApproval != task.OwnerApprovalApproved) {
				t.Fatalf("resumed assign = %+v, want sensitive approved", assign)
			}
		case protocol.MessageEscalate:
			if strings.Contains(string(payload), "owner_approved_resume") {
				resumes++
			}
		}
	}
	if assigns != 2 || resumes != 1 {
		t.Fatalf("assigns=%d resumes=%d inbox before=%d now=%d, want 2 assigns and 1 resume",
			assigns, resumes, before, f.mailbox.inboxCount("worker-a"))
	}
	// Identical re-send of the same approved assign dedups: no
	// third copy queues.
	if err := f.svc.sendAssign(ctx, got); err != nil {
		t.Fatal(err)
	}
	assigns = 0
	for _, body := range f.mailboxBodies("worker-a") {
		env, err := protocol.Decode([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if env.Type == protocol.MessageTaskAssign {
			assigns++
		}
	}
	if assigns != 2 {
		t.Fatalf("identical assign retry queued a copy: assigns=%d", assigns)
	}
}
