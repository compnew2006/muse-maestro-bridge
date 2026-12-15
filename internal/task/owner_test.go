package task

import (
	"testing"

	"wakilmesh/internal/protocol"
)

// Task 9 payload contract: classification is explicit (reason +
// approved-list actions), a listed action is sensitive by itself,
// plan revision binds lifecycle replies to the current plan, and a
// relayed owner override can only pause/narrow/note to the maestro — never
// approve, resume, widen, or lower.
func TestOwnerGatePayloadContract(t *testing.T) {
	assign := []byte(`{"title":"Pay supplier","goal":"pay invoice","scope_of_work":"one payment","sensitivity":"normal","classification_reason":"money leaves the account","sensitive_actions":["money"],"owner_approval":"pending","plan_revision":1,"side_effect_class":"never-auto-retry","deliverable":"receipt","assignment_mode":"named"}`)
	parsed, err := ParseAssign(assign)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Sensitivity != SensitivitySensitive {
		t.Fatalf("listed money action classified %q, want sensitive by itself", parsed.Sensitivity)
	}
	if len(parsed.SensitiveActions) != 1 || parsed.SensitiveActions[0] != SensitiveMoney {
		t.Fatalf("sensitive actions = %v", parsed.SensitiveActions)
	}

	for name, payload := range map[string][]byte{
		"missing classification reason": []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
		"missing sensitive actions":     []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
		"unknown sensitive action":      []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"sensitive","classification_reason":"x","sensitive_actions":["whatever"],"owner_approval":"pending","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
		"sensitive without gate state":  []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"sensitive","classification_reason":"x","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
		"normal claiming approval":      []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"approved","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
		"revision zero":                 []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":0,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`),
	} {
		if _, err := ParseAssign(payload); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}

	// Lifecycle replies carry the plan revision they answer.
	if _, err := ParseAccept([]byte(`{"accepted":true}`)); err == nil {
		t.Fatal("accept without plan_revision accepted")
	}
	if _, err := ParseProgress([]byte(`{"state":"running","done":"x","next":"y"}`)); err == nil {
		t.Fatal("progress without plan_revision accepted")
	}
	if _, err := ParseResult([]byte(`{"outcome":"o","evidence":"e","open_risks":[]}`)); err == nil {
		t.Fatal("result without plan_revision accepted")
	}

	// Relayed override: safe direction only.
	for _, action := range []string{"pause", "narrow", "escalate"} {
		payload := []byte(`{"action":"` + action + `","detail":"owner said stop"}`)
		if action == "narrow" {
			payload = []byte(`{"action":"narrow","detail":"owner narrowed it","narrowed_scope":"read only"}`)
		}
		if _, err := ParseOwnerOverride(payload); err != nil {
			t.Fatalf("relayed %s not accepted: %v", action, err)
		}
	}
	for name, payload := range map[string][]byte{
		"approve":         []byte(`{"action":"approve","detail":"owner approved"}`),
		"resume":          []byte(`{"action":"resume","detail":"owner resumed"}`),
		"widen":           []byte(`{"action":"widen","detail":"more scope"}`),
		"lower":           []byte(`{"action":"lower_sensitivity","detail":"not sensitive"}`),
		"extra approve":   []byte(`{"action":"pause","detail":"stop","owner_approved":true}`),
		"narrow no scope": []byte(`{"action":"narrow","detail":"narrow it"}`),
	} {
		if _, err := ParseOwnerOverride(payload); err == nil {
			t.Fatalf("relayed override %s accepted", name)
		}
		if err := ValidatePayload(protocol.MessageOwnerOverride, payload); err == nil {
			t.Fatalf("ValidatePayload relayed override %s accepted", name)
		}
	}

	// Direct-owner reports and approval requests are strict note to the maestro
	// shapes; a direct report may approve/resume (highest authority),
	// an approval request names the listed actions waiting.
	direct := []byte(`{"kind":"owner-override-direct","task_id":"task-1","action":"approve_sensitive","detail":"owner approved in my chat","needs":"record and resume"}`)
	esc, err := ParseEscalate(direct)
	if err != nil || esc.Action != DirectApproveSensitive {
		t.Fatalf("direct report = %+v err=%v", esc, err)
	}
	request := []byte(`{"kind":"owner-approval","task_id":"task-1","detail":"send the external email","sensitive_actions":["external_send_publish"],"needs":"owner approval before sending"}`)
	esc, err = ParseEscalate(request)
	if err != nil || len(esc.SensitiveActions) != 1 {
		t.Fatalf("approval request = %+v err=%v", esc, err)
	}
	for name, payload := range map[string][]byte{
		"direct unknown action": []byte(`{"kind":"owner-override-direct","task_id":"task-1","action":"widen","detail":"x"}`),
		"approval no actions":   []byte(`{"kind":"owner-approval","task_id":"task-1","detail":"x"}`),
		"approval no task":      []byte(`{"kind":"owner-approval","detail":"x","sensitive_actions":["money"]}`),
	} {
		if _, err := ParseEscalate(payload); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
