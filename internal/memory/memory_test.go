package memory

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
)

var now = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func TestAskValidAndStrict(t *testing.T) {
	ask, err := ParseAsk([]byte(`{"question":"what was decided?","why_needed":"task-1 brief","task_id":"task-1"}`))
	if err != nil || ask.Question == "" || ask.TaskID != "task-1" {
		t.Fatalf("ask=%+v err=%v", ask, err)
	}
	for name, payload := range map[string]string{
		"missing why":    `{"question":"q"}`,
		"empty question": `{"question":" ","why_needed":"w"}`,
		"unknown field":  `{"question":"q","why_needed":"w","raw_pool":"everything"}`,
		"trailing":       `{"question":"q","why_needed":"w"} {}`,
		"oversize":       `{"question":"` + strings.Repeat("x", MaxQuestionBytes+1) + `","why_needed":"w"}`,
	} {
		if _, err := ParseAsk([]byte(payload)); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
}

func TestAnswerStructuredNoRawRecord(t *testing.T) {
	good := `{"ask_id":"ask-1","answer":"scoped summary","source":"memory 2026-12-10 note","date":"2026-12-10","confidence":"high","scope":"pairwise"}`
	ans, err := ParseAnswer([]byte(good), protocol.ScopePairwise, now)
	if err != nil || ans.Confidence != ConfidenceHigh || ans.Scope != protocol.ScopePairwise {
		t.Fatalf("ans=%+v err=%v", ans, err)
	}
	for name, payload := range map[string]string{
		"raw record field": `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise","raw_record":"full transcript"}`,
		"records field":    `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise","records":[]}`,
		"missing source":   `{"ask_id":"a","answer":"x","date":"2026-12-10","confidence":"high","scope":"pairwise"}`,
		"missing date":     `{"ask_id":"a","answer":"x","source":"s","confidence":"high","scope":"pairwise"}`,
		"bad date":         `{"ask_id":"a","answer":"x","source":"s","date":"10/12/2026","confidence":"high","scope":"pairwise"}`,
		"future date":      `{"ask_id":"a","answer":"x","source":"s","date":"2027-01-01","confidence":"high","scope":"pairwise"}`,
		"bad confidence":   `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"certain","scope":"pairwise"}`,
		"missing ask_id":   `{"answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise"}`,
		"oversize answer":  `{"ask_id":"a","answer":"` + strings.Repeat("x", MaxAnswerBytes+1) + `","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise"}`,
		"scope mismatch":   `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"subteam","subteam":["worker-a"]}`,
		"subteam unnamed":  `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"subteam"}`,
	} {
		scope := protocol.ScopePairwise
		if name == "subteam unnamed" {
			scope = protocol.ScopeSubteam
		}
		if _, err := ParseAnswer([]byte(payload), scope, now); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	// Subteam answer naming its members is valid.
	sub := `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"low","scope":"subteam","subteam":["worker-a","reviewer-b"]}`
	if _, err := ParseAnswer([]byte(sub), protocol.ScopeSubteam, now); err != nil {
		t.Fatalf("subteam answer: %v", err)
	}
	// Pairwise answer must not smuggle a subteam list widening it.
	wide := `{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"low","scope":"pairwise","subteam":["worker-c"]}`
	if _, err := ParseAnswer([]byte(wide), protocol.ScopePairwise, now); err == nil {
		t.Fatal("pairwise answer with subteam list accepted")
	}
}

func TestRefuseGenericReasonOnly(t *testing.T) {
	ref, err := ParseRefuse([]byte(`{"ask_id":"ask-1","reason":"sensitive"}`))
	if err != nil || ref.Reason != RefuseSensitive {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	for name, payload := range map[string]string{
		"free text leak": `{"ask_id":"a","reason":"the salary figure is sensitive"}`,
		"detail field":   `{"ask_id":"a","reason":"sensitive","detail":"because of X"}`,
		"missing ask_id": `{"reason":"unknown"}`,
	} {
		if _, err := ParseRefuse([]byte(payload)); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	for _, reason := range []RefuseReason{RefuseSensitive, RefuseOutOfScope, RefuseUnknown, RefuseOwnerExcluded} {
		if !reason.Valid() {
			t.Errorf("reason %q should be valid", reason)
		}
	}
}

func TestScopeVisibilityThirdMemberInvisible(t *testing.T) {
	// pairwise: asker + answerer only; a third member cannot view.
	if !CanView(protocol.ScopePairwise, "worker-b", "worker-a", "worker-a", nil) {
		t.Error("asker cannot view pairwise answer")
	}
	if !CanView(protocol.ScopePairwise, "worker-b", "worker-a", "worker-b", nil) {
		t.Error("answerer cannot view pairwise answer")
	}
	if CanView(protocol.ScopePairwise, "worker-b", "worker-a", "worker-c", nil) {
		t.Error("third member can view pairwise answer")
	}
	// private: asker only, not even citable by the answerer onward.
	if CanView(protocol.ScopePrivate, "worker-b", "worker-a", "worker-b", nil) {
		t.Error("private answer visible beyond asker")
	}
	if !CanView(protocol.ScopePrivate, "worker-b", "worker-a", "worker-a", nil) {
		t.Error("asker cannot view private answer")
	}
	// subteam: named members plus the pair, nobody else.
	team := []string{"reviewer-b"}
	if !CanView(protocol.ScopeSubteam, "worker-b", "worker-a", "reviewer-b", team) {
		t.Error("named subteam member cannot view")
	}
	if CanView(protocol.ScopeSubteam, "worker-b", "worker-a", "worker-c", team) {
		t.Error("unnamed member can view subteam answer")
	}
	if CanView("everyone", "worker-b", "worker-a", "worker-a", nil) {
		t.Error("unknown scope grants view")
	}
}

func TestValidatePayloadDispatch(t *testing.T) {
	if err := ValidatePayload(protocol.MessageMemoryAsk, protocol.ScopePairwise,
		[]byte(`{"question":"q","why_needed":"w"}`), now); err != nil {
		t.Fatalf("ask: %v", err)
	}
	if err := ValidatePayload(protocol.MessageMemoryAnswer, protocol.ScopePairwise,
		[]byte(`{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"medium","scope":"pairwise"}`), now); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if err := ValidatePayload(protocol.MessageMemoryRefuse, protocol.ScopePairwise,
		[]byte(`{"ask_id":"a","reason":"out_of_scope"}`), now); err != nil {
		t.Fatalf("refuse: %v", err)
	}
	// Non-memory types are not this package's schema (Task 7/8 own them).
	if err := ValidatePayload(protocol.MessageTaskResult, protocol.ScopePairwise,
		[]byte(`{"outcome":"done"}`), now); err != nil {
		t.Fatalf("non-memory payload rejected: %v", err)
	}
}

func TestCitedInsightsExtraction(t *testing.T) {
	ids, present, err := CitedInsights([]byte(`{"outcome":"done","cited_insights":["ans-1","ans-2","ans-1"]}`))
	if err != nil || !present || len(ids) != 2 || ids[0] != "ans-1" {
		t.Fatalf("ids=%v present=%v err=%v", ids, present, err)
	}
	if _, present, err := CitedInsights([]byte(`{"outcome":"done"}`)); err != nil || present {
		t.Fatalf("absent: present=%v err=%v", present, err)
	}
	if _, _, err := CitedInsights([]byte(`{"cited_insights":"ans-1"}`)); err == nil {
		t.Fatal("malformed cited_insights accepted")
	}
	if _, _, err := CitedInsights([]byte(`not json`)); err == nil {
		t.Fatal("non-JSON payload accepted")
	}
	many := make([]string, MaxCitedInsights+1)
	for i := range many {
		many[i] = "ans"
	}
	payload, _ := json.Marshal(map[string]any{"cited_insights": many})
	if _, _, err := CitedInsights(payload); err == nil {
		t.Fatal("oversize citation list accepted")
	}
}

func TestTraceKinds(t *testing.T) {
	for _, typ := range []protocol.MessageType{
		protocol.MessageMemoryAsk, protocol.MessageMemoryAnswer, protocol.MessageMemoryRefuse,
		protocol.MessageTaskAssign, protocol.MessageTaskResult,
		protocol.MessageReviewRequest, protocol.MessageReviewVerdict,
	} {
		if !IsTraceType(typ) {
			t.Errorf("%s should leave a collaboration trace", typ)
		}
	}
	for _, typ := range []protocol.MessageType{
		protocol.MessageHeartbeat, protocol.MessageMemberAnnounce, protocol.MessageTaskProgress,
	} {
		if IsTraceType(typ) {
			t.Errorf("%s should not leave a collaboration trace", typ)
		}
	}
}
