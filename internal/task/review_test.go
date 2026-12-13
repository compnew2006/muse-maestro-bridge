package task

import (
	"testing"

	"muse-maestro-bridge/internal/protocol"
)

// Task 8: sensitivity decides the reviewer quorum — normal one,
// large/sensitive two independent reviewers.
func TestSensitivityQuorum(t *testing.T) {
	if SensitivityNormal.RequiredReviewers() != 1 {
		t.Fatalf("normal quorum = %d, want 1", SensitivityNormal.RequiredReviewers())
	}
	for _, s := range []Sensitivity{SensitivityLarge, SensitivitySensitive} {
		if !s.Valid() || s.RequiredReviewers() != 2 {
			t.Fatalf("%s valid=%v quorum=%d, want valid/2", s, s.Valid(), s.RequiredReviewers())
		}
	}
	assign := []byte(`{"title":"t","goal":"g","scope_of_work":"s","sensitivity":"large","classification_reason":"big but routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named"}`)
	if _, err := ParseAssign(assign); err != nil {
		t.Fatalf("large assign rejected: %v", err)
	}
}

// Review payloads are strict like task/memory payloads: the request
// carries the result under review (a bare ref is not reviewable),
// the verdict binds to one result and round, and repair/reject
// must carry findings.
func TestReviewPayloadShapes(t *testing.T) {
	request := []byte(`{"result_ref":"env-r1","criteria":"tests green","sensitivity":"sensitive","round":1,"result":{"outcome":"done","evidence":"go test ok","open_risks":[],"plan_revision":1}}`)
	parsed, err := ParseReviewRequest(request)
	if err != nil || parsed.ResultRef != "env-r1" || parsed.Round != 1 || parsed.Result.Outcome != "done" {
		t.Fatalf("request = %+v err=%v", parsed, err)
	}
	for name, payload := range map[string][]byte{
		"no result":       []byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"normal","round":1}`),
		"bad sensitivity": []byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"huge","round":1,"result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`),
		"round zero":      []byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"normal","round":0,"result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`),
		"extra field":     []byte(`{"result_ref":"env-r1","criteria":"c","sensitivity":"normal","round":1,"other_verdict":"accept","result":{"outcome":"o","evidence":"e","open_risks":[],"plan_revision":1}}`),
	} {
		if _, err := ParseReviewRequest(payload); err == nil {
			t.Fatalf("%s: request accepted", name)
		}
	}

	verdict := []byte(`{"verdict":"repair","reason":"evidence thin","findings":["no race run"],"result_ref":"env-r1","round":1}`)
	v, err := ParseReviewVerdict(verdict)
	if err != nil || v.Verdict != VerdictRepair || len(v.Findings) != 1 {
		t.Fatalf("verdict = %+v err=%v", v, err)
	}
	for name, payload := range map[string][]byte{
		"unknown verdict":    []byte(`{"verdict":"maybe","reason":"r","findings":[],"result_ref":"env-r1","round":1}`),
		"repair no findings": []byte(`{"verdict":"repair","reason":"r","findings":[],"result_ref":"env-r1","round":1}`),
		"reject no findings": []byte(`{"verdict":"reject","reason":"r","result_ref":"env-r1","round":1}`),
		"no reason":          []byte(`{"verdict":"accept","findings":[],"result_ref":"env-r1","round":1}`),
		"no result ref":      []byte(`{"verdict":"accept","reason":"r","findings":[],"round":1}`),
	} {
		if _, err := ParseReviewVerdict(payload); err == nil {
			t.Fatalf("%s: verdict accepted", name)
		}
	}
	if err := ValidatePayload(protocol.MessageReviewVerdict, verdict); err != nil {
		t.Fatalf("ValidatePayload verdict: %v", err)
	}
	if err := ValidatePayload(protocol.MessageReviewRequest, request); err != nil {
		t.Fatalf("ValidatePayload request: %v", err)
	}
}
