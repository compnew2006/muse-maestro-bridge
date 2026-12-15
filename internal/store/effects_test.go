package store

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// createEffectTask records a running task whose contract declares
// the given allowed effects.
func createEffectTask(t *testing.T, st *Store, id string, effects []task.EffectType) task.Contract {
	return createEffectTaskClass(t, st, id, effects, task.SideEffectRepeatable)
}

func createEffectTaskClass(t *testing.T, st *Store, id string, effects []task.EffectType, class task.SideEffectClass) task.Contract {
	t.Helper()
	contract, err := task.FillContract(&task.Contract{AllowedEffects: effects}, id)
	if err != nil {
		t.Fatal(err)
	}
	sens := task.SensitivityNormal
	approval := task.OwnerApprovalNotRequired
	if contract.HasSensitiveEffect() {
		sens = task.SensitivitySensitive
		approval = task.OwnerApprovalApproved
	}
	payload, err := json.Marshal(task.Assign{
		Title: "Task " + id, Goal: "g", ScopeOfWork: "s",
		Sensitivity: sens, ClassificationReason: "routine",
		SensitiveActions: []task.SensitiveAction{},
		OwnerApproval:    approval, PlanRevision: 1,
		SideEffectClass: class, Deliverable: "d",
		AssignmentMode: task.ModeNamed, Contract: &contract,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: sens, ClassificationReason: "routine",
		SideEffectClass: class,
		AssignPayload:   payload, Actor: "maestro",
	}, t0); err != nil {
		t.Fatal(err)
	}
	// Sensitive tasks park at the gate; approve to run.
	if sens == task.SensitivitySensitive {
		got, _, _ := st.GetTask(id)
		if _, _, err := st.DecideOwnerApproval(got.OwnerApprovalID, true, "owner", "approved", t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RecordAccept(id, "worker-a", true, "", "env-acc-"+id,
		t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	return contract
}

func propose(t *testing.T, st *Store, taskID, envelope string, p task.EffectProposal) EffectOutcome {
	t.Helper()
	var out EffectOutcome
	err := st.withTxAudited(func(tx *sql.Tx) error {
		var err error
		out, err = applyEffectEventTx(tx,
			protocol.Envelope{ID: envelope, From: "worker-a", TaskID: taskID},
			EffectEvent{Proposal: &p}, t0.Add(10*time.Minute))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEffectsMonitorDecisions(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-eff",
		[]task.EffectType{task.EffectReadOnly, task.EffectInternalWrite, task.EffectExternalSend})
	base := task.EffectProposal{
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
		Description: "write the report", Target: "workspace/report.md",
	}

	// Allow: in contract, not sensitive.
	p := base
	p.EffectType, p.IdempotencyKey = task.EffectInternalWrite, "eff-write-1"
	out := propose(t, st, "task-eff", "env-e1", p)
	if out.Decline != "" || out.Record.Decision != task.EffectAllow || out.Record.ID < 1 {
		t.Fatalf("allow outcome = %+v", out)
	}
	allowID := out.Record.ID

	// Duplicate redelivery: same decision, marked duplicate, no
	// new row.
	out = propose(t, st, "task-eff", "env-e1-retry", p)
	if !out.Duplicate || out.Record.ID != allowID {
		t.Fatalf("duplicate outcome = %+v", out)
	}
	effects, err := st.Effects("task-eff")
	if err != nil || len(effects) != 1 {
		t.Fatalf("effects after duplicate = %v err=%v", effects, err)
	}

	// Same key, different content: audited decline, no new row.
	p2 := p
	p2.Target = "workspace/other.md"
	out = propose(t, st, "task-eff", "env-e1-conflict", p2)
	if out.Decline != "idempotency_conflict" {
		t.Fatalf("key-reuse outcome = %+v, want audited decline", out)
	}

	// Deny: outside the contract.
	p = base
	p.EffectType, p.IdempotencyKey = task.EffectSpend, "eff-spend-1"
	p.Description, p.Target = "buy credits", "vendor"
	out = propose(t, st, "task-eff", "env-e2", p)
	if out.Record.Decision != task.EffectDeny ||
		out.Record.Code != task.ErrCodeEffectDeniedOutOfContract {
		t.Fatalf("deny outcome = %+v", out)
	}

	// Needs approval: sensitive, in contract. Phase 3 owns the
	// approval itself; the effect does not proceed meanwhile.
	p = base
	p.EffectType, p.IdempotencyKey = task.EffectExternalSend, "eff-send-1"
	p.Description, p.Target = "send the report", "client@example.com"
	out = propose(t, st, "task-eff", "env-e3", p)
	if out.Record.Decision != task.EffectNeedsApproval ||
		out.Record.Code != task.ErrCodeEffectNeedsOwnerApproval {
		t.Fatalf("needs-approval outcome = %+v", out)
	}
	sendID := out.Record.ID

	// Confirming a non-allowed effect is not accepted.
	var confirmOut EffectOutcome
	err = st.withTxAudited(func(tx *sql.Tx) error {
		var err error
		confirmOut, err = applyEffectEventTx(tx,
			protocol.Envelope{ID: "env-c0", From: "worker-a", TaskID: "task-eff"},
			EffectEvent{Confirmation: &task.EffectConfirmation{
				EffectID: sendID, IdempotencyKey: "eff-send-1",
				Receipt: "sent", PlanRevision: 1,
			}}, t0.Add(12*time.Minute))
		return err
	})
	if err != nil || confirmOut.Decline != "effect_not_allowed" {
		t.Fatalf("confirm non-allowed = %+v err=%v", confirmOut, err)
	}

	// Confirm the allowed effect; re-confirmation is idempotent.
	for i, envID := range []string{"env-c1", "env-c1-retry"} {
		err = st.withTxAudited(func(tx *sql.Tx) error {
			var err error
			confirmOut, err = applyEffectEventTx(tx,
				protocol.Envelope{ID: envID, From: "worker-a", TaskID: "task-eff"},
				EffectEvent{Confirmation: &task.EffectConfirmation{
					EffectID: allowID, IdempotencyKey: "eff-write-1",
					Receipt: "wrote workspace/report.md", PlanRevision: 1,
				}}, t0.Add(13*time.Minute))
			return err
		})
		if err != nil || !confirmOut.Record.Confirmed || confirmOut.Duplicate != (i == 1) {
			t.Fatalf("confirm %d = %+v err=%v", i, confirmOut, err)
		}
	}

	effects, err = st.Effects("task-eff")
	if err != nil || len(effects) != 3 {
		t.Fatalf("effects = %v err=%v, want 3 rows", effects, err)
	}
	// Re-proposing the confirmed allow: duplicate with the
	// duplicate code — a spent allow is not a fresh right.
	p = base
	p.EffectType, p.IdempotencyKey = task.EffectInternalWrite, "eff-write-1"
	out = propose(t, st, "task-eff", "env-e1-again", p)
	payload := out.DecisionPayload()
	if !out.Duplicate || !payload.Confirmed ||
		payload.Code != task.ErrCodeEffectDuplicate {
		t.Fatalf("confirmed duplicate payload = %+v", payload)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

func TestEffectsMonitorFrozenAndRefusals(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-frz", nil)
	base := task.EffectProposal{
		EffectType: task.EffectInternalWrite, ContextHandle: contract.ContextHandle,
		Description: "write", Target: "workspace/x.md", PlanRevision: 1,
	}

	// Handle mismatch and stale plan are refusals, no row written.
	p := base
	p.IdempotencyKey, p.ContextHandle = "eff-bad-handle", "ctx-other"
	if out := propose(t, st, "task-frz", "env-f1", p); out.Decline != "context_handle_mismatch" {
		t.Fatalf("handle decline = %+v", out)
	}
	p = base
	p.IdempotencyKey, p.PlanRevision = "eff-stale", 99
	if out := propose(t, st, "task-frz", "env-f2", p); out.Decline != "stale_plan" {
		t.Fatalf("stale decline = %+v", out)
	}
	if effects, _ := st.Effects("task-frz"); len(effects) != 0 {
		t.Fatalf("refused proposals wrote rows: %v", effects)
	}

	// Owner pause freezes effects: deny effect_frozen.
	if _, err := st.RaiseSensitivity("task-frz", "reviewer-a", "pause it", t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	p = base
	p.IdempotencyKey = "eff-frozen-1"
	out := propose(t, st, "task-frz", "env-f3", p)
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("frozen outcome = %+v", out)
	}
}

func confirmEffect(t *testing.T, st *Store, taskID, envelope string, c task.EffectConfirmation) EffectOutcome {
	t.Helper()
	var out EffectOutcome
	err := st.withTxAudited(func(tx *sql.Tx) error {
		var err error
		out, err = applyEffectEventTx(tx,
			protocol.Envelope{ID: envelope, From: "worker-a", TaskID: taskID},
			EffectEvent{Confirmation: &c}, t0.Add(20*time.Minute))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Phase 3: one-effect-once owner approval — created once,
// approval allows that effect only, confirmation consumes it,
// and a spent approval never works again.
func TestEffectOwnerApprovalOnce(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-appr",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	send := task.EffectProposal{
		EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
		Description: "send the report", Target: "client@example.com",
		IdempotencyKey: "eff-send-1", PlanRevision: 1,
	}
	out := propose(t, st, "task-appr", "env-a1", send)
	if out.Record.Decision != task.EffectNeedsApproval || out.Record.ApprovalID == "" ||
		out.Record.ApprovalState != ApprovalPending {
		t.Fatalf("needs-approval outcome = %+v", out)
	}
	approvalID := out.Record.ApprovalID
	effectID := out.Record.ID

	// Duplicate proposal: same effect, same approval, no second
	// request.
	out = propose(t, st, "task-appr", "env-a1-retry", send)
	if !out.Duplicate || out.Record.ApprovalID != approvalID ||
		out.Record.Decision != task.EffectNeedsApproval {
		t.Fatalf("duplicate outcome = %+v", out)
	}
	pending, err := st.ListApprovals(ApprovalPending)
	if err != nil {
		t.Fatal(err)
	}
	effectPending := 0
	for _, req := range pending {
		if req.Kind == ApprovalKindEffect {
			effectPending++
			if req.TaskID != "task-appr" || req.ID != approvalID {
				t.Fatalf("effect approval = %+v", req)
			}
		}
	}
	if effectPending != 1 {
		t.Fatalf("pending effect approvals = %d, want 1 (%v)", effectPending, pending)
	}

	// Confirm before approval is not accepted; only the owner decides.
	if out := confirmEffect(t, st, "task-appr", "env-a-c0", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-send-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "effect_not_allowed" {
		t.Fatalf("confirm before approval = %+v", out)
	}
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "maestro", "relayed claim", t0.Add(15*time.Minute)); err == nil {
		t.Fatal("non-owner decided an effect approval")
	}
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "owner", "send it", t0.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Re-propose the same effect: allow, same effect, no code.
	out = propose(t, st, "task-appr", "env-a1-again", send)
	if !out.Duplicate || out.Record.ID != effectID ||
		out.Record.Decision != task.EffectAllow || out.Record.Code != "" ||
		out.Record.OriginalDecision != task.EffectNeedsApproval {
		t.Fatalf("approved re-proposal = %+v", out)
	}

	// A second effect needs its own approval — the first does
	// not extend to it.
	send2 := send
	send2.IdempotencyKey, send2.Target = "eff-send-2", "other@example.com"
	out = propose(t, st, "task-appr", "env-a2", send2)
	if out.Record.Decision != task.EffectNeedsApproval ||
		out.Record.ApprovalID == "" || out.Record.ApprovalID == approvalID {
		t.Fatalf("second effect outcome = %+v", out)
	}

	// Confirm consumes the approval in the same transaction.
	out = confirmEffect(t, st, "task-appr", "env-a-c1", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-send-1", Receipt: "sent", PlanRevision: 1,
	})
	if out.Decline != "" || !out.Record.Confirmed || out.Record.ApprovalState != ApprovalConsumed {
		t.Fatalf("confirm approved = %+v", out)
	}
	req, found, err := st.GetApproval(approvalID)
	if err != nil || !found || req.State != ApprovalConsumed || req.ConsumedAt == nil {
		t.Fatalf("approval after confirm = %+v found=%v err=%v", req, found, err)
	}

	// Spent: duplicate proposal is effect_duplicate, re-confirm
	// is idempotent, and the approval cannot be decided again.
	out = propose(t, st, "task-appr", "env-a1-spent", send)
	if payload := out.DecisionPayload(); !out.Duplicate || !payload.Confirmed ||
		payload.Code != task.ErrCodeEffectDuplicate {
		t.Fatalf("spent duplicate = %+v payload %+v", out, payload)
	}
	if out := confirmEffect(t, st, "task-appr", "env-a-c1-retry", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-send-1", Receipt: "sent again", PlanRevision: 1,
	}); !out.Duplicate || out.Record.Receipt != "sent" {
		t.Fatalf("re-confirm = %+v", out)
	}
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "owner", "again", t0.Add(30*time.Minute)); err == nil {
		t.Fatal("consumed effect approval decided again")
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Phase 3: owner rejection is a standing deny with its own code.
func TestEffectOwnerRejected(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-rej",
		[]task.EffectType{task.EffectExternalPublish})
	p := task.EffectProposal{
		EffectType: task.EffectExternalPublish, ContextHandle: contract.ContextHandle,
		Description: "publish the post", Target: "blog",
		IdempotencyKey: "eff-pub-1", PlanRevision: 1,
	}
	out := propose(t, st, "task-rej", "env-r1", p)
	if _, _, err := st.DecideOwnerApproval(out.Record.ApprovalID, false, "owner",
		"not this week", t0.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-rej", "env-r1-again", p)
	if out.Record.Decision != task.EffectDeny ||
		out.Record.Code != task.ErrCodeEffectOwnerRejected ||
		out.Record.ApprovalState != ApprovalRejected {
		t.Fatalf("rejected re-proposal = %+v", out)
	}
	if out := confirmEffect(t, st, "task-rej", "env-r-c1", task.EffectConfirmation{
		EffectID: out.Record.ID, IdempotencyKey: "eff-pub-1", Receipt: "published", PlanRevision: 1,
	}); out.Decline != "effect_not_allowed" {
		t.Fatalf("confirm rejected = %+v", out)
	}
	effects, err := st.Effects("task-rej")
	if err != nil || len(effects) != 1 ||
		effects[0].Decision != task.EffectDeny ||
		effects[0].OriginalDecision != task.EffectNeedsApproval {
		t.Fatalf("effects = %+v err=%v", effects, err)
	}
}

// Phase 3: freeze scopes deny sensitive effects immediately
// (beating an unconsumed approval), internal effects continue,
// confirmation under freeze is not accepted without consuming, and
// only the owner freezes/unfreezes.
func TestEffectFreezeScopes(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-freeze",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	send := func(key string) task.EffectProposal {
		return task.EffectProposal{
			EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
			Description: "send", Target: "client@example.com",
			IdempotencyKey: key, PlanRevision: 1,
		}
	}
	now := t0.Add(30 * time.Minute)

	// Approved but unexecuted effect, then a global freeze.
	out := propose(t, st, "task-freeze", "env-z1", send("eff-z-1"))
	approvedID, approvalID := out.Record.ID, out.Record.ApprovalID
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "owner", "ok", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FreezeEffects(FreezeScopeGlobal, "", "worker-a", "stop", now); err == nil {
		t.Fatal("non-owner froze effects")
	}
	if _, err := st.FreezeEffects(FreezeScopeGlobal, "", "owner", "", now); err == nil {
		t.Fatal("freeze without reason accepted")
	}
	if _, err := st.FreezeEffects(FreezeScopeMember, "nobody", "owner", "stop", now); err == nil {
		t.Fatal("freeze of unknown member accepted")
	}
	if _, err := st.FreezeEffects(FreezeScopeTask, "no-such-task", "owner", "stop", now); err == nil {
		t.Fatal("freeze of unknown task accepted")
	}
	if _, err := st.FreezeEffects(FreezeScopeGlobal, "", "owner", "incident", now); err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveEffectFreezes()
	if err != nil || len(active) != 1 || active[0].Scope != FreezeScopeGlobal {
		t.Fatalf("active freezes = %+v err=%v", active, err)
	}

	// Freeze beats the earlier approval: re-proposal denies,
	// confirmation is not accepted and does not consume.
	out = propose(t, st, "task-freeze", "env-z1-frozen", send("eff-z-1"))
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("frozen approved re-proposal = %+v", out)
	}
	if out := confirmEffect(t, st, "task-freeze", "env-z-c1", task.EffectConfirmation{
		EffectID: approvedID, IdempotencyKey: "eff-z-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "effect_frozen" {
		t.Fatalf("confirm under freeze = %+v", out)
	}
	if req, _, _ := st.GetApproval(approvalID); req.State != ApprovalApproved {
		t.Fatalf("approval consumed by refused confirmation: %+v", req)
	}

	// New sensitive effect denies frozen and creates no approval
	// request; internal write still allows and confirms.
	out = propose(t, st, "task-freeze", "env-z2", send("eff-z-2"))
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen ||
		out.Record.ApprovalID != "" {
		t.Fatalf("frozen new sensitive = %+v", out)
	}
	write := task.EffectProposal{
		EffectType: task.EffectInternalWrite, ContextHandle: contract.ContextHandle,
		Description: "write", Target: "workspace/x.md",
		IdempotencyKey: "eff-z-write", PlanRevision: 1,
	}
	out = propose(t, st, "task-freeze", "env-z3", write)
	if out.Record.Decision != task.EffectAllow {
		t.Fatalf("internal write under freeze = %+v", out)
	}
	if out := confirmEffect(t, st, "task-freeze", "env-z-c2", task.EffectConfirmation{
		EffectID: out.Record.ID, IdempotencyKey: "eff-z-write", Receipt: "wrote", PlanRevision: 1,
	}); out.Decline != "" || !out.Record.Confirmed {
		t.Fatalf("confirm internal under freeze = %+v", out)
	}

	// Unfreeze restores the approved allow; confirmation then
	// consumes. Member and task scopes each deny on their own.
	if _, err := st.UnfreezeEffects(FreezeScopeGlobal, "", "owner", "resolved", now); err != nil {
		t.Fatal(err)
	}
	if active, _ := st.ActiveEffectFreezes(); len(active) != 0 {
		t.Fatalf("active freezes after unfreeze = %+v", active)
	}
	out = propose(t, st, "task-freeze", "env-z1-unfrozen", send("eff-z-1"))
	if out.Record.Decision != task.EffectAllow {
		t.Fatalf("unfrozen approved re-proposal = %+v", out)
	}
	if out := confirmEffect(t, st, "task-freeze", "env-z-c3", task.EffectConfirmation{
		EffectID: approvedID, IdempotencyKey: "eff-z-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "" || out.Record.ApprovalState != ApprovalConsumed {
		t.Fatalf("confirm after unfreeze = %+v", out)
	}
	for _, scopeSubject := range [][2]string{
		{FreezeScopeMember, "worker-a"},
		{FreezeScopeTask, "task-freeze"},
	} {
		if _, err := st.FreezeEffects(scopeSubject[0], scopeSubject[1], "owner", "hold", now); err != nil {
			t.Fatal(err)
		}
		out = propose(t, st, "task-freeze", "env-z-"+scopeSubject[0],
			send("eff-z-"+scopeSubject[0]))
		if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
			t.Fatalf("%s freeze outcome = %+v", scopeSubject[0], out)
		}
		if _, err := st.UnfreezeEffects(scopeSubject[0], scopeSubject[1], "owner", "go", now); err != nil {
			t.Fatal(err)
		}
	}
	out = propose(t, st, "task-freeze", "env-z4", send("eff-z-4"))
	if out.Record.Decision != task.EffectNeedsApproval || out.Record.ApprovalID == "" {
		t.Fatalf("after all unfreezes = %+v", out)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Review finding 1: an approved effect approval does not survive
// an owner pause or cancellation — re-proposal denies frozen,
// confirmation is not accepted without consuming.
func TestEffectApprovalDoesNotSurvivePauseOrCancel(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-stop",
		[]task.EffectType{task.EffectExternalSend})
	send := func(key string) task.EffectProposal {
		return task.EffectProposal{
			EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
			Description: "send", Target: "client@example.com",
			IdempotencyKey: key, PlanRevision: 1,
		}
	}
	now := t0.Add(30 * time.Minute)
	out := propose(t, st, "task-stop", "env-s1", send("eff-s-1"))
	effectID, approvalID := out.Record.ID, out.Record.ApprovalID
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "owner", "ok", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ApplyRelayedOverride("task-stop", "worker-a", "pause",
		"owner said stop", "", "ovr-stop-1", "env-ovr-1", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-stop", "env-s1-paused", send("eff-s-1"))
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("approved re-proposal while paused = %+v", out)
	}
	if out := confirmEffect(t, st, "task-stop", "env-s-c1", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-s-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "effect_frozen" {
		t.Fatalf("confirm while paused = %+v", out)
	}
	if req, _, _ := st.GetApproval(approvalID); req.State != ApprovalApproved {
		t.Fatalf("approval consumed while paused: %+v", req)
	}
	// Resume restores the allow; then cancel kills it for good.
	if _, err := st.ResumeOwnerPause("task-stop", "maestro", "owner resumed", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-stop", "env-s1-resumed", send("eff-s-1"))
	if out.Record.Decision != task.EffectAllow {
		t.Fatalf("approved re-proposal after resume = %+v", out)
	}
	if _, err := st.CancelTask("task-stop", "owner", "no longer needed", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-stop", "env-s1-cancelled", send("eff-s-1"))
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("approved re-proposal after cancel = %+v", out)
	}
	if out := confirmEffect(t, st, "task-stop", "env-s-c2", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-s-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "effect_frozen" {
		t.Fatalf("confirm after cancel = %+v", out)
	}
	if req, _, _ := st.GetApproval(approvalID); req.State != ApprovalApproved {
		t.Fatalf("approval consumed after cancel: %+v", req)
	}

	// Pending effect approval on cancel: superseded, and the
	// duplicate denies explicitly instead of a phantom
	// needs_approval.
	contract2 := createEffectTask(t, st, "task-stop2",
		[]task.EffectType{task.EffectExternalSend})
	p := send("eff-s-2")
	p.ContextHandle = contract2.ContextHandle
	out = propose(t, st, "task-stop2", "env-s2", p)
	pendingID := out.Record.ApprovalID
	if _, err := st.CancelTask("task-stop2", "owner", "drop it", now); err != nil {
		t.Fatal(err)
	}
	if req, _, _ := st.GetApproval(pendingID); req.State != ApprovalSuperseded {
		t.Fatalf("pending effect approval after cancel = %+v", req)
	}
	out = propose(t, st, "task-stop2", "env-s2-cancelled", p)
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("pending re-proposal after cancel = %+v", out)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Review finding 2: outcome paths supersede only the task gate,
// never a pending per-effect approval.
func TestEffectApprovalSurvivesOutcomePaths(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	now := t0.Add(30 * time.Minute)
	send := func(contract task.Contract, key string) task.EffectProposal {
		return task.EffectProposal{
			EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
			Description: "send", Target: "client@example.com",
			IdempotencyKey: key, PlanRevision: 1,
		}
	}

	// Outcome proven by result: task gate mooted, effect
	// approval still pending and decidable.
	contract := createEffectTaskClass(t, st, "task-out1",
		[]task.EffectType{task.EffectExternalSend}, task.SideEffectNeverAutoRetry)
	out := propose(t, st, "task-out1", "env-o1", send(contract, "eff-o-1"))
	effectApproval := out.Record.ApprovalID
	stuck, changed, err := st.MarkStuck("task-out1",
		"heartbeat_and_progress_timeout", now)
	if err != nil || !changed || stuck.State != TaskOutcomeUnknown {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	res := submitResult(t, st, "task-out1", "env-o-r1", task.Result{
		Outcome: "sent", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
		Verification: []task.VerificationEvidence{
			{Kind: task.EvidenceExecutionReceipt, Detail: "provider receipt"}},
	}, now)
	if res.Task.State != TaskAwaitingReview {
		t.Fatalf("result = %+v", res)
	}
	if req, _, _ := st.GetApproval(effectApproval); req.State != ApprovalPending {
		t.Fatalf("effect approval after outcome proven = %+v, want pending", req)
	}

	// Outcome happened resolution: same protection.
	contract = createEffectTaskClass(t, st, "task-out2",
		[]task.EffectType{task.EffectExternalSend}, task.SideEffectNeverAutoRetry)
	out = propose(t, st, "task-out2", "env-o2", send(contract, "eff-o-2"))
	effectApproval = out.Record.ApprovalID
	if _, _, err := st.MarkStuck("task-out2",
		"heartbeat_and_progress_timeout", now); err != nil {
		t.Fatal(err)
	}
	resolved, err := st.ResolveOutcome("task-out2", OutcomeHappened, "owner",
		"confirmed in provider log", now)
	if err != nil || resolved.State != TaskOutcomeResolved {
		t.Fatalf("resolved = %+v err=%v", resolved, err)
	}
	if req, _, _ := st.GetApproval(effectApproval); req.State != ApprovalPending {
		t.Fatalf("effect approval after outcome happened = %+v, want pending", req)
	}
	// Terminal task: duplicate denies explicitly, never a
	// phantom needs_approval.
	out = propose(t, st, "task-out2", "env-o2-again", send(contract, "eff-o-2"))
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("re-proposal on terminal task = %+v", out)
	}
}

// Review finding 3: a transient freeze/pause deny is re-decided
// on re-proposal after the stop lifts — same key, fresh
// approval request for sensitive effects, allow for internal.
func TestEffectTransientDenyRedecided(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-redecide",
		[]task.EffectType{task.EffectInternalWrite, task.EffectExternalSend})
	now := t0.Add(30 * time.Minute)
	send := task.EffectProposal{
		EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
		Description: "send", Target: "client@example.com",
		IdempotencyKey: "eff-rd-1", PlanRevision: 1,
	}

	// Proposed under freeze: deny, no approval. After unfreeze,
	// same key re-decides to needs_approval with a decidable
	// request; approval then allows and confirmation consumes.
	if _, err := st.FreezeEffects(FreezeScopeGlobal, "", "owner", "incident", now); err != nil {
		t.Fatal(err)
	}
	out := propose(t, st, "task-redecide", "env-rd1", send)
	if out.Record.Decision != task.EffectDeny || out.Record.ApprovalID != "" {
		t.Fatalf("frozen proposal = %+v", out)
	}
	effectID := out.Record.ID
	if _, err := st.UnfreezeEffects(FreezeScopeGlobal, "", "owner", "resolved", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-redecide", "env-rd1-again", send)
	if !out.Duplicate || out.Record.ID != effectID ||
		out.Record.Decision != task.EffectNeedsApproval ||
		out.Record.Code != task.ErrCodeEffectNeedsOwnerApproval ||
		out.Record.ApprovalID == "" || out.Record.ApprovalState != ApprovalPending ||
		out.Record.OriginalDecision != task.EffectDeny {
		t.Fatalf("redecided proposal = %+v", out)
	}
	if _, _, err := st.DecideOwnerApproval(out.Record.ApprovalID, true, "owner", "ok", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-redecide", "env-rd1-approved", send)
	if out.Record.Decision != task.EffectAllow {
		t.Fatalf("redecided approved re-proposal = %+v", out)
	}
	if out := confirmEffect(t, st, "task-redecide", "env-rd-c1", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-rd-1", Receipt: "sent", PlanRevision: 1,
	}); out.Decline != "" || out.Record.ApprovalState != ApprovalConsumed {
		t.Fatalf("confirm redecided = %+v", out)
	}

	// Proposed under pause: sensitive and internal both deny;
	// after resume both re-decide (needs_approval / allow).
	if _, _, err := st.ApplyRelayedOverride("task-redecide", "worker-a", "pause",
		"owner said stop", "", "ovr-rd-1", "env-ovr-rd", now); err != nil {
		t.Fatal(err)
	}
	send2 := send
	send2.IdempotencyKey = "eff-rd-2"
	out = propose(t, st, "task-redecide", "env-rd2", send2)
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("paused sensitive proposal = %+v", out)
	}
	write := task.EffectProposal{
		EffectType: task.EffectInternalWrite, ContextHandle: contract.ContextHandle,
		Description: "write", Target: "workspace/x.md",
		IdempotencyKey: "eff-rd-write", PlanRevision: 1,
	}
	out = propose(t, st, "task-redecide", "env-rd3", write)
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("paused internal proposal = %+v", out)
	}
	if _, err := st.ResumeOwnerPause("task-redecide", "maestro", "owner resumed", now); err != nil {
		t.Fatal(err)
	}
	out = propose(t, st, "task-redecide", "env-rd2-again", send2)
	if out.Record.Decision != task.EffectNeedsApproval || out.Record.ApprovalID == "" {
		t.Fatalf("redecided paused sensitive = %+v", out)
	}
	out = propose(t, st, "task-redecide", "env-rd3-again", write)
	if out.Record.Decision != task.EffectAllow || out.Record.Code != "" {
		t.Fatalf("redecided paused internal = %+v", out)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Review finding 4: approval binds plan revision + context
// handle; a narrowing that bumps the revision makes it
// unspendable — a new effect needs a fresh approval.
func TestEffectApprovalBoundToPlanRevision(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-narrow",
		[]task.EffectType{task.EffectExternalSend})
	now := t0.Add(30 * time.Minute)
	send := task.EffectProposal{
		EffectType: task.EffectExternalSend, ContextHandle: contract.ContextHandle,
		Description: "send", Target: "client@example.com",
		IdempotencyKey: "eff-n-1", PlanRevision: 1,
	}
	out := propose(t, st, "task-narrow", "env-n1", send)
	effectID, approvalID := out.Record.ID, out.Record.ApprovalID
	if _, _, err := st.DecideOwnerApproval(approvalID, true, "owner", "ok", now); err != nil {
		t.Fatal(err)
	}
	// Owner narrows: pause with narrowed scope, resume bumps
	// the plan revision and returns the task for re-accept.
	if _, _, err := st.ApplyRelayedOverride("task-narrow", "worker-a", "narrow",
		"owner narrowed scope", "only the summary, no attachment",
		"ovr-n-1", "env-ovr-n", now); err != nil {
		t.Fatal(err)
	}
	resumed, err := st.ResumeOwnerPause("task-narrow", "maestro", "owner resumed narrowed", now)
	if err != nil || resumed.PlanRevision != 2 || resumed.State != TaskAssigned {
		t.Fatalf("resumed = %+v err=%v", resumed, err)
	}
	if _, err := st.RecordAccept("task-narrow", "worker-a", true, "", "env-n-acc", now); err != nil {
		t.Fatal(err)
	}
	send.PlanRevision = 2
	out = propose(t, st, "task-narrow", "env-n1-again", send)
	if out.Record.Decision != task.EffectDeny || out.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("approved re-proposal under new plan = %+v", out)
	}
	if out := confirmEffect(t, st, "task-narrow", "env-n-c1", task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-n-1", Receipt: "sent", PlanRevision: 2,
	}); out.Decline != "approval_binding_mismatch" {
		t.Fatalf("confirm under new plan = %+v", out)
	}
	if req, _, _ := st.GetApproval(approvalID); req.State != ApprovalApproved {
		t.Fatalf("approval consumed under new plan: %+v", req)
	}
	// A new effect under the new plan gets a fresh request.
	send.IdempotencyKey = "eff-n-2"
	out = propose(t, st, "task-narrow", "env-n2", send)
	if out.Record.Decision != task.EffectNeedsApproval ||
		out.Record.ApprovalID == "" || out.Record.ApprovalID == approvalID {
		t.Fatalf("new effect under new plan = %+v", out)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}
