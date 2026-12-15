package store

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/task"
)

// Owner exception close: a pending result whose executor is the
// only reviewer has no structurally eligible quorum, so the owner
// may close it accept/reject with a recorded reason. No round is
// fabricated, the disposition and accepted-result pointer move,
// and the audit carries the full basis.
func TestOwnerExceptionCloseNoRoundNoEligibleReviewers(t *testing.T) {
	for _, decision := range []task.Verdict{task.VerdictAccept, task.VerdictReject} {
		st, _ := openTemp(t)
		seedTeam(t, st)
		// reviewer-a is the only reviewer and the executor:
		// structurally zero eligible reviewers for a quorum of one.
		createTaskSens(t, st, "task-1", "reviewer-a", task.SensitivityNormal)
		runToResult(t, st, "task-1", "reviewer-a", "env-r1", t0)

		updated, detail, err := st.OwnerExceptionClose("task-1", decision,
			"executor is the only reviewer; owner closes it", t0.Add(time.Hour))
		if err != nil {
			t.Fatalf("%s: %v", decision, err)
		}
		if detail.EligibleReviewers != 0 || detail.RequiredReviewers != 1 ||
			detail.Round != 0 || detail.RoundStateBefore != "none" {
			t.Fatalf("%s detail = %+v", decision, detail)
		}
		results, err := st.TaskResults("task-1")
		if err != nil || len(results) != 1 {
			t.Fatalf("%s results = %+v err=%v", decision, results, err)
		}
		rounds, err := st.ReviewRounds("task-1")
		if err != nil || len(rounds) != 0 {
			t.Fatalf("%s fabricated a round: %+v err=%v", decision, rounds, err)
		}
		if decision == task.VerdictAccept {
			if updated.State != TaskAccepted || updated.AcceptedResultEnvelopeID != "env-r1" ||
				results[0].Disposition != ResultAccepted {
				t.Fatalf("accept = %+v disposition %s", updated, results[0].Disposition)
			}
		} else {
			if updated.State != TaskRejected || updated.AcceptedResultEnvelopeID != "" ||
				results[0].Disposition != ResultReviewRejected {
				t.Fatalf("reject = %+v disposition %s", updated, results[0].Disposition)
			}
		}
		entries, err := st.AuditEntries(0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range entries {
			if e.Kind == "review.owner_exception_close" && e.Actor == "owner" &&
				e.Subject == "task-1" &&
				strings.Contains(e.Detail, `"decision":"`+string(decision)+`"`) &&
				strings.Contains(e.Detail, "executor is the only reviewer") &&
				strings.Contains(e.Detail, `"eligible_reviewers":0`) &&
				strings.Contains(e.Detail, `"required_reviewers":1`) &&
				strings.Contains(e.Detail, `"round_state_before":"none"`) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: no owner-exception audit entry in %+v", decision, entries)
		}
		if err := st.VerifyAudit(); err != nil {
			t.Fatal(err)
		}
	}
}

// A structurally available quorum does not accept the exception outright —
// including when the only eligible reviewer is temporarily busy
// with another task: busyness is not a missing quorum.
func TestOwnerExceptionCloseRefusedWhenQuorumAvailable(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, _, err := st.OwnerExceptionClose("task-1", task.VerdictAccept,
		"shortcut", t0.Add(time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "quorum is available") {
		t.Fatalf("quorum-available close err = %v", err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingReview {
		t.Fatalf("refused close moved task: %+v", got)
	}

	// Occupy reviewer-a with running work; the quorum still exists
	// structurally, so the exception still does not accept.
	createTaskSens(t, st, "task-busy", "reviewer-a", task.SensitivityNormal)
	if out, err := st.RecordAccept("task-busy", "reviewer-a", true, "",
		"env-acc-busy", t0); err != nil || !out.Accepted {
		t.Fatalf("busy accept = %+v err=%v", out, err)
	}
	if _, _, err := st.OwnerExceptionClose("task-1", task.VerdictAccept,
		"reviewer is busy", t0.Add(2*time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "quorum is available") {
		t.Fatalf("busy-reviewer close err = %v", err)
	}
}

// Decidable rounds belong to DecideReview: tie-break and
// repair-cap note to the maestro both decline the exception by name.
func TestOwnerExceptionCloseRefusedForDecidableRounds(t *testing.T) {
	// Tie-break: split verdicts on a large task.
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	createTaskSens(t, st, "task-tie", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-tie", "worker-a", "env-rt", t0)
	if _, err := st.OpenReview("task-tie", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	for i, v := range []struct {
		by      string
		verdict task.Verdict
	}{{"reviewer-a", task.VerdictAccept}, {"reviewer-b", task.VerdictReject}} {
		out, err := st.recordTaskEvent("task-tie", v.by,
			"env-v"+string(rune('1'+i)), verdictEvent(v.verdict, "env-rt", 1),
			t0.Add(time.Hour))
		if err != nil || out.Decline != "" {
			t.Fatalf("verdict %s = %+v err=%v", v.by, out, err)
		}
	}
	got, _, _ := st.GetTask("task-tie")
	if got.State != TaskAwaitingTieBreak {
		t.Fatalf("split verdicts state = %+v", got)
	}
	if _, _, err := st.OwnerExceptionClose("task-tie", task.VerdictAccept,
		"owner shortcut", t0.Add(2*time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "review-decide") {
		t.Fatalf("tie-break close err = %v", err)
	}

	// Noted to the maestro: repair cap reached.
	st2, _ := openTemp(t)
	seedTeam(t, st2)
	createTaskSens(t, st2, "task-esc", "worker-a", task.SensitivityNormal)
	runToResult(t, st2, "task-esc", "worker-a", "env-r1", t0)
	at := t0
	for round := 1; round <= 3; round++ {
		if _, err := st2.OpenReview("task-esc", []string{"reviewer-a"}, "maestro", at); err != nil {
			t.Fatal(err)
		}
		out, err := st2.recordTaskEvent("task-esc", "reviewer-a",
			"env-v"+string(rune('0'+round)),
			verdictEvent(task.VerdictRepair, "env-r"+string(rune('0'+round)), round),
			at.Add(time.Hour))
		if err != nil || out.Decline != "" {
			t.Fatalf("repair round %d = %+v err=%v", round, out, err)
		}
		if round <= 2 {
			res, err := st2.RecordResult("task-esc", "worker-a",
				"env-r"+string(rune('1'+round)), at.Add(2*time.Hour))
			if err != nil || res.Disposition != ResultPendingReview {
				t.Fatalf("resubmit %d = %+v err=%v", round, res, err)
			}
		}
		at = at.Add(3 * time.Hour)
	}
	got, _, _ = st2.GetTask("task-esc")
	if got.State != TaskEscalatedOwner {
		t.Fatalf("cap state = %+v", got)
	}
	if _, _, err := st2.OwnerExceptionClose("task-esc", task.VerdictAccept,
		"owner shortcut", at); err == nil ||
		!strings.Contains(err.Error(), "review-decide") {
		t.Fatalf("noted to the maestro close err = %v", err)
	}
}

// An open round carrying a recorded verdict is never overridden,
// and an open round with no verdicts whose quorum later becomes
// structurally impossible is closed by the owner's decision.
func TestOwnerExceptionCloseOpenRoundVerdictRules(t *testing.T) {
	// Recorded verdict: decline.
	st, _ := openTemp(t)
	seedTeam(t, st)
	addReviewer(t, st, "reviewer-b")
	createTaskSens(t, st, "task-1", "worker-a", task.SensitivityLarge)
	runToResult(t, st, "task-1", "worker-a", "env-r1", t0)
	if _, err := st.OpenReview("task-1", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(time.Hour))
	if err != nil || out.Decline != "" {
		t.Fatalf("verdict = %+v err=%v", out, err)
	}
	if _, _, err := st.OwnerExceptionClose("task-1", task.VerdictReject,
		"override the verdict", t0.Add(2*time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "recorded verdict") {
		t.Fatalf("recorded-verdict close err = %v", err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingReview {
		t.Fatalf("refused close moved task: %+v", got)
	}

	// No verdicts, then one seat is revoked: eligible (1) drops
	// below the quorum (2), so the owner closes the open round.
	st2, _ := openTemp(t)
	seedTeam(t, st2)
	addReviewer(t, st2, "reviewer-b")
	createTaskSens(t, st2, "task-2", "worker-a", task.SensitivityLarge)
	runToResult(t, st2, "task-2", "worker-a", "env-r2", t0)
	if _, err := st2.OpenReview("task-2", []string{"reviewer-a", "reviewer-b"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	if err := st2.RevokeMember("reviewer-b", "owner", "left the team", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	updated, detail, err := st2.OwnerExceptionClose("task-2", task.VerdictAccept,
		"second reviewer revoked before any verdict; quorum impossible",
		t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != TaskAccepted || updated.AcceptedResultEnvelopeID != "env-r2" ||
		detail.EligibleReviewers != 1 || detail.RequiredReviewers != 2 ||
		detail.Round != 1 || detail.RoundStateBefore != ReviewOpen {
		t.Fatalf("open-round close = %+v detail %+v", updated, detail)
	}
	rounds, err := st2.ReviewRounds("task-2")
	if err != nil || len(rounds) != 1 || rounds[0].Round.State != ReviewAccepted ||
		rounds[0].Round.DecidedBy != "owner" || rounds[0].Round.Decision != task.VerdictAccept ||
		rounds[0].Round.ClosedAt == nil {
		t.Fatalf("closed round = %+v err=%v", rounds, err)
	}
}

// Reason is mandatory and repair is not an owner exception; both
// decline before touching the task.
func TestOwnerExceptionCloseRequiresReasonAndAcceptRejectOnly(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createTaskSens(t, st, "task-1", "reviewer-a", task.SensitivityNormal)
	runToResult(t, st, "task-1", "reviewer-a", "env-r1", t0)
	if _, _, err := st.OwnerExceptionClose("task-1", task.VerdictAccept,
		"  ", t0.Add(time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "recorded reason") {
		t.Fatalf("reasonless close err = %v", err)
	}
	if _, _, err := st.OwnerExceptionClose("task-1", task.VerdictRepair,
		"send it back", t0.Add(time.Hour)); err == nil ||
		!strings.Contains(err.Error(), "accept or reject") {
		t.Fatalf("repair close err = %v", err)
	}
	got, _, _ := st.GetTask("task-1")
	if got.State != TaskAwaitingReview || got.RepairRounds != 0 {
		t.Fatalf("refused closes moved task: %+v", got)
	}
}
