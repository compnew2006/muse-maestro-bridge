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
		SideEffectClass: task.SideEffectRepeatable, Deliverable: "d",
		AssignmentMode: task.ModeNamed, Contract: &contract,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: sens, ClassificationReason: "routine",
		SideEffectClass: task.SideEffectRepeatable,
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
	if out.Refusal != "" || out.Record.Decision != task.EffectAllow || out.Record.ID < 1 {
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

	// Same key, different content: audited refusal, no new row.
	p2 := p
	p2.Target = "workspace/other.md"
	out = propose(t, st, "task-eff", "env-e1-conflict", p2)
	if out.Refusal != "idempotency_conflict" {
		t.Fatalf("key-reuse outcome = %+v, want audited refusal", out)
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

	// Confirming a non-allowed effect is refused.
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
	if err != nil || confirmOut.Refusal != "effect_not_allowed" {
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
	if out := propose(t, st, "task-frz", "env-f1", p); out.Refusal != "context_handle_mismatch" {
		t.Fatalf("handle refusal = %+v", out)
	}
	p = base
	p.IdempotencyKey, p.PlanRevision = "eff-stale", 99
	if out := propose(t, st, "task-frz", "env-f2", p); out.Refusal != "stale_plan" {
		t.Fatalf("stale refusal = %+v", out)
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
