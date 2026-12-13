package task

import (
	"errors"
	"strings"
	"testing"

	"muse-maestro-bridge/internal/protocol"
)

const validAssign = `{"title":"Fix report","goal":"correct totals","scope_of_work":"read only audit","sensitivity":"normal","classification_reason":"routine audit","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"summary with evidence","assignment_mode":"named"}`

func TestParseAssignStrict(t *testing.T) {
	assign, err := ParseAssign([]byte(validAssign))
	if err != nil {
		t.Fatal(err)
	}
	if assign.Sensitivity != SensitivityNormal || assign.SideEffectClass != SideEffectRepeatable ||
		assign.AssignmentMode != ModeNamed {
		t.Fatalf("assign = %+v", assign)
	}
	bad := []string{
		`{"title":"x"}`, // missing required fields
		strings.Replace(validAssign, `"normal"`, `"urgent"`, 1),
		strings.Replace(validAssign, `"repeatable"`, `"sometimes"`, 1),
		strings.Replace(validAssign, `"named"`, `"broadcast"`, 1),
		strings.Replace(validAssign, `"Fix report"`, `""`, 1),
		validAssign[:len(validAssign)-1] + `,"secret":"nope"}`,
		validAssign + ` {}`,
		strings.Replace(validAssign, `"deliverable":"summary with evidence"`,
			`"deliverable":"summary","deadline":"tomorrow"`, 1),
	}
	for _, payload := range bad {
		if _, err := ParseAssign([]byte(payload)); err == nil {
			t.Fatalf("ParseAssign accepted %s", payload)
		}
	}
	// Deadline is optional but must be RFC3339 when present.
	withDeadline := strings.Replace(validAssign, `"assignment_mode"`,
		`"deadline":"2026-12-20T10:00:00Z","assignment_mode"`, 1)
	if _, err := ParseAssign([]byte(withDeadline)); err != nil {
		t.Fatal(err)
	}
	// Oversize goal is a dump, refused.
	big := strings.Replace(validAssign, "correct totals", strings.Repeat("x", MaxGoalBytes+1), 1)
	if _, err := ParseAssign([]byte(big)); err == nil {
		t.Fatal("ParseAssign accepted oversize goal")
	}
}

func TestParseAcceptProgressResultStrict(t *testing.T) {
	accept, err := ParseAccept([]byte(`{"accepted":true,"plan_revision":1}`))
	if err != nil || !accept.Accepted {
		t.Fatalf("accept = %+v err=%v", accept, err)
	}
	decline, err := ParseAccept([]byte(`{"accepted":false,"reason":"busy with review","plan_revision":1}`))
	if err != nil || decline.Accepted || decline.Reason == "" {
		t.Fatalf("decline = %+v err=%v", decline, err)
	}
	for _, payload := range []string{
		`{}`,                      // accepted missing
		`{"accepted":false}`,      // decline without reason
		`{"accepted":true,"x":1}`, // unknown field
		`{"accepted":"yes"}`,      // wrong type
	} {
		if _, err := ParseAccept([]byte(payload)); err == nil {
			t.Fatalf("ParseAccept accepted %s", payload)
		}
	}

	progress, err := ParseProgress([]byte(`{"state":"running","done":"half","next":"rest","plan_revision":1}`))
	if err != nil || progress.State != "running" {
		t.Fatalf("progress = %+v err=%v", progress, err)
	}
	for _, payload := range []string{
		`{"state":"running","done":"half"}`, // next missing
		`{"state":"","done":"half","next":"rest"}`,
		`{"state":"running","done":"half","next":"rest","extra":true}`,
	} {
		if _, err := ParseProgress([]byte(payload)); err == nil {
			t.Fatalf("ParseProgress accepted %s", payload)
		}
	}

	result, err := ParseResult([]byte(
		`{"outcome":"done","evidence":"tests green","open_risks":[],"cited_insights":["m-1"],"plan_revision":1}`))
	if err != nil || result.Outcome != "done" || len(result.CitedInsights) != 1 {
		t.Fatalf("result = %+v err=%v", result, err)
	}
	for _, payload := range []string{
		`{"outcome":"done","evidence":"x"}`,                     // open_risks missing
		`{"outcome":"","evidence":"x","open_risks":[]}`,         // empty outcome
		`{"outcome":"done","evidence":"","open_risks":[]}`,      // empty evidence
		`{"outcome":"done","evidence":"x","open_risks":"none"}`, // wrong type
		`{"outcome":"done","evidence":"x","open_risks":[],"raw":1}`,
	} {
		if _, err := ParseResult([]byte(payload)); err == nil {
			t.Fatalf("ParseResult accepted %s", payload)
		}
	}
}

func TestValidatePayloadDispatch(t *testing.T) {
	if err := ValidatePayload(protocol.MessageTaskAssign, []byte(validAssign)); err != nil {
		t.Fatal(err)
	}
	err := ValidatePayload(protocol.MessageTaskResult, []byte(`{"outcome":"x"}`))
	if !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("err = %v, want ErrInvalidPayload", err)
	}
	// Other types belong to their own schemas and pass here.
	if err := ValidatePayload(protocol.MessageEscalate, []byte(`anything`)); err != nil {
		t.Fatal(err)
	}
	if !SideEffectNeverAutoRetry.Valid() || SideEffectClass("retry").Valid() {
		t.Fatal("side effect class validation wrong")
	}
}
