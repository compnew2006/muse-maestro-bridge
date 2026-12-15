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
	// Invalid declarations are not accepted, not repaired silently.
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
	// A malformed contract in the payload is not accepted at parse.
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

// Gate detail stays bounded whatever the member sent: an
// invalid handle/kind/code longer than the 4096-byte audit cap
// is echoed truncated (prefix + true length), and an honest
// error's free-text detail is capped too, so the return can
// always be logged, audited, and notified instead of rolling
// back the accept transaction.
func TestVerifyResultDetailBoundedForOversizedValues(t *testing.T) {
	contract, _ := FillContract(nil, "task-1")
	oversized := strings.Repeat("x", 5000)
	cases := []struct {
		name   string
		result Result
		code   ErrorCode
	}{
		{"oversized handle", Result{ContextHandle: oversized,
			Verification: []VerificationEvidence{
				{Kind: EvidenceExecutionReceipt, Detail: "ran"}}},
			ErrCodeContextMismatch},
		{"oversized kind", Result{ContextHandle: contract.ContextHandle,
			Verification: []VerificationEvidence{
				{Kind: EvidenceKind(oversized), Detail: "trust"}}},
			ErrCodeInvalidEvidence},
		{"oversized error code", Result{ContextHandle: contract.ContextHandle,
			Error: &StructuredError{Code: ErrorCode(oversized), Detail: "broke"}},
			ErrCodeInvalidEvidence},
		// Escape-heavy honest detail: 1000 bytes of "<" would
		// JSON-escape to 6000 in the audit record uncapped.
		{"honest escape-heavy detail", Result{
			ContextHandle: contract.ContextHandle,
			Error: &StructuredError{Code: ErrCodeExecutionFailed,
				Detail: strings.Repeat("<", MaxReasonBytes)}},
			ErrCodeHonestError},
	}
	for _, tc := range cases {
		code, detail, ok := VerifyResult(contract, tc.result)
		if ok || code != tc.code {
			t.Fatalf("%s: code=%s ok=%v, want %s", tc.name, code, ok, tc.code)
		}
		if len(detail) > MaxGateDetailBytes ||
			strings.Contains(detail, oversized) {
			t.Fatalf("%s: detail %d bytes, want <= %d without the oversized value",
				tc.name, len(detail), MaxGateDetailBytes)
		}
	}
	// The truncated echo still diagnoses: prefix and true length.
	_, detail, _ := VerifyResult(contract, cases[0].result)
	if !strings.Contains(detail, "5000 bytes total, truncated") {
		t.Fatalf("handle detail %q lacks truncation marker", detail)
	}
}

