package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Agent Contract Protocol (ADR-0008): the maestro fills a default
// contract when the caller omits one, the verification gate
// returns an unverified result with a structured code (member
// notified, false commit logged, no review opened), and a
// corrected result passes into review.
func TestDefaultContractAndVerificationGateReturn(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	created, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a",
		task.SideEffectRepeatable))
	if err != nil {
		t.Fatal(err)
	}
	assign, err := task.ParseAssign(created.AssignPayload)
	if err != nil {
		t.Fatal(err)
	}
	if assign.Contract == nil || assign.Contract.ContextHandle != "ctx-task-1" ||
		len(assign.Contract.RequiredEvidence) != 1 ||
		assign.Contract.RequiredEvidence[0] != task.EvidenceExecutionReceipt ||
		len(assign.Contract.FileScope) == 0 || len(assign.Contract.Tools) == 0 ||
		len(assign.Contract.AllowedActions) == 0 ||
		assign.Contract.TimeBudgetSeconds <= 0 {
		t.Fatalf("stored contract = %+v", assign.Contract)
	}

	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-1", protocol.MessageTaskAccept,
		"task-1", []byte(`{"accepted":true,"plan_revision":1}`))
	inboxBefore := f.mailbox.inboxCount("worker-a")

	// Result without handle/evidence: returned, not pending review.
	f.now = t0.Add(10 * time.Minute)
	result := f.submitFrom(t, f.worker, "env-result-1", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done","evidence":"trust me","open_risks":[],"plan_revision":1}`))
	if result.TaskOutcome == nil ||
		result.TaskOutcome.Disposition != store.ResultReturnedUnverified ||
		result.TaskOutcome.ErrorCode != task.ErrCodeContextMismatch {
		t.Fatalf("returned outcome = %+v", result.TaskOutcome)
	}
	got, _, _ := f.st.GetTask("task-1")
	if got.State != store.TaskRunning {
		t.Fatalf("task state = %s, want running after return", got.State)
	}
	// Member notified with the code; false commit logged + alerted.
	if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
		t.Fatalf("worker inbox = %d, want %d (return notice)", n, inboxBefore+1)
	}
	if n, err := f.svc.CountFalseCommits("task-1"); err != nil || n != 1 {
		t.Fatalf("false commits = %d err=%v", n, err)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "task_false_commit" {
			found = true
		}
	}
	if !found {
		t.Fatalf("false-commit alert missing: %+v", alerts)
	}
	// No review round opened for a returned result.
	if rounds, err := f.st.ReviewRounds("task-1"); err != nil || len(rounds) != 0 {
		t.Fatalf("review rounds = %+v err=%v", rounds, err)
	}

	// Corrected result echoing the handle with the required
	// evidence passes into review.
	f.now = t0.Add(12 * time.Minute)
	result = f.submitFrom(t, f.worker, "env-result-2", protocol.MessageTaskResult,
		"task-1", []byte(`{"outcome":"done","evidence":"ran it","open_risks":[],"plan_revision":1,`+
			`"context_handle":"ctx-task-1",`+
			`"verification":[{"kind":"execution_receipt","detail":"audit run, output attached"}]}`))
	if result.TaskOutcome == nil ||
		result.TaskOutcome.Disposition != store.ResultPendingReview {
		t.Fatalf("verified outcome = %+v", result.TaskOutcome)
	}
	got, _, _ = f.st.GetTask("task-1")
	if got.State != store.TaskAwaitingReview {
		t.Fatalf("task state = %s, want awaiting_review", got.State)
	}
}

