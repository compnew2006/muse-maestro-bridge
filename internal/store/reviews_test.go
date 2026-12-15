package store

import (
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// addReviewer registers+confirms one more reviewer.
func addReviewer(t *testing.T, st *Store, name string) {
	t.Helper()
	id := mustIdentity(t, name, protocol.RoleReviewer)
	if _, err := st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint(name, id.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
}

func createTaskSens(t *testing.T, st *Store, id, member string, sens task.Sensitivity) Task {
	t.Helper()
	created, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: member,
		Sensitivity: sens, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Task ` + id + `"}`), Actor: "maestro",
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if created.OwnerApprovalState == task.OwnerApprovalPending {
		_, approved, err := st.DecideOwnerApproval(created.OwnerApprovalID, true,
			"owner", "approved for review test", t0)
		if err != nil {
			t.Fatal(err)
		}
		created = approved
	}
	return created
}

// runToResult accepts and submits a result, leaving awaiting_review.
func runToResult(t *testing.T, st *Store, id, member, resultEnv string, at time.Time) {
	t.Helper()
	if out, err := st.RecordAccept(id, member, true, "", "env-acc-"+id, at); err != nil || !out.Accepted {
		t.Fatalf("accept = %+v err=%v", out, err)
	}
	if out, err := st.RecordResult(id, member, resultEnv, at.Add(time.Minute)); err != nil ||
		out.Disposition != ResultPendingReview {
		t.Fatalf("result = %+v err=%v", out, err)
	}
}

func verdictEvent(v task.Verdict, ref string, round int) TaskEvent {
	return TaskEvent{Kind: "verdict", Verdict: v, ResultRef: ref, Round: round}
}

// approveGate approves a task's pending owner gate (Task 9) so
// review behavior can proceed.
func approveGate(t *testing.T, st *Store, id string, at time.Time) Task {
	t.Helper()
	got, _, err := st.GetTask(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.OwnerApprovalState != task.OwnerApprovalPending {
		return got
	}
	_, approved, err := st.DecideOwnerApproval(got.OwnerApprovalID, true,
		"owner", "approved", at)
	if err != nil {
		t.Fatal(err)
	}
	return approved
}

// Quorum by sensitivity: normal needs one reviewer, sensitive two;
// opening with the wrong count, a duplicate, the executor, or a
// non-reviewer is not accepted; one accept of two does not accept.
func TestReviewQuorumBySensitivity(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")

	createTaskSens(t, st, "task-n", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-n", "worker-a", "env-rn", t0)
	if _, err := st.OpenReview("task-n", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err == nil {
		t.Fatal("normal task opened with two reviewers")
	}
	detail, err := st.OpenReview("task-n", []string{"reviewer-a"}, "maestro", t0)
	if err != nil || detail.Round.Required != 1 || len(detail.Assignments) != 1 {
		t.Fatalf("normal round = %+v err=%v", detail, err)
	}
	// Idempotent re-open returns the same round, no second assignment.
	again, err := st.OpenReview("task-n", []string{"reviewer-a"}, "maestro", t0)
	if err != nil || again.Round.ID != detail.Round.ID || len(again.Assignments) != 1 {
		t.Fatalf("reopen = %+v err=%v", again, err)
	}

	createTaskSens(t, st, "task-s", "worker-a", task.SensitivitySensitive)
	runToResult(t, st, "task-s", "worker-a", "env-rs", t0)
	if _, err := st.OpenReview("task-s", []string{"reviewer-a"}, "maestro", t0); err == nil {
		t.Fatal("sensitive task opened with one reviewer")
	}
	if _, err := st.OpenReview("task-s", []string{"reviewer-a", "reviewer-a"}, "maestro", t0); err == nil {
		t.Fatal("sensitive task opened with the same reviewer twice")
	}
	if _, err := st.OpenReview("task-s", []string{"reviewer-a", "worker-a"}, "maestro", t0); err == nil {
		t.Fatal("executor assigned to review own work")
	}
	detail, err = st.OpenReview("task-s", []string{"reviewer-a", "reviewer-b"}, "maestro", t0)
	if err != nil || detail.Round.Required != 2 {
		t.Fatalf("sensitive round = %+v err=%v", detail, err)
	}
	out, err := st.recordTaskEvent("task-s", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-rs", 1), t0.Add(time.Hour))
	if err != nil || out.Decline != "" || out.ReviewState != ReviewOpen {
		t.Fatalf("first verdict = %+v err=%v", out, err)
	}
	got, _, _ := st.GetTask("task-s")
	if got.State != TaskAwaitingReview {
		t.Fatalf("one of two accepts accepted the task: %+v", got)
	}
	out, err = st.recordTaskEvent("task-s", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-rs", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("second verdict = %+v err=%v", out, err)
	}
	got, _, _ = st.GetTask("task-s")
	if got.State != TaskAccepted || got.AcceptedResultEnvelopeID != "env-rs" {
		t.Fatalf("task after quorum accept = %+v", got)
	}
}

// No self-review, even after a role change: the executor turned
// reviewer cannot be assigned, and a verdict from them (or from an
// unassigned member, or a second verdict) is not accepted and recorded.
func TestReviewSelfReviewRejectedAfterRoleChange(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	changeRoleApproved(t, st, "worker-a", protocol.RoleReviewer, "owner approved")
	if _, err := st.OpenReview("task-1", []string{"worker-a"}, "maestro", t0); err == nil {
		t.Fatal("executor-turned-reviewer assigned to own work")
	}
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-self",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour))
	if err != nil || out.Decline != "self_review" {
		t.Fatalf("self verdict = %+v err=%v", out, err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictRepair, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewRepair {
		t.Fatalf("repair verdict = %+v err=%v", out, err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskRepair || got.RepairRounds != 1 {
		t.Fatalf("task after repair = %+v", got)
	}
	// A second verdict for the closed round changes nothing.
	out, err = st.recordTaskEvent("task-1", "reviewer-a", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(3*time.Hour))
	if err != nil || out.Decline == "" {
		t.Fatalf("verdict after close = %+v err=%v", out, err)
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskRepair {
		t.Fatalf("closed-round verdict moved task: %+v", got)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Repair cap: two repair rounds, then the next repair outcome
// raises it to the owner instead of ordering a third round; only
// an owner decision moves it from there.
func TestReviewRepairCapEscalatesToOwner(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	at := t0
	for round := 1; round <= 3; round++ {
		if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", at); err != nil {
			t.Fatal(err)
		}
		out, err := st.recordTaskEvent("task-1", "reviewer-a",
			"env-v"+string(rune('0'+round)),
			verdictEvent(task.VerdictRepair, "env-r"+string(rune('0'+round)), round),
			at.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		got, _, _ := st.GetTask("task-1")
		if round <= 2 {
			if out.ReviewState != ReviewRepair || got.State != TaskRepair || got.RepairRounds != round {
				t.Fatalf("round %d = %+v task %+v", round, out, got)
			}
			// Executor repairs and resubmits from the repair state.
			res, err := st.RecordResult("task-1", "worker-a",
				"env-r"+string(rune('1'+round)), at.Add(2*time.Hour))
			if err != nil || res.Disposition != ResultPendingReview {
				t.Fatalf("repair resubmit round %d = %+v err=%v", round, res, err)
			}
		} else {
			if out.ReviewState != ReviewEscalatedOwner || got.State != TaskEscalatedOwner ||
				got.RepairRounds != 2 {
				t.Fatalf("cap round = %+v task %+v, want owner note to the maestro at 2 repairs", out, got)
			}
		}
		at = at.Add(3 * time.Hour)
	}
	// Maestro cannot decide an owner note to the maestro; the owner can.
	if _, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro", "looks fine", at); err == nil {
		t.Fatal("maestro decided an owner note to the maestro")
	}
	decided, _, err := st.DecideReview("task-1", task.VerdictAccept, "owner", "owner accepts", at)
	if err != nil || decided.State != TaskAccepted || decided.AcceptedResultEnvelopeID != "env-r3" {
		t.Fatalf("owner decision = %+v err=%v", decided, err)
	}
}

// Split verdicts go to maestro tie-break; the maestro may accept,
// reject, or return for repair (counted against the cap).
func TestReviewTieBreakByMaestro(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictRepair, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewTieBreak {
		t.Fatalf("split verdict = %+v err=%v", out, err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingTieBreak {
		t.Fatalf("task = %+v, want awaiting tie-break", got)
	}
	decided, _, err := st.DecideReview("task-1", task.VerdictRepair, "maestro", "reviewer-b is right", t0.Add(3*time.Hour))
	if err != nil || decided.State != TaskRepair || decided.RepairRounds != 1 {
		t.Fatalf("tie-break repair = %+v err=%v", decided, err)
	}
}

// Raising sensitivity mid-review widens the quorum: a normal task
// with one reviewer assigned needs a second before it can accept.
func TestRaiseSensitivityWidensQuorum(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	raised, err := st.RaiseSensitivity("task-1", "reviewer-a", "touches payments", t0.Add(time.Hour))
	if err != nil || raised.Sensitivity != task.SensitivitySensitive ||
		raised.State != TaskAwaitingOwnerApproval || raised.PausedFrom != TaskAwaitingReview {
		t.Fatalf("raise = %+v err=%v, want gated awaiting_review", raised, err)
	}
	approveGate(t, st, "task-1", t0.Add(time.Hour))
	detail, err := st.OpenReview("task-1", []string{"reviewer-b"}, "maestro", t0.Add(time.Hour))
	if err != nil || detail.Round.Required != 2 || len(detail.Assignments) != 2 {
		t.Fatalf("topped-up round = %+v err=%v", detail, err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State == TaskAccepted {
		t.Fatal("accepted on one verdict after sensitivity raise")
	}
}

// A seat whose reviewer vanishes or is revoked before recording
// can be replaced by the maestro with a recorded reason; a seat
// with a recorded verdict cannot. A reviewer occupied by their
// own running task is not eligible for a seat.
func TestReviewSeatReplacementAndBusyReviewer(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addReviewer(t, st, "reviewer-c")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivitySensitive)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	detail, err := st.ReplaceReviewer("task-1", "reviewer-b", "reviewer-c", "maestro", "reviewer-b vanished", t0.Add(time.Hour))
	if err != nil || len(detail.Assignments) != 2 {
		t.Fatalf("replace = %+v err=%v", detail, err)
	}
	for _, seat := range detail.Assignments {
		if seat.Reviewer == "reviewer-b" {
			t.Fatal("replaced seat still seated")
		}
	}
	// The replaced reviewer's verdict is now unassigned; the new
	// seat's verdict records.
	out, err := st.recordTaskEvent("task-1", "reviewer-b", "env-vb",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.Decline != "not_assigned_reviewer" {
		t.Fatalf("replaced verdict = %+v err=%v", out, err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-c", "env-vc",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceReviewer("task-1", "reviewer-c", "reviewer-b", "maestro", "swap back", t0.Add(3*time.Hour)); err == nil {
		t.Fatal("seat with recorded verdict replaced")
	}
	// Busy reviewer: reviewer-a runs their own task, so a new
	// sensitive round cannot seat them.
	createTaskSens(t, st, "task-2", "reviewer-a", task.SensitivityNormal)
	if out, err := st.RecordAccept("task-2", "reviewer-a", true, "", "env-acc2", t0); err != nil || !out.Accepted {
		t.Fatalf("reviewer accept own task = %+v err=%v", out, err)
	}
	eligible, err := st.EligibleReviewers("task-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range eligible {
		if name == "reviewer-a" {
			t.Fatal("busy reviewer listed eligible")
		}
	}
}

// addUnconfirmedReviewer registers a reviewer whose fingerprint the
// owner has not confirmed: eligible for normal/large seats, never
// for sensitive ones.
func addUnconfirmedReviewer(t *testing.T, st *Store, name string) {
	t.Helper()
	id := mustIdentity(t, name, protocol.RoleReviewer)
	if _, err := st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
}

// Regression (PR #12 review): raising sensitivity widens an open
// round inside the raise transaction itself. With no second seat
// available, the lone reviewer's verdict must not decide the round
// before the widened quorum is seated and recorded.
func TestRaiseSensitivityWidensOpenRoundWithoutSecondSeat(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st) // reviewer-a is the only reviewer
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RaiseSensitivity("task-1", "reviewer-a", "touches payments", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The round itself is already widened, before any top-up.
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 {
		t.Fatalf("rounds = %+v err=%v", rounds, err)
	}
	if rounds[0].Round.Required != 2 || rounds[0].Round.Sensitivity != task.SensitivitySensitive ||
		len(rounds[0].Assignments) != 1 {
		t.Fatalf("round after raise = %+v, want required=2 sensitive with 1 seat", rounds[0])
	}
	approveGate(t, st, "task-1", t0.Add(time.Hour))
	// No second seat exists yet: top-up fails, and the seated
	// reviewer's accept still cannot decide.
	if _, err := st.OpenReview("task-1", nil, "maestro", t0.Add(time.Hour)); err == nil {
		t.Fatal("top-up with no second seat succeeded")
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.Decline != "" || out.ReviewState != ReviewOpen {
		t.Fatalf("lone verdict after raise = %+v err=%v, want recorded, round open", out, err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingReview {
		t.Fatalf("task decided on one verdict after raise: %+v", got)
	}
	// Once a second confirmed seat exists and records, quorum decides.
	addReviewer(t, st, "reviewer-b")
	if _, err := st.OpenReview("task-1", []string{"reviewer-b"}, "maestro", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(4*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("second verdict = %+v err=%v", out, err)
	}
}

// Regression (PR #12 review): a large round may seat an
// unconfirmed-fingerprint reviewer; raising to sensitive makes
// that seat ineligible — dispatch/top-up does not accept until the seat is
// replaced, and the unconfirmed reviewer's verdict is not accepted on
// record instead of counting toward a sensitive decision.
func TestRaiseSensitivityLargeUnconfirmedSeatRefusedAndReplaced(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addUnconfirmedReviewer(t, st, "reviewer-u")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-u"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 || rounds[0].Round.Sensitivity != task.SensitivitySensitive ||
		rounds[0].Round.Required != 2 {
		t.Fatalf("round after large->sensitive raise = %+v err=%v", rounds, err)
	}
	approveGate(t, st, "task-1", t0.Add(time.Hour))
	// Re-dispatch/top-up does not accept while the unconfirmed seat stands.
	if _, err := st.OpenReview("task-1", nil, "maestro", t0.Add(time.Hour)); err == nil {
		t.Fatal("open/top-up succeeded with unconfirmed seat on sensitive round")
	}
	// Their verdict is not accepted and changes nothing; the seat stays
	// unrecorded, hence replaceable.
	out, err := st.recordTaskEvent("task-1", "reviewer-u", "env-vu",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.Decline != "unconfirmed_reviewer" {
		t.Fatalf("unconfirmed verdict = %+v err=%v, want decline unconfirmed_reviewer", out, err)
	}
	if _, err := st.ReplaceReviewer("task-1", "reviewer-u", "reviewer-b", "maestro",
		"unconfirmed fingerprint after sensitivity raise", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(5*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("replacement verdict = %+v err=%v", out, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Regression (PR #12 review), recorded-seat half of large->sensitive:
// a verdict the unconfirmed reviewer recorded while the task was
// still large must not count toward the sensitive decision. The
// raise invalidates it on record (audited), leaving the seat
// replaceable, so the round still needs two confirmed verdicts.
func TestRaiseSensitivityInvalidatesUnconfirmedRecordedVerdict(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addUnconfirmedReviewer(t, st, "reviewer-u")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-u"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-u", "env-vu",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour))
	if err != nil || out.Decline != "" || out.ReviewState != ReviewOpen {
		t.Fatalf("large verdict = %+v err=%v", out, err)
	}
	if _, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 {
		t.Fatalf("rounds = %+v err=%v", rounds, err)
	}
	for _, seat := range rounds[0].Assignments {
		if seat.Reviewer == "reviewer-u" && seat.Verdict != "" {
			t.Fatalf("unconfirmed verdict survived raise: %+v", seat)
		}
	}
	approveGate(t, st, "task-1", t0.Add(2*time.Hour))
	// The confirmed seat alone still cannot decide.
	out, err = st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(3*time.Hour))
	if err != nil || out.ReviewState != ReviewOpen {
		t.Fatalf("confirmed verdict = %+v err=%v, want round still open", out, err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingReview {
		t.Fatalf("task decided with invalidated verdict counted: %+v", got)
	}
	if _, err := st.ReplaceReviewer("task-1", "reviewer-u", "reviewer-b", "maestro",
		"unconfirmed fingerprint after sensitivity raise", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(5*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("replacement verdict = %+v err=%v", out, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Regression (PR #12 re-review): raising sensitivity while a large
// round sits in tie_break must handle the undecided round inside
// the raise transaction — the round turns sensitive, the
// unconfirmed seat's recorded verdict is invalidated on record,
// and the round reopens so the seat can be replaced. No decision
// (maestro tie-break included) may accept on the unconfirmed
// verdict; acceptance needs two confirmed verdicts.
func TestRaiseSensitivityDuringTieBreakReopensRound(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addUnconfirmedReviewer(t, st, "reviewer-u")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-u"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-u", "env-vu",
		verdictEvent(task.VerdictRepair, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewTieBreak {
		t.Fatalf("split verdict = %+v err=%v, want tie_break", out, err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingTieBreak {
		t.Fatalf("task = %+v, want awaiting tie-break", got)
	}
	raised, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if raised.Sensitivity != task.SensitivitySensitive ||
		raised.State != TaskAwaitingOwnerApproval || raised.PausedFrom != TaskAwaitingReview {
		t.Fatalf("raised task = %+v, want sensitive gated from awaiting_review (round reopened)", raised)
	}
	approveGate(t, st, "task-1", t0.Add(3*time.Hour))
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 {
		t.Fatalf("rounds = %+v err=%v", rounds, err)
	}
	round := rounds[0].Round
	if round.State != ReviewOpen || round.Sensitivity != task.SensitivitySensitive ||
		round.Required != 2 || round.Decision != "" || round.DecidedBy != "" {
		t.Fatalf("round after raise in tie_break = %+v, want open sensitive required=2 undecided", round)
	}
	for _, seat := range rounds[0].Assignments {
		switch seat.Reviewer {
		case "reviewer-a":
			if seat.Verdict != task.VerdictAccept {
				t.Fatalf("confirmed verdict lost in raise: %+v", seat)
			}
		case "reviewer-u":
			if seat.Verdict != "" {
				t.Fatalf("unconfirmed verdict survived raise in tie_break: %+v", seat)
			}
		}
	}
	// No tie-break decision can accept now: the round is open and
	// only one confirmed verdict stands.
	if _, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro",
		"accept anyway", t0.Add(4*time.Hour)); err == nil {
		t.Fatal("maestro decided a reopened sensitive round on one confirmed verdict")
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskAwaitingReview {
		t.Fatalf("task decided after raise in tie_break: %+v", got)
	}
	// The invalidated seat is replaceable; the replacement's
	// confirmed verdict completes the two-confirmed quorum.
	if _, err := st.ReplaceReviewer("task-1", "reviewer-u", "reviewer-b", "maestro",
		"unconfirmed fingerprint after sensitivity raise", t0.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(6*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("replacement verdict = %+v err=%v, want accepted on two confirmed", out, err)
	}
	got, _, _ = st.GetTask("task-1")
	if got.State != TaskAccepted || got.AcceptedResultEnvelopeID != "env-r1" {
		t.Fatalf("task after two confirmed verdicts = %+v", got)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Regression (PR #12 re-review), guard half: a sensitive tie_break
// round that still carries a recorded unconfirmed verdict (a raise
// persisted before this fix, simulated by writing the task's
// sensitivity directly) must not be decided at all — DecideReview
// does not accept. Re-raising then reconciles the round the same way:
// invalidate, reopen, replace, two confirmed verdicts.
func TestDecideReviewRefusesSensitiveTieBreakWithUnconfirmedVerdict(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addUnconfirmedReviewer(t, st, "reviewer-u")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-u"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-u", "env-vu",
		verdictEvent(task.VerdictRepair, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewTieBreak {
		t.Fatalf("split verdict = %+v err=%v, want tie_break", out, err)
	}
	// Simulate the pre-fix record: the raise landed on the task
	// only, leaving the tie_break round large with the unconfirmed
	// verdict recorded.
	if _, err := st.db.Exec(`UPDATE tasks SET sensitivity = ? WHERE task_id = ?`,
		string(task.SensitivitySensitive), "task-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro",
		"accept anyway", t0.Add(3*time.Hour)); err == nil {
		t.Fatal("maestro decided a sensitive tie_break carrying an unconfirmed verdict")
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingTieBreak {
		t.Fatalf("refused decision moved task: %+v", got)
	}
	// Re-raise reconciles the undecided round: invalidate the
	// unconfirmed verdict and reopen for a confirmed replacement.
	if _, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 || rounds[0].Round.State != ReviewOpen ||
		rounds[0].Round.Sensitivity != task.SensitivitySensitive {
		t.Fatalf("round after re-raise = %+v err=%v, want open sensitive", rounds, err)
	}
	approveGate(t, st, "task-1", t0.Add(4*time.Hour))
	if _, err := st.ReplaceReviewer("task-1", "reviewer-u", "reviewer-b", "maestro",
		"unconfirmed fingerprint after sensitivity raise", t0.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err = st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(6*time.Hour))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("replacement verdict = %+v err=%v, want accepted on two confirmed", out, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Raising sensitivity during a tie_break whose seats are all
// confirmed must not reopen the round: the two confirmed verdicts
// already meet the sensitive quorum, only the round's recorded
// sensitivity moves, and the maestro can still break the tie.
// (Reopening here would deadlock — both seats already recorded.)
func TestRaiseSensitivityDuringTieBreakAllConfirmedStaysDecidable(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-b", "env-v2",
		verdictEvent(task.VerdictRepair, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.ReviewState != ReviewTieBreak {
		t.Fatalf("split verdict = %+v err=%v, want tie_break", out, err)
	}
	raised, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", t0.Add(3*time.Hour))
	if err != nil || raised.State != TaskAwaitingOwnerApproval ||
		raised.PausedFrom != TaskAwaitingTieBreak {
		t.Fatalf("raised task = %+v err=%v, want gated from awaiting tie-break", raised, err)
	}
	approveGate(t, st, "task-1", t0.Add(3*time.Hour))
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 || rounds[0].Round.State != ReviewTieBreak ||
		rounds[0].Round.Sensitivity != task.SensitivitySensitive {
		t.Fatalf("round after raise = %+v err=%v, want tie_break sensitive", rounds, err)
	}
	decided, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro",
		"reviewer-a is right", t0.Add(4*time.Hour))
	if err != nil || decided.State != TaskAccepted {
		t.Fatalf("tie-break decision = %+v err=%v", decided, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// The same undecided-round handling covers a repair-cap owner
// note to the maestro carrying an unconfirmed verdict: the raise reopens
// it instead of letting the owner decision ride on that verdict,
// and the round completes on confirmed verdicts (split again →
// tie-break → maestro decision).
func TestRaiseSensitivityDuringOwnerEscalateReopensRound(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	addUnconfirmedReviewer(t, st, "reviewer-u")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	at := t0
	for round := 1; round <= 3; round++ {
		ref := "env-r" + string(rune('0'+round))
		if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-u"}, "maestro", at); err != nil {
			t.Fatal(err)
		}
		for _, seat := range []string{"reviewer-a", "reviewer-u"} {
			out, err := st.recordTaskEvent("task-1", seat,
				"env-v"+string(rune('0'+round))+"-"+seat,
				verdictEvent(task.VerdictRepair, ref, round), at.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if seat == "reviewer-u" {
				want := ReviewRepair
				if round == 3 {
					want = ReviewEscalatedOwner
				}
				if out.ReviewState != want {
					t.Fatalf("round %d = %+v, want %s", round, out, want)
				}
			}
		}
		if round < 3 {
			res, err := st.RecordResult("task-1", "worker-a",
				"env-r"+string(rune('1'+round)), at.Add(2*time.Hour))
			if err != nil || res.Disposition != ResultPendingReview {
				t.Fatalf("repair resubmit round %d = %+v err=%v", round, res, err)
			}
		}
		at = at.Add(3 * time.Hour)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskEscalatedOwner {
		t.Fatalf("task = %+v, want noted to the maestro to owner", got)
	}
	raised, err := st.RaiseSensitivity("task-1", "reviewer-a", "now sensitive", at)
	if err != nil || raised.State != TaskAwaitingOwnerApproval ||
		raised.PausedFrom != TaskAwaitingReview {
		t.Fatalf("raised task = %+v err=%v, want gated reopened awaiting_review", raised, err)
	}
	approveGate(t, st, "task-1", at)
	if _, _, err := st.DecideReview("task-1", task.VerdictAccept, "owner",
		"accept anyway", at.Add(time.Hour)); err == nil {
		t.Fatal("owner decided a reopened sensitive round")
	}
	if _, err := st.ReplaceReviewer("task-1", "reviewer-u", "reviewer-b", "maestro",
		"unconfirmed fingerprint after sensitivity raise", at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// reviewer-a's confirmed repair stands; reviewer-b accepts:
	// split on two confirmed verdicts → tie-break, maestro decides.
	out, err := st.recordTaskEvent("task-1", "reviewer-b", "env-vb",
		verdictEvent(task.VerdictAccept, "env-r3", 3), at.Add(3*time.Hour))
	if err != nil || out.ReviewState != ReviewTieBreak {
		t.Fatalf("replacement verdict = %+v err=%v, want tie_break on confirmed verdicts", out, err)
	}
	decided, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro",
		"reviewer-b is right", at.Add(4*time.Hour))
	if err != nil || decided.State != TaskAccepted {
		t.Fatalf("tie-break decision = %+v err=%v", decided, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}
