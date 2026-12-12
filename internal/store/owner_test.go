package store

import (
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/task"
)

func createOwnerTask(t *testing.T, st *Store, id string, sens task.Sensitivity, actions []task.SensitiveAction) Task {
	t.Helper()
	created, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: sens, ClassificationReason: "classified by maestro",
		SensitiveActions: actions, SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Task ` + id + `"}`), Actor: "maestro",
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

// Sensitive work waits for recorded owner approval before execution,
// even while the owner sleeps; a listed action forces sensitive
// whatever the maestro declared; normal work proceeds unattended.
func TestSensitiveTaskWaitsForOwnerApproval(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)

	normal := createOwnerTask(t, st, "task-n", task.SensitivityNormal, nil)
	if normal.State != TaskAssigned || normal.OwnerApprovalState != task.OwnerApprovalNotRequired {
		t.Fatalf("normal = %+v, want assigned unattended", normal)
	}

	// Declared normal but carries money: sensitive by itself, gated.
	gated := createOwnerTask(t, st, "task-pay", task.SensitivityNormal,
		[]task.SensitiveAction{task.SensitiveMoney})
	if gated.Sensitivity != task.SensitivitySensitive ||
		gated.State != TaskAwaitingOwnerApproval ||
		gated.OwnerApprovalState != task.OwnerApprovalPending ||
		gated.PausedFrom != TaskAssigned || gated.OwnerApprovalID == "" {
		t.Fatalf("gated = %+v", gated)
	}
	// No execution transition while the gate is pending.
	out, err := st.RecordAccept("task-pay", "worker-a", true, "", "env-a-pay", t0.Add(time.Minute))
	if err != nil || out.Accepted || out.Refusal != "owner_approval_pending" {
		t.Fatalf("accept at gate = %+v err=%v", out, err)
	}
	// The maestro cannot approve its own gate.
	if _, _, err := st.DecideOwnerApproval(gated.OwnerApprovalID, true, "maestro", "looks fine", t0); err == nil {
		t.Fatal("maestro approved a sensitive gate")
	}
	// Owner approval is recorded and releases the task to assigned.
	req, released, err := st.DecideOwnerApproval(gated.OwnerApprovalID, true, "owner", "approved in chat", t0.Add(2*time.Minute))
	if err != nil || req.State != ApprovalApproved || req.DecidedBy != "owner" ||
		released.State != TaskAssigned || released.OwnerApprovalState != task.OwnerApprovalApproved {
		t.Fatalf("approve = %+v %+v err=%v", req, released, err)
	}
	out, err = st.RecordAccept("task-pay", "worker-a", true, "", "env-a-pay2", t0.Add(3*time.Minute))
	if err != nil || !out.Accepted {
		t.Fatalf("accept after approval = %+v err=%v", out, err)
	}
	// Deciding twice is refused: the record stands.
	if _, _, err := st.DecideOwnerApproval(gated.OwnerApprovalID, false, "owner", "changed mind", t0); err == nil {
		t.Fatal("approval decided twice")
	}

	// Owner rejection is recorded and cancels before execution.
	rejected := createOwnerTask(t, st, "task-del", task.SensitivitySensitive,
		[]task.SensitiveAction{task.SensitiveIrreversible})
	req, cancelled, err := st.DecideOwnerApproval(rejected.OwnerApprovalID, false, "owner", "do not delete", t0)
	if err != nil || req.State != ApprovalRejected || cancelled.State != TaskCancelled ||
		cancelled.OwnerApprovalState != task.OwnerApprovalRejected {
		t.Fatalf("reject = %+v %+v err=%v", req, cancelled, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Any member may raise sensitivity (pausing execution at the gate);
// only the owner may lower it, and never below a listed action.
func TestRaisePausesAndOnlyOwnerLowers(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createOwnerTask(t, st, "task-1", task.SensitivityNormal, nil)
	if out, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil || !out.Accepted {
		t.Fatalf("accept = %+v err=%v", out, err)
	}
	raised, err := st.RaiseSensitivity("task-1", "reviewer-a", "touches payments", t0.Add(time.Hour))
	if err != nil || raised.State != TaskAwaitingOwnerApproval || raised.PausedFrom != TaskRunning ||
		raised.OwnerApprovalState != task.OwnerApprovalPending {
		t.Fatalf("raised = %+v err=%v", raised, err)
	}
	// Stale-plan continuation while gated is refused and recorded.
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-p1",
		TaskEvent{Kind: "progress", PlanRevision: raised.PlanRevision}, t0.Add(time.Hour))
	if err != nil || out.Recorded || out.Refusal != "owner_approval_pending" {
		t.Fatalf("progress at gate = %+v err=%v", out, err)
	}
	res, err := st.RecordResult("task-1", "worker-a", "env-r1", t0.Add(time.Hour))
	if err != nil || res.Disposition != ResultRejected {
		t.Fatalf("result at gate = %+v err=%v", res, err)
	}
	// Maestro/member cannot lower; owner can, releasing the gate.
	if _, err := st.LowerSensitivity("task-1", task.SensitivityNormal, "maestro", "not sensitive", t0); err == nil {
		t.Fatal("maestro lowered sensitivity")
	}
	if _, err := st.LowerSensitivity("task-1", task.SensitivityNormal, "reviewer-a", "not sensitive", t0); err == nil {
		t.Fatal("member lowered sensitivity")
	}
	lowered, err := st.LowerSensitivity("task-1", task.SensitivityLarge, "owner", "big, not sensitive", t0.Add(2*time.Hour))
	if err != nil || lowered.Sensitivity != task.SensitivityLarge || lowered.State != TaskRunning ||
		lowered.OwnerApprovalState != task.OwnerApprovalNotRequired {
		t.Fatalf("lowered = %+v err=%v", lowered, err)
	}
	out, err = st.recordTaskEvent("task-1", "worker-a", "env-p2",
		TaskEvent{Kind: "progress", PlanRevision: lowered.PlanRevision}, t0.Add(2*time.Hour))
	if err != nil || !out.Recorded {
		t.Fatalf("progress after lower = %+v err=%v", out, err)
	}

	// A listed action cannot be lowered away even by the owner.
	gated := createOwnerTask(t, st, "task-pay", task.SensitivitySensitive,
		[]task.SensitiveAction{task.SensitiveMoney})
	if _, err := st.LowerSensitivity("task-pay", task.SensitivityNormal, "owner", "just pay it", t0); err == nil {
		t.Fatal("owner lowered a listed money action below sensitive")
	}
	_ = gated
}

// Relayed override pauses/narrows only; it cannot approve a gate or
// resume what a direct intervention stopped. Narrowing resumes on a
// new plan revision requiring re-accept; old-revision replies are
// stale and refused.
func TestRelayedOverridePauseNarrowAndStalePlan(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	created := createOwnerTask(t, st, "task-1", task.SensitivityNormal, nil)
	if out, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil || !out.Accepted {
		t.Fatalf("accept = %+v err=%v", out, err)
	}
	paused, _, err := st.ApplyRelayedOverride("task-1", "worker-a", string(task.OverrideNarrow),
		"owner narrowed it", "read only, no writes", "ov-1", "env-ov-1", t0.Add(time.Hour))
	if err != nil || paused.State != TaskPausedOwner || paused.PauseSource != PauseSourceRelayed ||
		paused.PausedFrom != TaskRunning || paused.NarrowedScope != "read only, no writes" {
		t.Fatalf("paused = %+v err=%v", paused, err)
	}
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-p1",
		TaskEvent{Kind: "progress", PlanRevision: created.PlanRevision}, t0.Add(time.Hour))
	if err != nil || out.Recorded || out.Refusal != "owner_paused" {
		t.Fatalf("progress while paused = %+v err=%v", out, err)
	}
	// Maestro may resume a relayed pause; narrowing moves the plan
	// revision and requires re-accept before work continues.
	resumed, err := st.ResumeOwnerPause("task-1", "maestro", "owner confirmed narrowed scope", t0.Add(2*time.Hour))
	if err != nil || resumed.State != TaskAssigned || resumed.PlanRevision != created.PlanRevision+1 ||
		resumed.Attempt != created.Attempt+1 {
		t.Fatalf("resumed = %+v err=%v", resumed, err)
	}
	out, err = st.recordTaskEvent("task-1", "worker-a", "env-a-old",
		TaskEvent{Kind: "accept", Accepted: true, PlanRevision: created.PlanRevision}, t0.Add(2*time.Hour))
	if err != nil || out.Accepted || out.Refusal != "stale_plan" {
		t.Fatalf("stale accept = %+v err=%v", out, err)
	}
	out, err = st.recordTaskEvent("task-1", "worker-a", "env-a-new",
		TaskEvent{Kind: "accept", Accepted: true, PlanRevision: resumed.PlanRevision}, t0.Add(2*time.Hour))
	if err != nil || !out.Accepted {
		t.Fatalf("new-plan accept = %+v err=%v", out, err)
	}
	out, err = st.recordTaskEvent("task-1", "worker-a", "env-p-old",
		TaskEvent{Kind: "progress", PlanRevision: created.PlanRevision}, t0.Add(3*time.Hour))
	if err != nil || out.Recorded || out.Refusal != "stale_plan" {
		t.Fatalf("stale progress = %+v err=%v", out, err)
	}
}

// Direct intervention is highest authority: recorded, pauses the
// conflicting task, and neither maestro resume nor a relayed claim
// can resume it — only the owner (direct report or owner decision).
func TestDirectOverrideCannotBeResumedByRelayedOrMaestro(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createOwnerTask(t, st, "task-1", task.SensitivityNormal, nil)
	if out, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil || !out.Accepted {
		t.Fatalf("accept = %+v err=%v", out, err)
	}
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-direct-1", TaskEvent{
		Kind: "owner_direct", OwnerAction: task.DirectPause,
		Detail: "owner told me to stop in my chat",
	}, t0.Add(time.Hour))
	if err != nil || out.Refusal != "" || out.Task.State != TaskPausedOwner ||
		out.Task.PauseSource != PauseSourceDirect {
		t.Fatalf("direct pause = %+v err=%v", out, err)
	}
	if _, err := st.ResumeOwnerPause("task-1", "maestro", "looks fine now", t0.Add(2*time.Hour)); err == nil {
		t.Fatal("maestro resumed a direct-owner pause")
	}
	// A relayed pause on top does not downgrade the direct stop.
	paused, _, err := st.ApplyRelayedOverride("task-1", "worker-a", string(task.OverridePause),
		"owner also said stop via maestro", "", "ov-2", "env-ov-2", t0.Add(2*time.Hour))
	if err != nil || paused.PauseSource != PauseSourceDirect {
		t.Fatalf("relayed over direct = %+v err=%v", paused, err)
	}
	if _, err := st.ResumeOwnerPause("task-1", "maestro", "relayed resume", t0.Add(3*time.Hour)); err == nil {
		t.Fatal("relayed claim resumed a direct-owner pause")
	}
	// Direct resume report releases it.
	out, err = st.recordTaskEvent("task-1", "worker-a", "env-direct-2", TaskEvent{
		Kind: "owner_direct", OwnerAction: task.DirectResume,
		Detail: "owner told me to continue in my chat",
	}, t0.Add(3*time.Hour))
	if err != nil || out.Refusal != "" || out.Task.State != TaskRunning {
		t.Fatalf("direct resume = %+v err=%v", out, err)
	}
	events, err := st.OverrideEvents("task-1")
	if err != nil || len(events) != 3 {
		t.Fatalf("override events = %+v err=%v", events, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// A member approval request at the action point reopens the gate
// even on an approved sensitive task; a relayed override cannot
// approve it, the owner decision can.
func TestMemberApprovalRequestReopensGate(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	gated := createOwnerTask(t, st, "task-1", task.SensitivitySensitive,
		[]task.SensitiveAction{task.SensitiveExternalSend})
	if _, _, err := st.DecideOwnerApproval(gated.OwnerApprovalID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if out, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil || !out.Accepted {
		t.Fatalf("accept = %+v err=%v", out, err)
	}
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-req-1", TaskEvent{
		Kind: "owner_approval", Detail: "send the external email now",
		SensitiveActions: []task.SensitiveAction{task.SensitiveExternalSend},
	}, t0.Add(time.Hour))
	if err != nil || out.Refusal != "" || out.Task.State != TaskAwaitingOwnerApproval ||
		out.Task.OwnerApprovalState != task.OwnerApprovalPending || out.ApprovalID == "" {
		t.Fatalf("approval request = %+v err=%v", out, err)
	}
	if _, _, err := st.ApplyRelayedOverride("task-1", "worker-a", string(task.OverridePause),
		"owner approved, continue", "", "ov-3", "env-ov-3", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.OwnerApprovalState != task.OwnerApprovalPending {
		t.Fatalf("relayed claim approved the gate: %+v", got)
	}
	if _, err := st.ResumeOwnerPause("task-1", "maestro", "continue", t0.Add(2*time.Hour)); err == nil {
		t.Fatal("maestro resumed past a pending owner gate")
	}
	// Owner approval releases the gate but not the relayed pause;
	// maestro resume then returns it to running.
	if _, _, err := st.DecideOwnerApproval(out.ApprovalID, true, "owner", "send it", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskPausedOwner || got.OwnerApprovalState != task.OwnerApprovalApproved {
		t.Fatalf("after approval under relayed pause = %+v", got)
	}
	resumed, err := st.ResumeOwnerPause("task-1", "maestro", "approved, continue", t0.Add(3*time.Hour))
	if err != nil || resumed.State != TaskRunning {
		t.Fatalf("resumed = %+v err=%v", resumed, err)
	}
}

// Role changes and invites are listed sensitive actions: they wait
// for a recorded owner approval bound to the exact action.
func TestRoleAndInviteWaitForOwnerApproval(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)

	req, err := st.RequestRoleChange("worker-a", protocol.RoleReviewer, false, "maestro", "review load", t0)
	if err != nil || req.State != ApprovalPending {
		t.Fatalf("role request = %+v err=%v", req, err)
	}
	member, _, _ := st.GetMember("worker-a")
	if member.CurrentRole != protocol.RoleWorker {
		t.Fatalf("role changed before approval: %+v", member)
	}
	if _, err := st.ExecuteRoleChange(req.ID, "maestro", t0); err == nil {
		t.Fatal("role change executed without owner approval")
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteRoleChange(req.ID, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	member, _, _ = st.GetMember("worker-a")
	if member.CurrentRole != protocol.RoleReviewer {
		t.Fatalf("role after approved execution = %+v", member)
	}
	if _, err := st.ExecuteRoleChange(req.ID, "maestro", t0); err == nil {
		t.Fatal("approval consumed twice")
	}

	inviteReq, err := st.RequestInvite("worker-b", protocol.RoleWorker, time.Hour, "maestro", "new worker", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.IssueApprovedInvite(inviteReq.ID, "maestro", t0); err == nil {
		t.Fatal("invite issued without owner approval")
	}
	if _, _, err := st.DecideOwnerApproval(inviteReq.ID, false, "owner", "not now", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IssueApprovedInvite(inviteReq.ID, "maestro", t0); err == nil {
		t.Fatal("invite issued after owner rejection")
	}
}