func TestStructuredCodesInPayloads(t *testing.T) {
	// Result with honest structured error parses; unknown code does not accept.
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
	// Note to the maestro code.
	if _, err := ParseEscalate([]byte(
		`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"permission_denied"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEscalate([]byte(
		`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"nope"}`)); err == nil {
		t.Fatal("unknown maestro-note code accepted")
	}
}

// Code categories are enforced per field: a code borrowed from
// another category is malformed, blocker_code requires blocker
// text, and finding_codes never ride an accept verdict.
func TestErrorCodeCategoriesPerField(t *testing.T) {
	bad := []struct {
		name  string
		parse func() error
	}{
		{"decline_code blocker code", func() error {
			_, err := ParseAccept([]byte(
				`{"accepted":false,"reason":"busy","decline_code":"blocker_access","plan_revision":1}`))
			return err
		}},
		{"decline_code gate code", func() error {
			_, err := ParseAccept([]byte(
				`{"accepted":false,"reason":"busy","decline_code":"honest_error_reported","plan_revision":1}`))
			return err
		}},
		{"blocker_code decline code", func() error {
			_, err := ParseProgress([]byte(
				`{"state":"running","done":"x","next":"y","blocker":"waiting","blocker_code":"decline_busy","plan_revision":1}`))
			return err
		}},
		{"blocker_code without blocker text", func() error {
			_, err := ParseProgress([]byte(
				`{"state":"running","done":"x","next":"y","blocker_code":"blocker_access","plan_revision":1}`))
			return err
		}},
		{"blocker_code blank blocker text", func() error {
			_, err := ParseProgress([]byte(
				`{"state":"running","done":"x","next":"y","blocker":"  ","blocker_code":"blocker_access","plan_revision":1}`))
			return err
		}},
		{"finding code wrong category", func() error {
			_, err := ParseReviewVerdict([]byte(
				`{"verdict":"repair","reason":"r","findings":["x"],"finding_codes":["blocked"],"result_ref":"env-1","round":1}`))
			return err
		}},
		{"finding_codes on accept", func() error {
			_, err := ParseReviewVerdict([]byte(
				`{"verdict":"accept","reason":"r","findings":["x"],"finding_codes":["finding_incomplete"],"result_ref":"env-1","round":1}`))
			return err
		}},
		{"result error gate code", func() error {
			_, err := ParseResult([]byte(
				`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
					`"error":{"code":"missing_verification_evidence"}}`))
			return err
		}},
		{"result error finding code", func() error {
			_, err := ParseResult([]byte(
				`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
					`"error":{"code":"finding_correctness"}}`))
			return err
		}},
		{"note to the maestro gate code", func() error {
			_, err := ParseEscalate([]byte(
				`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"context_handle_mismatch"}`))
			return err
		}},
		{"note to the maestro decline code", func() error {
			_, err := ParseEscalate([]byte(
				`{"kind":"sensitivity-raise","task_id":"task-1","detail":"d","code":"decline_busy"}`))
			return err
		}},
		{"note to the maestro finding code", func() error {
			_, err := ParseEscalate([]byte(
				`{"kind":"owner-approval","task_id":"task-1","detail":"d","code":"finding_safety","sensitive_actions":["money"]}`))
			return err
		}},
	}
	for _, tc := range bad {
		if err := tc.parse(); err == nil {
			t.Fatalf("%s: wrong-category code accepted", tc.name)
		}
	}
	// Right categories still parse, including a blocker code in
	// a note to the maestro and a result-error code in a note to the maestro.
	if _, err := ParseEscalate([]byte(
		`{"kind":"owner-approval","task_id":"task-1","detail":"d","code":"blocker_owner_decision","sensitive_actions":["money"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseReviewVerdict([]byte(
		`{"verdict":"accept","reason":"r","findings":[],"result_ref":"env-1","round":1}`)); err != nil {
		t.Fatal(err)
	}
}

// The maestro envelope path parses a result's contract fields
// leniently so the gate judges them; strict ParseResult (sender
// side) still does not accept them, and non-contract malformation is
// strict on both paths.
func TestParseResultForGateDefersContractFields(t *testing.T) {
	invalid := []string{
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"x!","verification":[{"kind":"execution_receipt","detail":"ran"}]}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"vibes","detail":"trust"}]}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"file_checksum","detail":"f","sha256":"xyz"}]}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"execution_receipt","detail":""}]}`,
		`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,"error":{"code":"whatever"}}`,
		`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,"error":{"code":"honest_error_reported"}}`,
		// executed_effects shape (ADR-0009 phase 4) defers to the
		// gate the same way: duplicates and non-positive ids are
		// contract_violation there, not a silent parse rejection.
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"execution_receipt","detail":"ran"}],"executed_effects":[3,3]}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"execution_receipt","detail":"ran"}],"executed_effects":[0]}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-1","verification":[{"kind":"execution_receipt","detail":"ran"}],"executed_effects":[-2]}`,
	}
	for _, payload := range invalid {
		if _, err := ParseResult([]byte(payload)); err == nil {
			t.Fatalf("strict ParseResult accepted %s", payload)
		}
		if _, err := ParseResultForGate([]byte(payload)); err != nil {
			t.Fatalf("ParseResultForGate refused %s: %v", payload, err)
		}
	}
	// Strict elsewhere on the gate path too.
	for _, payload := range []string{
		`{"outcome":"","evidence":"e","open_risks":[],"plan_revision":1,"context_handle":"x!"}`,
		`{"outcome":"done","evidence":"e","plan_revision":1}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":0}`,
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"bogus":true}`,
	} {
		if _, err := ParseResultForGate([]byte(payload)); err == nil {
			t.Fatalf("ParseResultForGate accepted malformed %s", payload)
		}
	}
}

// executed_effects is additive: absent parses as no claim (legacy
// results unchanged), present carries the claimed effect-log ids.
func TestParseResultExecutedEffects(t *testing.T) {
	legacy, err := ParseResult([]byte(
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1}`))
	if err != nil || legacy.ExecutedEffects != nil {
		t.Fatalf("legacy result = %+v err=%v", legacy, err)
	}
	claimed, err := ParseResult([]byte(
		`{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,"executed_effects":[3,7]}`))
	if err != nil || len(claimed.ExecutedEffects) != 2 ||
		claimed.ExecutedEffects[0] != 3 || claimed.ExecutedEffects[1] != 7 {
		t.Fatalf("claimed result = %+v err=%v", claimed, err)
	}
	// Shape carries no length cap: the gate bounds claim length
	// by max(MaxExecutedEffects, confirmed count), so a correct
	// claim on a huge log stays submittable (store gate tests).
	big := make([]int64, MaxExecutedEffects+1)
	for i := range big {
		big[i] = int64(i + 1)
	}
	if err := ValidateExecutedEffects(big); err != nil {
		t.Fatalf("long well-formed claim refused at shape: %v", err)
	}
}

