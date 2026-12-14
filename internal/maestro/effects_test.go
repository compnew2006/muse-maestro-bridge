package maestro

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Effects monitor envelope flow (ADR-0009 phase 2): proposal is
// decided in the accept transaction and the decision returns to
// the member; confirmation records the receipt.
func TestEffectProposalDecisionConfirmFlow(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	params := assignParams("task-eff", "worker-a", task.SideEffectRepeatable)
	params.Assign.Contract = &task.Contract{
		AllowedEffects: []task.EffectType{task.EffectInternalWrite, task.EffectExternalSend},
	}
	// Sensitive effect declared: parks at owner gate first.
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if created.Sensitivity != task.SensitivitySensitive {
		t.Fatalf("sensitivity = %s, want sensitive", created.Sensitivity)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, true, "approved"); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-eff", protocol.MessageTaskAccept,
		"task-eff", []byte(`{"accepted":true,"plan_revision":1}`))

	propose := func(id string, p task.EffectProposal) SubmitResult {
		payload, _ := json.Marshal(p)
		return f.submitFrom(t, f.worker, id, protocol.MessageEffectPropose, "task-eff", payload)
	}
	base := task.EffectProposal{
		ContextHandle: "ctx-task-eff", PlanRevision: 1,
		Description: "write report", Target: "workspace/report.md",
	}
	p := base
	p.EffectType, p.IdempotencyKey = task.EffectInternalWrite, "eff-write-1"
	f.now = t0.Add(10 * time.Minute)
	inboxBefore := f.mailbox.inboxCount("worker-a")
	result := propose("env-eff-1", p)
	if result.EffectOutcome == nil ||
		result.EffectOutcome.Record.Decision != task.EffectAllow {
		t.Fatalf("allow outcome = %+v", result.EffectOutcome)
	}
	effectID := result.EffectOutcome.Record.ID
	if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
		t.Fatalf("worker inbox = %d, want %d (decision envelope)", n, inboxBefore+1)
	}

	// Sensitive in-contract effect: needs approval, alert raised.
	p = base
	p.EffectType, p.IdempotencyKey = task.EffectExternalSend, "eff-send-1"
	p.Description, p.Target = "send report", "client@example.com"
	result = propose("env-eff-2", p)
	if result.EffectOutcome.Record.Decision != task.EffectNeedsApproval ||
		result.EffectOutcome.Record.Code != task.ErrCodeEffectNeedsOwnerApproval {
		t.Fatalf("needs-approval outcome = %+v", result.EffectOutcome)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "effect_needs_approval:2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("needs-approval alert missing: %+v", alerts)
	}

	// Confirm the allowed effect.
	payload, _ := json.Marshal(task.EffectConfirmation{
		EffectID: effectID, IdempotencyKey: "eff-write-1",
		Receipt: "wrote workspace/report.md", PlanRevision: 1,
	})
	result = f.submitFrom(t, f.worker, "env-eff-confirm", protocol.MessageEffectConfirm,
		"task-eff", payload)
	if result.EffectOutcome == nil || !result.EffectOutcome.Record.Confirmed {
		t.Fatalf("confirm outcome = %+v", result.EffectOutcome)
	}
	effects, err := f.st.Effects("task-eff")
	if err != nil || len(effects) != 2 || !effects[0].Confirmed {
		t.Fatalf("effects = %+v err=%v", effects, err)
	}
	if err := f.st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Phase 3 flow: sensitive proposal records an approval request,
// owner approval + re-proposal yields allow, confirmation
// consumes; an owner freeze then denies new sensitive effects.
func TestEffectApprovalAndFreezeFlow(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	params := assignParams("task-appr", "worker-a", task.SideEffectRepeatable)
	params.Assign.Contract = &task.Contract{
		AllowedEffects: []task.EffectType{task.EffectInternalWrite, task.EffectExternalSend},
	}
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, created.OwnerApprovalID, true, "approved"); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-appr", protocol.MessageTaskAccept,
		"task-appr", []byte(`{"accepted":true,"plan_revision":1}`))
	propose := func(id, key string) SubmitResult {
		payload, _ := json.Marshal(task.EffectProposal{
			EffectType: task.EffectExternalSend, ContextHandle: "ctx-task-appr",
			Description: "send report", Target: "client@example.com",
			IdempotencyKey: key, PlanRevision: 1,
		})
		return f.submitFrom(t, f.worker, id, protocol.MessageEffectPropose, "task-appr", payload)
	}
	f.now = t0.Add(10 * time.Minute)
	result := propose("env-appr-1", "eff-send-1")
	rec := result.EffectOutcome.Record
	if rec.Decision != task.EffectNeedsApproval || rec.ApprovalID == "" {
		t.Fatalf("needs-approval outcome = %+v", rec)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx, rec.ApprovalID, true, "send it"); err != nil {
		t.Fatal(err)
	}
	result = propose("env-appr-1-again", "eff-send-1")
	if result.EffectOutcome.Record.Decision != task.EffectAllow ||
		!result.EffectOutcome.Duplicate {
		t.Fatalf("approved re-proposal = %+v", result.EffectOutcome)
	}
	payload, _ := json.Marshal(task.EffectConfirmation{
		EffectID: rec.ID, IdempotencyKey: "eff-send-1",
		Receipt: "sent", PlanRevision: 1,
	})
	result = f.submitFrom(t, f.worker, "env-appr-confirm", protocol.MessageEffectConfirm,
		"task-appr", payload)
	if !result.EffectOutcome.Record.Confirmed ||
		result.EffectOutcome.Record.ApprovalState != "consumed" {
		t.Fatalf("confirm outcome = %+v", result.EffectOutcome)
	}

	if _, err := f.svc.FreezeEffects(ctx, "global", "", "incident"); err != nil {
		t.Fatal(err)
	}
	result = propose("env-appr-2", "eff-send-2")
	if result.EffectOutcome.Record.Decision != task.EffectDeny ||
		result.EffectOutcome.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("frozen outcome = %+v", result.EffectOutcome)
	}
	if _, err := f.svc.UnfreezeEffects(ctx, "global", "", "resolved"); err != nil {
		t.Fatal(err)
	}
	result = propose("env-appr-3", "eff-send-3")
	if result.EffectOutcome.Record.Decision != task.EffectNeedsApproval {
		t.Fatalf("unfrozen outcome = %+v", result.EffectOutcome)
	}
	if err := f.st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}