// Regression (contract-layer review B1): invalid contract fields
// on the real sealed-envelope path — bad checksum, unknown
// evidence kind, malformed context handle, unknown error code —
// must reach the verification gate inside the accept transaction
// and return as returned_unverified (member notified with the
// code, false-commit log row), not be parse-rejected pre-auth in
// inspectLocalPayload with no disposition, notice, or log. An
// honest structured error returns too but is not a false commit:
// excluded from the headline count and alerted under its own kind.
func TestInvalidContractFieldsReturnThroughGateOnEnvelopePath(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a",
		task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-1", protocol.MessageTaskAccept,
		"task-1", []byte(`{"accepted":true,"plan_revision":1}`))

	cases := []struct {
		name    string
		payload string
		code    task.ErrorCode
	}{
		{"invalid sha", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","files":["report.pdf"],` +
			`"verification":[{"kind":"file_checksum","detail":"report.pdf","sha256":"xyz","ref":"report.pdf"},` +
			`{"kind":"execution_receipt","detail":"ran it"}]}`,
			task.ErrCodeInvalidEvidence},
		{"unknown kind", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1",` +
			`"verification":[{"kind":"vibes","detail":"trust me"}]}`,
			task.ErrCodeInvalidEvidence},
		{"empty detail", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1",` +
			`"verification":[{"kind":"execution_receipt","detail":""}]}`,
			task.ErrCodeInvalidEvidence},
		{"checksum ref not in files", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","files":["report.pdf"],` +
			`"verification":[{"kind":"file_checksum","detail":"other.pdf","sha256":"` +
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" +
			`","ref":"other.pdf"},{"kind":"execution_receipt","detail":"ran it"}]}`,
			task.ErrCodeInvalidEvidence},
		{"malformed handle", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"x!",` +
			`"verification":[{"kind":"execution_receipt","detail":"ran it"}]}`,
			task.ErrCodeContextMismatch},
		{"unknown error code", `{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","error":{"code":"whatever","detail":"broke"}}`,
			task.ErrCodeInvalidEvidence},
		{"gate code as error code", `{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","error":{"code":"missing_verification_evidence"}}`,
			task.ErrCodeInvalidEvidence},
	}
	for i, tc := range cases {
		f.now = t0.Add(time.Duration(10+i) * time.Minute)
		inboxBefore := f.mailbox.inboxCount("worker-a")
		result := f.submitFrom(t, f.worker, "env-bad-"+string(rune('a'+i)),
			protocol.MessageTaskResult, "task-1", []byte(tc.payload))
		if result.TaskOutcome == nil ||
			result.TaskOutcome.Disposition != store.ResultReturnedUnverified ||
			result.TaskOutcome.ErrorCode != tc.code {
			t.Fatalf("%s: outcome = %+v, want returned_unverified/%s",
				tc.name, result.TaskOutcome, tc.code)
		}
		if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
			t.Fatalf("%s: worker inbox = %d, want %d (return notice with code)",
				tc.name, n, inboxBefore+1)
		}
		got, _, _ := f.st.GetTask("task-1")
		if got.State != store.TaskRunning {
			t.Fatalf("%s: task state = %s, want running", tc.name, got.State)
		}
	}
	if n, err := f.svc.CountFalseCommits("task-1"); err != nil || n != len(cases) {
		t.Fatalf("false commits = %d err=%v, want %d", n, err, len(cases))
	}
	commits, err := f.svc.FalseCommits("task-1")
	if err != nil || len(commits) != len(cases) {
		t.Fatalf("log rows = %+v err=%v", commits, err)
	}
	for i, tc := range cases {
		if commits[i].Code != tc.code || commits[i].Honest {
			t.Fatalf("log row %d (%s) = %+v, want code %s not honest",
				i, tc.name, commits[i], tc.code)
		}
	}
	if rounds, err := f.st.ReviewRounds("task-1"); err != nil || len(rounds) != 0 {
		t.Fatalf("review rounds = %+v err=%v, want none", rounds, err)
	}

	// Honest structured error: returned and recorded with its
	// code, but not counted or alerted as a false commit.
	f.now = t0.Add(30 * time.Minute)
	inboxBefore := f.mailbox.inboxCount("worker-a")
	result := f.submitFrom(t, f.worker, "env-honest-1",
		protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,`+
			`"context_handle":"ctx-task-1","error":{"code":"execution_failed","detail":"build broke"}}`))
	if result.TaskOutcome == nil ||
		result.TaskOutcome.Disposition != store.ResultReturnedUnverified ||
		result.TaskOutcome.ErrorCode != task.ErrCodeHonestError {
		t.Fatalf("honest outcome = %+v", result.TaskOutcome)
	}
	if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
		t.Fatalf("honest: worker inbox = %d, want %d (return notice)", n, inboxBefore+1)
	}
	if n, err := f.svc.CountFalseCommits("task-1"); err != nil || n != len(cases) {
		t.Fatalf("false commits after honest = %d err=%v, want %d (unchanged)",
			n, err, len(cases))
	}
	if n, err := f.svc.CountHonestErrors("task-1"); err != nil || n != 1 {
		t.Fatalf("honest errors = %d err=%v, want 1", n, err)
	}
	commits, err = f.svc.FalseCommits("task-1")
	if err != nil || len(commits) != len(cases)+1 ||
		!commits[len(commits)-1].Honest ||
		commits[len(commits)-1].Code != task.ErrCodeHonestError {
		t.Fatalf("log after honest = %+v err=%v", commits, err)
	}
	// Alerts dedupe per kind+member while unacknowledged, so
	// the false-commit alert is one standing alert; the honest
	// error raises its own kind and no false-commit alert.
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	falseAlerts, honestAlerts := 0, 0
	for _, alert := range alerts {
		switch alert.Kind {
		case "task_false_commit":
			falseAlerts++
			if strings.Contains(alert.Detail, "env-honest-1") {
				t.Fatalf("honest error alerted as false commit: %s", alert.Detail)
			}
		case "task_honest_error":
			honestAlerts++
		}
	}
	if falseAlerts != 1 || honestAlerts != 1 {
		t.Fatalf("alerts false=%d honest=%d, want 1/1",
			falseAlerts, honestAlerts)
	}
}

// Regression (contract-layer review B1, residual): an invalid
// contract field longer than the 4096-byte audit-detail cap must
// still return through the gate on the sealed-envelope path. The
// gate detail echoes the offending value, so an unbounded echo
// overflowed encodeDetail, rolled back the accept transaction,
// and left no disposition, notice, or false-commit row. The echo
// is truncated instead: each oversized handle/kind/code returns
// as returned_unverified, the member is notified, and the log
// row carries a bounded detail.
func TestOversizedInvalidContractFieldsReturnThroughGate(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a",
		task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-accept-1", protocol.MessageTaskAccept,
		"task-1", []byte(`{"accepted":true,"plan_revision":1}`))

	oversized := func(ch string) string { return strings.Repeat(ch, 5000) }
	cases := []struct {
		name    string
		payload string
		code    task.ErrorCode
		echo    string
	}{
		{"oversized handle", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"` + oversized("h") + `",` +
			`"verification":[{"kind":"execution_receipt","detail":"ran it"}]}`,
			task.ErrCodeContextMismatch, oversized("h")},
		{"oversized kind", `{"outcome":"done","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1",` +
			`"verification":[{"kind":"` + oversized("k") + `","detail":"trust me"}]}`,
			task.ErrCodeInvalidEvidence, oversized("k")},
		{"oversized error code", `{"outcome":"failed","evidence":"e","open_risks":[],"plan_revision":1,` +
			`"context_handle":"ctx-task-1","error":{"code":"` + oversized("c") + `","detail":"broke"}}`,
			task.ErrCodeInvalidEvidence, oversized("c")},
	}
	for i, tc := range cases {
		f.now = t0.Add(time.Duration(10+i) * time.Minute)
		inboxBefore := f.mailbox.inboxCount("worker-a")
		result := f.submitFrom(t, f.worker, "env-huge-"+string(rune('a'+i)),
			protocol.MessageTaskResult, "task-1", []byte(tc.payload))
		if result.TaskOutcome == nil ||
			result.TaskOutcome.Disposition != store.ResultReturnedUnverified ||
			result.TaskOutcome.ErrorCode != tc.code {
			t.Fatalf("%s: outcome = %+v, want returned_unverified/%s",
				tc.name, result.TaskOutcome, tc.code)
		}
		if detail := result.TaskOutcome.ErrorDetail; len(detail) > 512 ||
			strings.Contains(detail, tc.echo) {
			t.Fatalf("%s: gate detail %d bytes echoes the oversized value unbounded",
				tc.name, len(detail))
		}
		if n := f.mailbox.inboxCount("worker-a"); n != inboxBefore+1 {
			t.Fatalf("%s: worker inbox = %d, want %d (return notice with code)",
				tc.name, n, inboxBefore+1)
		}
		got, _, _ := f.st.GetTask("task-1")
		if got.State != store.TaskRunning {
			t.Fatalf("%s: task state = %s, want running", tc.name, got.State)
		}
	}
	if n, err := f.svc.CountFalseCommits("task-1"); err != nil || n != len(cases) {
		t.Fatalf("false commits = %d err=%v, want %d", n, err, len(cases))
	}
	commits, err := f.svc.FalseCommits("task-1")
	if err != nil || len(commits) != len(cases) {
		t.Fatalf("log rows = %+v err=%v", commits, err)
	}
	for i, tc := range cases {
		if commits[i].Code != tc.code || commits[i].Honest ||
			len(commits[i].Detail) > 512 ||
			strings.Contains(commits[i].Detail, tc.echo) {
			t.Fatalf("log row %d (%s) = code %s detail %d bytes, want %s with bounded detail",
				i, tc.name, commits[i].Code, len(commits[i].Detail), tc.code)
		}
	}
	entries, err := f.st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if len(entry.Detail) > 4096 {
			t.Fatalf("audit %s detail %d bytes exceeds the 4096 cap",
				entry.Kind, len(entry.Detail))
		}
	}
}