// file_checksum evidence binds to the result: with files named,
// ref must match one of them; without files, the legacy shape
// still passes (nothing mechanical to bind against).
func TestVerifyResultChecksumRefBinding(t *testing.T) {
	contract, _ := FillContract(&Contract{
		RequiredEvidence: []EvidenceKind{EvidenceFileChecksum},
	}, "task-1")
	base := Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
		Files: []string{"report.pdf"},
		Verification: []VerificationEvidence{
			{Kind: EvidenceFileChecksum, Detail: "report.pdf",
				SHA256: strings.Repeat("a", 64), Ref: "report.pdf"}},
	}
	if code, detail, ok := VerifyResult(contract, base); !ok {
		t.Fatalf("bound checksum returned: %s %s", code, detail)
	}
	for name, mutate := range map[string]func(*Result){
		"ref mismatch": func(r *Result) { r.Verification[0].Ref = "other.pdf" },
		"ref absent":   func(r *Result) { r.Verification[0].Ref = "" },
	} {
		result := base
		result.Verification = append([]VerificationEvidence{}, base.Verification...)
		mutate(&result)
		if code, _, ok := VerifyResult(contract, result); ok ||
			code != ErrCodeInvalidEvidence {
			t.Fatalf("%s: code=%s ok=%v, want invalid evidence", name, code, ok)
		}
	}
	legacy := base
	legacy.Files = nil
	legacy.Verification = append([]VerificationEvidence{}, base.Verification...)
	legacy.Verification[0].Ref = ""
	if code, detail, ok := VerifyResult(contract, legacy); !ok {
		t.Fatalf("legacy no-files checksum returned: %s %s", code, detail)
	}
}

// Over-cap verification lists are gate-judged invalid evidence,
// not a parse rejection on the envelope path.
func TestVerifyResultVerificationCap(t *testing.T) {
	contract, _ := FillContract(nil, "task-1")
	result := Result{
		Outcome: "done", Evidence: "e", OpenRisks: []string{},
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
	}
	for i := 0; i < MaxContractListEntries+1; i++ {
		result.Verification = append(result.Verification,
			VerificationEvidence{Kind: EvidenceExecutionReceipt, Detail: "ran"})
	}
	if code, _, ok := VerifyResult(contract, result); ok ||
		code != ErrCodeInvalidEvidence {
		t.Fatalf("over-cap verification: code=%s ok=%v", code, ok)
	}
}

