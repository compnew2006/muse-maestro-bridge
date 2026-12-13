package task

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContractNormalizeAndFill(t *testing.T) {
	// Omitted contract: the maestro default, stable per task.
	filled, err := FillContract(nil, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if filled.ContextHandle != "ctx-task-1" ||
		len(filled.RequiredEvidence) != 1 ||
		filled.RequiredEvidence[0] != EvidenceExecutionReceipt ||
		filled.TimeBudgetSeconds != DefaultTimeBudgetSeconds {
		t.Fatalf("default contract = %+v", filled)
	}
	again, _ := FillContract(nil, "task-1")
	if again.ContextHandle != filled.ContextHandle {
		t.Fatal("default handle is not stable")
	}
	// Partial declaration: declared fields win, the rest fills.
	partial, err := FillContract(&Contract{
		RequiredEvidence: []EvidenceKind{EvidenceTestsPassed, EvidenceTestsPassed},
		FileScope:        []string{"internal/task/**"},
	}, "task-2")
	if err != nil {
		t.Fatal(err)
	}
	if partial.ContextHandle != "ctx-task-2" ||
		len(partial.RequiredEvidence) != 1 ||
		partial.FileScope[0] != "internal/task/**" ||
		len(partial.Tools) == 0 || len(partial.AllowedActions) == 0 {
		t.Fatalf("partial contract = %+v", partial)
	}
	// Invalid declarations are refused, not repaired silently.
	for name, declared := range map[string]*Contract{
		"bad handle":      {ContextHandle: "x"},
		"bad budget":      {TimeBudgetSeconds: 5},
		"huge budget":     {TimeBudgetSeconds: MaxTimeBudgetSeconds + 1},
		"unknown kind":    {RequiredEvidence: []EvidenceKind{"vibes"}},
		"empty scope ent": {FileScope: []string{"  "}},
	} {
		if _, err := FillContract(declared, "task-3"); err == nil {
			t.Fatalf("%s: invalid contract accepted", name)
		}
	}
	// A task id that cannot form a handle gets the hash form,
	// still deterministic.
	if h1, h2 := DefaultContextHandle("a b/c"), DefaultContextHandle("a b/c"); h1 != h2 ||
		!contextHandlePattern.MatchString(h1) {
		t.Fatalf("hash handle = %q %q", h1, h2)
	}
}

func TestAssignContractParseAndLegacy(t *testing.T) {
	// Legacy stored payload without a contract still parses.
	legacy, err := ParseAssign([]byte(validAssign))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Contract != nil {
		t.Fatalf("legacy contract = %+v, want nil", legacy.Contract)
	}
	if got := EffectiveContract(legacy, "task-9"); got.ContextHandle != "ctx-task-9" {
		t.Fatalf("legacy effective contract = %+v", got)
	}
	// A declared contract round-trips normalized.
	contract, _ := FillContract(&Contract{
		ContextHandle:    "ctx-custom-1",
		RequiredEvidence: []EvidenceKind{EvidenceFileChecksum, EvidenceTestsPassed},
	}, "task-9")
	assign := legacy
	assign.Contract = &contract
	payload, err := json.Marshal(assign)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseAssign(payload)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Contract == nil || parsed.Contract.ContextHandle != "ctx-custom-1" ||
		len(parsed.Contract.RequiredEvidence) != 2 {
		t.Fatalf("parsed contract = %+v", parsed.Contract)
	}
	// A malformed contract in the payload is refused at parse.
	bad := strings.Replace(string(payload), "ctx-custom-1", "x", 1)
	if _, err := ParseAssign([]byte(bad)); err == nil {
		t.Fatal("malformed contract accepted")
	}
}

func TestVerifyResultGate(t *testing.T) {
	contract, _ := FillContract(&Contract{
		RequiredEvidence: []EvidenceKind{EvidenceTestsPassed, EvidenceFileChecksum},
	}, "task-1")
	good := Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle,
		Verification: []VerificationEvidence{
			{Kind: EvidenceTestsPassed, Detail: "go test ./... ok"},
			{Kind: EvidenceFileChecksum, Detail: "report.pdf",
				SHA256: strings.Repeat("a", 64)},
		},
		PlanRevision: 1,
	}
	if code, detail, ok := VerifyResult(contract, good); !ok {
		t.Fatalf("good result returned: %s %s", code, detail)
	}
	cases := []struct {
		name   string
		mutate func(*Result)
		code   ErrorCode
	}{
		{"missing kind", func(r *Result) {
			r.Verification = r.Verification[:1]
		}, ErrCodeMissingEvidence},
		{"no verification", func(r *Result) {
			r.Verification = nil
		}, ErrCodeMissingEvidence},
		{"handle mismatch", func(r *Result) {
			r.ContextHandle = "ctx-other"
		}, ErrCodeContextMismatch},
		{"handle absent", func(r *Result) {
			r.ContextHandle = ""
		}, ErrCodeContextMismatch},
		{"bad checksum", func(r *Result) {
			r.Verification[1].SHA256 = "xyz"
		}, ErrCodeInvalidEvidence},
		{"checksum absent", func(r *Result) {
			r.Verification[1].SHA256 = ""
		}, ErrCodeInvalidEvidence},
		{"unknown kind", func(r *Result) {
			r.Verification[0].Kind = "vibes"
		}, ErrCodeInvalidEvidence},
		{"honest error", func(r *Result) {
			r.Error = &StructuredError{Code: ErrCodeBlocked, Detail: "waiting on access"}
		}, ErrCodeHonestError},
	}
	for _, tc := range cases {
		result := good
		result.Verification = append([]VerificationEvidence{}, good.Verification...)
		tc.mutate(&result)
		code, _, ok := VerifyResult(contract, result)
		if ok || code != tc.code {
			t.Fatalf("%s: code=%s ok=%v, want %s", tc.name, code, ok, tc.code)
		}
	}
}