// Escalate codes (ADR-0008) travel into the TaskEvent and the
// audit record for every owner-gate kind, not dropped at parse.
func TestEscalateCodeCarriedIntoAudit(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a",
		task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-acc", protocol.MessageTaskAccept,
		"task-1", []byte(`{"accepted":true,"plan_revision":1}`))

	res := f.submitFrom(t, f.worker, "env-raise", protocol.MessageEscalate,
		"task-1", []byte(`{"kind":"sensitivity-raise","task_id":"task-1",`+
			`"detail":"touches payments","code":"permission_denied",`+
			`"sensitive_actions":["money"]}`))
	if res.TaskOutcome == nil || res.TaskOutcome.ApprovalID == "" {
		t.Fatalf("raise outcome = %+v", res.TaskOutcome)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx,
		res.TaskOutcome.ApprovalID, true, "owner approved"); err != nil {
		t.Fatal(err)
	}
	res = f.submitFrom(t, f.worker, "env-req", protocol.MessageEscalate,
		"task-1", []byte(`{"kind":"owner-approval","task_id":"task-1",`+
			`"detail":"about to pay","code":"blocker_owner_decision",`+
			`"sensitive_actions":["money"]}`))
	if res.TaskOutcome == nil || res.TaskOutcome.ApprovalID == "" {
		t.Fatalf("approval outcome = %+v", res.TaskOutcome)
	}
	if _, _, err := f.svc.DecideOwnerApproval(ctx,
		res.TaskOutcome.ApprovalID, true, "owner approved"); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-direct", protocol.MessageEscalate,
		"task-1", []byte(`{"kind":"owner-override-direct","task_id":"task-1",`+
			`"action":"escalate","detail":"owner said escalate","code":"blocked"}`))

	entries, err := f.st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"permission_denied": false, "blocker_owner_decision": false,
		"blocked": false,
	}
	for _, entry := range entries {
		for code := range want {
			if strings.Contains(entry.Detail, `"code":"`+code+`"`) {
				want[code] = true
			}
		}
	}
	for code, found := range want {
		if !found {
			t.Fatalf("escalate code %s missing from audit record", code)
		}
	}
}