// ADR-0009 phase 1: allowed_effects closed vocabulary, default,
// legacy compatibility, and sensitive-effect classification.
func TestAllowedEffects(t *testing.T) {
	for _, effect := range []EffectType{
		EffectExternalSend, EffectExternalPublish, EffectSpend,
		EffectDeleteOverwrite, EffectSettingsChange, EffectDisclose,
		EffectInternalWrite, EffectReadOnly,
	} {
		if !effect.Valid() {
			t.Fatalf("%q should be valid", effect)
		}
	}
	if EffectType("teleport").Valid() || EffectType("").Valid() {
		t.Fatal("unknown effect accepted as valid")
	}
	if EffectReadOnly.Sensitive() || EffectInternalWrite.Sensitive() {
		t.Fatal("read_only/internal_write must not be sensitive")
	}
	for _, effect := range []EffectType{
		EffectExternalSend, EffectExternalPublish, EffectSpend,
		EffectDeleteOverwrite, EffectSettingsChange, EffectDisclose,
	} {
		if !effect.Sensitive() {
			t.Fatalf("%q should be sensitive", effect)
		}
	}
	// Default contract: read_only + internal_write only.
	def, err := FillContract(nil, "task-eff")
	if err != nil {
		t.Fatal(err)
	}
	if len(def.AllowedEffects) != 2 || def.HasSensitiveEffect() {
		t.Fatalf("default effects = %v", def.AllowedEffects)
	}
	// Declared effects win, deduplicated and sorted.
	declared, err := FillContract(&Contract{
		AllowedEffects: []EffectType{EffectSpend, EffectReadOnly, EffectSpend},
	}, "task-eff")
	if err != nil {
		t.Fatal(err)
	}
	if len(declared.AllowedEffects) != 2 ||
		declared.AllowedEffects[0] != EffectReadOnly ||
		declared.AllowedEffects[1] != EffectSpend ||
		!declared.HasSensitiveEffect() {
		t.Fatalf("declared effects = %v", declared.AllowedEffects)
	}
	// Unknown and explicit-empty declarations are not accepted.
	if _, err := FillContract(&Contract{
		AllowedEffects: []EffectType{"teleport"},
	}, "task-eff"); err == nil {
		t.Fatal("unknown allowed effect accepted")
	}
	if _, err := FillContract(&Contract{
		AllowedEffects: []EffectType{},
	}, "task-eff"); err == nil {
		t.Fatal("explicit empty allowed_effects accepted")
	}
	// Legacy contract JSON without the field parses and
	// normalizes to the default effects.
	var legacy Contract
	if err := json.Unmarshal([]byte(`{"context_handle":"ctx-legacy-1","file_scope":["scope_of_work"],"tools":["read"],"time_budget_seconds":3600,"allowed_actions":["read"],"required_evidence":["execution_receipt"]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	normalized, err := legacy.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if len(normalized.AllowedEffects) != 2 || normalized.HasSensitiveEffect() {
		t.Fatalf("legacy normalized effects = %v", normalized.AllowedEffects)
	}
}

// A contract declaring a sensitive effect makes the assign
// sensitive at parse, so the owner gate state must agree.
func TestAssignSensitiveEffectForcesSensitive(t *testing.T) {
	contract, _ := FillContract(&Contract{
		AllowedEffects: []EffectType{EffectExternalSend, EffectReadOnly},
	}, "task-eff2")
	assign, err := ParseAssign([]byte(validAssign))
	if err != nil {
		t.Fatal(err)
	}
	assign.Contract = &contract
	// Declared normal + not_required with a sensitive effect:
	// not accepted, because the effective classification is sensitive
	// and the gate state disagrees.
	payload, _ := json.Marshal(assign)
	if _, err := ParseAssign(payload); err == nil {
		t.Fatal("sensitive-effect assign with not_required gate accepted")
	}
	assign.Sensitivity = SensitivitySensitive
	assign.OwnerApproval = OwnerApprovalPending
	payload, _ = json.Marshal(assign)
	parsed, err := ParseAssign(payload)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Sensitivity != SensitivitySensitive ||
		!parsed.Contract.HasSensitiveEffect() {
		t.Fatalf("parsed = %+v contract=%+v", parsed, parsed.Contract)
	}
}