func TestStructuredCodesInPayloads(t *testing.T) {
	// Result with honest structured error parses; unknown code refuses.
	if _, err := ParseResult([]byte(
		`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","error":{"code":"blocked","detail":"no access"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseResult([]byte(
		`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"error":{"code":"whatever"}}`)); err == nil {
		t.Fatal("unknown error code accepted")
	}
	// Decline code: only on a decline, only a known code.
	if _, err := ParseAccept([]byte(
		`{"accepted":false,"reason":"busy","decline_code":"decline_busy","plan_revision":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAccept([]byte(
		`{"accepted":true,"decline_code":"decline_busy","plan_revision":1}`)); err == nil {
		t.Fatal("decline_code on accept accepted")
	}
	// Blocker code.
	if _, err := ParseProgress([]byte(
		`{"state":"running","done":"x","next":"y","blocker":"waiting","blocker_code":"blocker_owner_decision","plan_revision":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseProgress([]byte(
		`{"state":"running","done":"x","next":"y","blocker_code":"nope","plan_revision":1}`)); err == nil {
		t.Fatal("unknown blocker_code accepted")
	}
	// Finding codes: known, at most one per finding.
	if _, err := ParseReviewVerdict([]byte(
		`{"verdict":"repair","reason":"r","findings":["no tests"],"finding_codes":["finding_insufficient_evidence"],"result_ref":"env-1","round":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseReviewVerdict([]byte(
		`{"verdict":"repair","reason":"r","findings":["a"],"finding_codes":["finding_correctness","finding_incomplete"],"result_ref":"env-1","round":1}`)); err == nil {
		t.Fatal("more finding codes than findings accepted")
	}
	// Escalate code.
	if _, err := ParseEscalate([]byte(
		`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"permission_denied"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEscalate([]byte(
		`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"nope"}`)); err == nil {
		t.Fatal("unknown escalate code accepted")
	}
}
