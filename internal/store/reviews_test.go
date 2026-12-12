package store

import (
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/task"
)

// addReviewer registers+confirms one more reviewer.
func addReviewer(t *testing.T, st *Store, name string) {
	t.Helper()
	id := mustIdentity(t, name, protocol.RoleReviewer)
	if _, err := st.RegisterMember(id.Public(), "skill-1", nil, "owner", t0); err != nil {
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
		Sensitivity: sens, SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Task ` + id + `"}`), Actor: "maestro",
	}, t0)
	if err != nil {
		t.Fatal(err)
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

// Quorum by sensitivity: normal needs one reviewer, sensitive two;
// opening with the wrong count, a duplicate, the executor, or a
// non-reviewer is refused; one accept of two does not accept.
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
	if err != nil || out.Refusal != "" || out.ReviewState != ReviewOpen {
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
// unassigned member, or a second verdict) is refused and recorded.
func TestReviewSelfReviewRejectedAfterRoleChange(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if err := st.ChangeRole("worker-a", protocol.RoleReviewer, "owner", "owner approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenReview("task-1", []string{"worker-a"}, "maestro", t0); err == nil {
		t.Fatal("executor-turned-reviewer assigned to own work")
	}
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "worker-a", "env-self",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour))
	if err != nil || out.Refusal != "self_review" {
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
	if err != nil || out.Refusal == "" {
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
// escalates to the owner instead of ordering a third round; only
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
				t.Fatalf("cap round = %+v task %+v, want owner escalation at 2 repairs", out, got)
			}
		}
		at = at.Add(3 * time.Hour)
	}
	// Maestro cannot decide an owner escalation; the owner can.
	if _, _, err := st.DecideReview("task-1", task.VerdictAccept, "maestro", "looks fine", at); err == nil {
		t.Fatal("maestro decided an owner escalation")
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
	if err != nil || raised.Sensitivity != task.SensitivitySensitive {
		t.Fatalf("raise = %+v err=%v", raised, err)
	}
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
	if err != nil || out.Refusal != "not_assigned_reviewer" {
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
	if _, err := st.RegisterMember(id.Public(), "skill-1", nil, "owner", t0); err != nil {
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
	// No second seat exists yet: top-up fails, and the seated
	// reviewer's accept still cannot decide.
	if _, err := st.OpenReview("task-1", nil, "maestro", t0.Add(time.Hour)); err == nil {
		t.Fatal("top-up with no second seat succeeded")
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.Refusal != "" || out.ReviewState != ReviewOpen {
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
// that seat ineligible — dispatch/top-up refuses until the seat is
// replaced, and the unconfirmed reviewer's verdict is refused on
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
	// Re-dispatch/top-up refuses while the unconfirmed seat stands.
	if _, err := st.OpenReview("task-1", nil, "maestro", t0.Add(time.Hour)); err == nil {
		t.Fatal("open/top-up succeeded with unconfirmed seat on sensitive round")
	}
	// Their verdict is refused and changes nothing; the seat stays
	// unrecorded, hence replaceable.
	out, err := st.recordTaskEvent("task-1", "reviewer-u", "env-vu",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(2*time.Hour))
	if err != nil || out.Refusal != "unconfirmed_reviewer" {
		t.Fatalf("unconfirmed verdict = %+v err=%v, want refusal unconfirmed_reviewer", out, err)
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
	if err != nil || out.Refusal != "" || out.ReviewState != ReviewOpen {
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
