package store

import (
	"errors"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

func createNamed(t *testing.T, st *Store, id, member string, class task.SideEffectClass) Task {
	t.Helper()
	created, err := st.CreateTask(CreateTaskParams{
		ID: id, Title: "Task " + id, Mode: task.ModeNamed, Assignee: member,
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: class,
		AssignPayload: []byte(`{"title":"Task ` + id + `"}`), Actor: "maestro",
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func TestTaskLifecycleNamedAcceptProgressResultAccepted(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	created := createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if created.State != TaskAssigned || created.Attempt != 1 || created.Assignee != "worker-a" {
		t.Fatalf("created = %+v", created)
	}
	// Progress/result before accept are not accepted, recorded, no transition.
	out, err := st.RecordProgress("task-1", "worker-a", "env-p0", t0.Add(time.Minute))
	if err != nil || out.Recorded || out.Decline == "" {
		t.Fatalf("early progress = %+v err=%v", out, err)
	}
	// Accept from a non-assignee is not accepted.
	acc, err := st.RecordAccept("task-1", "reviewer-a", true, "", "env-a0", t0.Add(time.Minute))
	if err != nil || acc.Accepted || acc.Decline != "not_assignee" {
		t.Fatalf("foreign accept = %+v err=%v", acc, err)
	}
	acc, err = st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0.Add(2*time.Minute))
	if err != nil || !acc.Accepted || acc.Task.State != TaskRunning {
		t.Fatalf("accept = %+v err=%v", acc, err)
	}
	prog, err := st.RecordProgress("task-1", "worker-a", "env-p1", t0.Add(10*time.Minute))
	if err != nil || !prog.Recorded || prog.Task.LastProgressAt == nil {
		t.Fatalf("progress = %+v err=%v", prog, err)
	}
	res, err := st.RecordResult("task-1", "worker-a", "env-r1", t0.Add(20*time.Minute))
	if err != nil || res.Disposition != ResultPendingReview || res.Task.State != TaskAwaitingReview {
		t.Fatalf("result = %+v err=%v", res, err)
	}
	// A second result while awaiting review is late: logged, never substituted.
	late, err := st.RecordResult("task-1", "worker-a", "env-r2", t0.Add(21*time.Minute))
	if err != nil || late.Disposition != ResultLate || late.Task.ResultEnvelopeID != "env-r1" {
		t.Fatalf("late = %+v err=%v", late, err)
	}
	// Review acceptance (Task 8): no direct acceptance path — only
	// a completed review round wins a result.
	if _, err := st.RecordAcceptedResult("task-1", "env-r1", "maestro", t0.Add(22*time.Minute)); err == nil {
		t.Fatal("direct acceptance went around the review quorum")
	}
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0.Add(22*time.Minute)); err != nil {
		t.Fatal(err)
	}
	verdictOut, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(23*time.Minute))
	if err != nil || verdictOut.ReviewState != ReviewAccepted {
		t.Fatalf("verdict = %+v err=%v", verdictOut, err)
	}
	done, _, _ := st.GetTask("task-1")
	if done.State != TaskAccepted || done.AcceptedResultEnvelopeID != "env-r1" {
		t.Fatalf("accepted = %+v", done)
	}
	// Idempotent re-record of the same winner; a different winner not accepted.
	if _, err := st.RecordAcceptedResult("task-1", "env-r1", "maestro", t0.Add(24*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAcceptedResult("task-1", "env-r2", "maestro", t0.Add(24*time.Minute)); err == nil {
		t.Fatal("second accepted result substituted the first")
	}
	// Result after acceptance: late, logged, state untouched.
	after, err := st.RecordResult("task-1", "worker-a", "env-r3", t0.Add(25*time.Minute))
	if err != nil || after.Disposition != ResultLate || after.Task.State != TaskAccepted {
		t.Fatalf("after = %+v err=%v", after, err)
	}
	records, err := st.TaskResults("task-1")
	if err != nil || len(records) != 3 {
		t.Fatalf("records = %+v err=%v", records, err)
	}
	if records[0].Disposition != ResultAccepted || records[1].Disposition != ResultLate {
		t.Fatalf("dispositions = %+v", records)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskOneRunningPerMemberAndDecline(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	// Second accept while one is running: answered with a clear note, task stays assigned.
	acc, err := st.RecordAccept("task-2", "worker-a", true, "", "env-a2", t0.Add(time.Minute))
	if err != nil || acc.Accepted || acc.Decline != "member_busy" || acc.Task.State != TaskAssigned {
		t.Fatalf("busy accept = %+v err=%v", acc, err)
	}
	// Declining frees the assignment back to the maestro.
	acc, err = st.RecordAccept("task-2", "worker-a", false, "cannot now", "env-a3", t0.Add(2*time.Minute))
	if err != nil || acc.Accepted || acc.Task.State != TaskAwaitingAssignment || acc.Task.Assignee != "" {
		t.Fatalf("decline = %+v err=%v", acc, err)
	}
	// Maestro reassigns the declined task to the reviewer.
	reassigned, err := st.ReassignTask("task-2", "reviewer-a", "maestro", "worker declined", t0.Add(3*time.Minute))
	if err != nil || reassigned.State != TaskAssigned || reassigned.Assignee != "reviewer-a" || reassigned.Attempt != 2 {
		t.Fatalf("reassigned = %+v err=%v", reassigned, err)
	}
}

func TestTaskAvailableQueueCandidatesAndExclusions(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	created, err := st.CreateTask(CreateTaskParams{
		ID: "task-avail", Title: "Any worker", Mode: task.ModeAvailable,
		Candidates:  []string{"worker-a", "reviewer-a"},
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Any worker"}`), Actor: "maestro",
	}, t0)
	if err != nil || created.State != TaskAvailable || created.Attempt != 0 {
		t.Fatalf("created = %+v err=%v", created, err)
	}
	// Nobody seen recently: no candidate.
	members, err := st.AvailableMembers(created, t0.Add(time.Hour), 15*time.Minute)
	if err != nil || len(members) != 0 {
		t.Fatalf("stale members = %v err=%v", members, err)
	}
	if err := st.TouchMember("worker-a", "", nil, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	members, err = st.AvailableMembers(created, t0.Add(time.Hour), 15*time.Minute)
	if err != nil || len(members) != 1 || members[0] != "worker-a" {
		t.Fatalf("members = %v err=%v", members, err)
	}
	// Dispatch = reassign from available; decline returns it to the
	// queue excluding the decliner.
	if _, err := st.ReassignTask("task-avail", "worker-a", "maestro", "dispatch", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	acc, err := st.RecordAccept("task-avail", "worker-a", false, "no", "env-d1", t0.Add(time.Hour))
	if err != nil || acc.Task.State != TaskAvailable {
		t.Fatalf("decline to queue = %+v err=%v", acc, err)
	}
	if err := st.TouchMember("reviewer-a", "", nil, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.GetTask("task-avail")
	if err != nil {
		t.Fatal(err)
	}
	members, err = st.AvailableMembers(got, t0.Add(time.Hour), 15*time.Minute)
	if err != nil || len(members) != 1 || members[0] != "reviewer-a" {
		t.Fatalf("after decline members = %v err=%v", members, err)
	}
}

func TestTaskStuckDefinitionAndEscalateBeforeReassign(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	// Running tasks cannot be reassigned before stuck note to the maestro.
	if _, err := st.ReassignTask("task-1", "reviewer-a", "maestro", "impatient", t0.Add(time.Minute)); !errors.Is(err, ErrTaskTransition) {
		t.Fatalf("reassign running err = %v", err)
	}
	acceptTimeout, progressTimeout, heartbeatTimeout := 15*time.Minute, 30*time.Minute, 10*time.Minute
	// Progress stale but heartbeat fresh and within 2x: not stuck yet.
	if err := st.TouchMember("worker-a", "", nil, t0.Add(40*time.Minute)); err != nil {
		t.Fatal(err)
	}
	candidates, err := st.StuckCandidates(t0.Add(40*time.Minute), acceptTimeout, progressTimeout, heartbeatTimeout)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("candidates = %+v err=%v", candidates, err)
	}
	// Heartbeat also stale: stuck by heartbeat+progress.
	candidates, err = st.StuckCandidates(t0.Add(51*time.Minute), acceptTimeout, progressTimeout, heartbeatTimeout)
	if err != nil || len(candidates) != 1 || candidates[0].Reason != "heartbeat_and_progress_timeout" {
		t.Fatalf("candidates = %+v err=%v", candidates, err)
	}
	stuck, changed, err := st.MarkStuck("task-1", candidates[0].Reason, t0.Add(51*time.Minute))
	if err != nil || !changed || stuck.State != TaskStuck {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	// Progress from the assignee proves life: back to running.
	prog, err := st.RecordProgress("task-1", "worker-a", "env-p9", t0.Add(52*time.Minute))
	if err != nil || !prog.Recorded || prog.Task.State != TaskRunning {
		t.Fatalf("revive progress = %+v err=%v", prog, err)
	}
	// Alive but silent past 2x progress timeout: stuck by progress alone.
	if err := st.TouchMember("worker-a", "", nil, t0.Add(120*time.Minute)); err != nil {
		t.Fatal(err)
	}
	candidates, err = st.StuckCandidates(t0.Add(120*time.Minute), acceptTimeout, progressTimeout, heartbeatTimeout)
	if err != nil || len(candidates) != 1 || candidates[0].Reason != "progress_timeout" {
		t.Fatalf("silent candidates = %+v err=%v", candidates, err)
	}
	if _, _, err := st.MarkStuck("task-1", candidates[0].Reason, t0.Add(120*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Now reassignment is allowed; the old assignee's late result is
	// logged and does not substitute.
	if _, err := st.ReassignTask("task-1", "reviewer-a", "maestro", "stuck, noted to the maestro", t0.Add(121*time.Minute)); err != nil {
		t.Fatal(err)
	}
	late, err := st.RecordResult("task-1", "worker-a", "env-late", t0.Add(122*time.Minute))
	if err != nil || late.Disposition != ResultLate || late.Task.Assignee != "reviewer-a" {
		t.Fatalf("old assignee result = %+v err=%v", late, err)
	}
	// Assigned-but-never-accepted also goes stuck by accept timeout.
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	candidates, err = st.StuckCandidates(t0.Add(200*time.Minute), acceptTimeout, progressTimeout, heartbeatTimeout)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range candidates {
		if c.Task.ID == "task-2" && c.Reason == "accept_timeout" {
			found = true
		}
	}
	if !found {
		t.Fatalf("accept timeout candidate missing: %+v", candidates)
	}
}

func TestTaskNeverAutoRetryBlocksReassignUntilOutcomeResolved(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-pay", "worker-a", task.SideEffectNeverAutoRetry)
	if _, err := st.RecordAccept("task-pay", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	// Member disappears mid-flight: stuck becomes outcome_unknown,
	// not a plain stuck that could be reassigned.
	stuck, changed, err := st.MarkStuck("task-pay", "heartbeat_and_progress_timeout", t0.Add(time.Hour))
	if err != nil || !changed || stuck.State != TaskOutcomeUnknown {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	if _, err := st.ReassignTask("task-pay", "reviewer-a", "maestro", "retry", t0.Add(time.Hour)); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("reassign outcome_unknown err = %v", err)
	}
	if _, err := st.ResumeTask("task-pay", "maestro", "resume", t0.Add(time.Hour)); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("resume outcome_unknown err = %v", err)
	}
	if _, err := st.CancelTask("task-pay", "maestro", "cancel", t0.Add(time.Hour)); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("cancel outcome_unknown err = %v", err)
	}
	// Resolution requires actor + reason; did_not_happen frees reassignment.
	if _, err := st.ResolveOutcome("task-pay", OutcomeDidNotHappen, "maestro", "", t0.Add(time.Hour)); err == nil {
		t.Fatal("resolve without reason accepted")
	}
	resolved, err := st.ResolveOutcome("task-pay", OutcomeDidNotHappen, "maestro",
		"checked with provider: no charge", t0.Add(2*time.Hour))
	if err != nil || resolved.State != TaskAwaitingOwnerApproval ||
		resolved.PausedFrom != TaskAwaitingAssignment || resolved.Assignee != "" {
		t.Fatalf("resolved = %+v err=%v, want gated awaiting assignment", resolved, err)
	}
	// Fate resolution is not retry authorization.
	if _, err := st.ReassignTask("task-pay", "reviewer-a", "maestro", "safe now", t0.Add(2*time.Hour)); err == nil {
		t.Fatal("reassigned before owner retry approval")
	}
	if _, _, err := st.DecideOwnerApproval(resolved.OwnerApprovalID, true,
		"owner", "retry approved", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReassignTask("task-pay", "reviewer-a", "maestro", "safe now", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// A late result from the original assignee resolves the unknown
	// outcome by evidence: it becomes the pending-review result.
	createNamed(t, st, "task-send", "worker-a", task.SideEffectNeverAutoRetry)
	// worker-a is free (task-pay moved), accept and vanish again.
	if _, err := st.RecordAccept("task-send", "worker-a", true, "", "env-a2", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.MarkStuck("task-send", "heartbeat_and_progress_timeout", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	res, err := st.RecordResult("task-send", "worker-a", "env-r9", t0.Add(5*time.Hour))
	if err != nil || res.Disposition != ResultPendingReview || res.Task.State != TaskAwaitingReview {
		t.Fatalf("evidence result = %+v err=%v", res, err)
	}

	// happened resolution is terminal and recorded.
	createNamed(t, st, "task-del", "reviewer-a", task.SideEffectNeverAutoRetry)
	// reviewer-a still has task-pay assigned (not running): accept is fine.
	if _, err := st.RecordAccept("task-del", "reviewer-a", true, "", "env-a3", t0.Add(6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.MarkStuck("task-del", "heartbeat_and_progress_timeout", t0.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	resolved, err = st.ResolveOutcome("task-del", OutcomeHappened, "owner",
		"deletion confirmed in provider log", t0.Add(8*time.Hour))
	if err != nil || resolved.State != TaskOutcomeResolved || resolved.OutcomeResolution != OutcomeHappened {
		t.Fatalf("happened = %+v err=%v", resolved, err)
	}
}

func TestTaskCreateGuards(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	// Sensitive work never goes to an unconfirmed member.
	pending := mustIdentity(t, "worker-b", protocol.RoleWorker)
	if _, err := st.RegisterMember(pending.Public(), "skill-1", nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(CreateTaskParams{
		ID: "task-s", Title: "Sensitive", Mode: task.ModeNamed, Assignee: "worker-b",
		Sensitivity: task.SensitivitySensitive, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{}`), Actor: "maestro",
	}, t0); err == nil {
		t.Fatal("sensitive task assigned to unconfirmed member")
	}
	// Unknown member, maestro as assignee, duplicate ID, bad class.
	for _, params := range []CreateTaskParams{
		{ID: "task-x1", Title: "x", Mode: task.ModeNamed, Assignee: "ghost",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
			AssignPayload: []byte(`{}`), Actor: "maestro"},
		{ID: "task-x2", Title: "x", Mode: task.ModeNamed, Assignee: "maestro",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
			AssignPayload: []byte(`{}`), Actor: "maestro"},
		{ID: "task-x3", Title: "x", Mode: task.ModeNamed, Assignee: "worker-a",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectClass("retry"),
			AssignPayload: []byte(`{}`), Actor: "maestro"},
	} {
		if _, err := st.CreateTask(params, t0); err == nil {
			t.Fatalf("CreateTask accepted %+v", params)
		}
	}
	createNamed(t, st, "task-dup", "worker-a", task.SideEffectRepeatable)
	if _, err := st.CreateTask(CreateTaskParams{
		ID: "task-dup", Title: "again", Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{}`), Actor: "maestro",
	}, t0); !errors.Is(err, ErrTaskExists) {
		t.Fatalf("duplicate err = %v", err)
	}
	// Result for an unknown task / from a stranger: rejected, recorded.
	res, err := st.RecordResult("task-ghost", "worker-a", "env-g1", t0)
	if err != nil || res.Disposition != ResultRejected {
		t.Fatalf("ghost result = %+v err=%v", res, err)
	}
	res, err = st.RecordResult("task-dup", "reviewer-a", "env-g2", t0)
	if err != nil || res.Disposition != ResultRejected {
		t.Fatalf("stranger result = %+v err=%v", res, err)
	}
}

// Regression: a task stuck from running still occupies its member.
// The member must not accept (or be dispatched) a second task while
// the first may still revive to running.
func TestTaskStuckFromRunningOccupiesMember(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	stuck, changed, err := st.MarkStuck("task-1", "heartbeat_and_progress_timeout", t0.Add(time.Hour))
	if err != nil || !changed || stuck.State != TaskStuck || stuck.StuckFrom != TaskRunning {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	// Accepting a second task is not accepted: the stuck task occupies.
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	acc, err := st.RecordAccept("task-2", "worker-a", true, "", "env-a2", t0.Add(time.Hour))
	if err != nil || acc.Accepted || acc.Decline != "member_busy" || acc.Task.State != TaskAssigned {
		t.Fatalf("accept while stuck-from-running = %+v err=%v", acc, err)
	}
	// Available-queue dispatch must skip the occupied member too.
	queued, err := st.CreateTask(CreateTaskParams{
		ID: "task-avail", Title: "Any worker", Mode: task.ModeAvailable,
		Candidates:  []string{"worker-a", "reviewer-a"},
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Any worker"}`), Actor: "maestro",
	}, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{"worker-a", "reviewer-a"} {
		if err := st.TouchMember(member, "", nil, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	members, err := st.AvailableMembers(queued, t0.Add(2*time.Hour), 15*time.Minute)
	if err != nil || len(members) != 1 || members[0] != "reviewer-a" {
		t.Fatalf("available members = %v err=%v", members, err)
	}
	// A result from stuck-from-running is still the pending result,
	// and it frees the member to accept the second task.
	res, err := st.RecordResult("task-1", "worker-a", "env-r1", t0.Add(2*time.Hour))
	if err != nil || res.Disposition != ResultPendingReview || res.Task.State != TaskAwaitingReview {
		t.Fatalf("stuck-from-running result = %+v err=%v", res, err)
	}
	acc, err = st.RecordAccept("task-2", "worker-a", true, "", "env-a3", t0.Add(2*time.Hour))
	if err != nil || !acc.Accepted || acc.Task.State != TaskRunning {
		t.Fatalf("accept after result = %+v err=%v", acc, err)
	}
}

// Regression: revival paths are guarded even if a second occupying
// task already exists (a record written before occupancy covered
// stuck-from-running): progress must not revive, and ResumeTask
// must not resume, into a second running task.
func TestTaskRevivalAndResumeGuardedWhenMemberOccupied(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.MarkStuck("task-1", "progress_timeout", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	// Simulate the pre-fix record: the second accept slipped through
	// while task-1 was stuck, so task-2 is already running.
	if _, err := st.db.Exec(`UPDATE tasks SET state = ? WHERE task_id = ?`,
		string(TaskRunning), "task-2"); err != nil {
		t.Fatal(err)
	}
	prog, err := st.RecordProgress("task-1", "worker-a", "env-p1", t0.Add(2*time.Hour))
	if err != nil || prog.Recorded || prog.Decline != "member_busy" {
		t.Fatalf("revival progress while occupied = %+v err=%v", prog, err)
	}
	if got, _, err := st.GetTask("task-1"); err != nil || got.State != TaskStuck {
		t.Fatalf("task-1 after refused revival = %+v err=%v", got, err)
	}
	if _, err := st.ResumeTask("task-1", "maestro", "checked", t0.Add(2*time.Hour)); !errors.Is(err, ErrTaskTransition) {
		t.Fatalf("resume while occupied err = %v", err)
	}
	if got, _, err := st.GetTask("task-1"); err != nil || got.State != TaskStuck {
		t.Fatalf("task-1 after refused resume = %+v err=%v", got, err)
	}
	// Once the occupying task produces its result, resume works.
	if _, err := st.RecordResult("task-2", "worker-a", "env-r2", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	resumed, err := st.ResumeTask("task-1", "maestro", "checked", t0.Add(3*time.Hour))
	if err != nil || resumed.State != TaskRunning {
		t.Fatalf("resume after free = %+v err=%v", resumed, err)
	}
}

// Regression: an outcome_unknown never-auto-retry task occupies its
// member until the fate is resolved — no second accept, no dispatch.
func TestTaskOutcomeUnknownOccupiesMember(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-pay", "worker-a", task.SideEffectNeverAutoRetry)
	if _, err := st.RecordAccept("task-pay", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	stuck, changed, err := st.MarkStuck("task-pay", "heartbeat_and_progress_timeout", t0.Add(time.Hour))
	if err != nil || !changed || stuck.State != TaskOutcomeUnknown {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	acc, err := st.RecordAccept("task-2", "worker-a", true, "", "env-a2", t0.Add(time.Hour))
	if err != nil || acc.Accepted || acc.Decline != "member_busy" || acc.Task.State != TaskAssigned {
		t.Fatalf("accept while outcome_unknown = %+v err=%v", acc, err)
	}
	queued, err := st.CreateTask(CreateTaskParams{
		ID: "task-avail", Title: "Any worker", Mode: task.ModeAvailable,
		Candidates:  []string{"worker-a", "reviewer-a"},
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified by maestro", SideEffectClass: task.SideEffectRepeatable,
		AssignPayload: []byte(`{"title":"Any worker"}`), Actor: "maestro",
	}, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{"worker-a", "reviewer-a"} {
		if err := st.TouchMember(member, "", nil, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	members, err := st.AvailableMembers(queued, t0.Add(2*time.Hour), 15*time.Minute)
	if err != nil || len(members) != 1 || members[0] != "reviewer-a" {
		t.Fatalf("available members = %v err=%v", members, err)
	}
	// Resolving the fate frees the member.
	if _, err := st.ResolveOutcome("task-pay", OutcomeDidNotHappen, "maestro",
		"checked with provider: no charge", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	acc, err = st.RecordAccept("task-2", "worker-a", true, "", "env-a3", t0.Add(2*time.Hour))
	if err != nil || !acc.Accepted || acc.Task.State != TaskRunning {
		t.Fatalf("accept after resolve = %+v err=%v", acc, err)
	}
}

// ADR-0010: a signed result from the assignee before an explicit
// accept is itself the accept — from assigned, or stuck-from-
// assigned, it becomes the pending-review result (contract gate
// and review still apply), never a rejected loss of finished work.
func TestTaskResultBeforeAcceptImplicitAccept(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	res, err := st.RecordResult("task-1", "worker-a", "env-r0", t0.Add(time.Minute))
	if err != nil || res.Disposition != ResultPendingReview ||
		res.Task.State != TaskAwaitingReview || res.Task.AcceptedAt == nil ||
		res.Task.ResultEnvelopeID != "env-r0" {
		t.Fatalf("result from assigned = %+v err=%v", res, err)
	}
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	stuck, changed, err := st.MarkStuck("task-2", "accept_timeout", t0.Add(time.Hour))
	if err != nil || !changed || stuck.State != TaskStuck || stuck.StuckFrom != TaskAssigned {
		t.Fatalf("stuck = %+v changed=%v err=%v", stuck, changed, err)
	}
	res, err = st.RecordResult("task-2", "worker-a", "env-r1", t0.Add(time.Hour))
	if err != nil || res.Disposition != ResultPendingReview ||
		res.Task.State != TaskAwaitingReview || res.Task.AcceptedAt == nil {
		t.Fatalf("result from stuck-from-assigned = %+v err=%v", res, err)
	}
	// A stranger's result is still rejected, never an implicit accept.
	createNamed(t, st, "task-3", "worker-a", task.SideEffectRepeatable)
	res, err = st.RecordResult("task-3", "reviewer-a", "env-r2", t0.Add(time.Hour))
	if err != nil || res.Disposition != ResultRejected || res.Task.State != TaskAssigned {
		t.Fatalf("foreign result = %+v err=%v", res, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Implicit accept does not waive one-occupying-task: a member
// already running other work gets a recorded member_busy decline.
func TestTaskImplicitAcceptMemberBusyRefused(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	createNamed(t, st, "task-2", "worker-a", task.SideEffectRepeatable)
	res, err := st.RecordResult("task-2", "worker-a", "env-r0", t0.Add(2*time.Minute))
	if err != nil || res.Disposition != ResultRejected || res.Decline != "member_busy" ||
		res.Task.State != TaskAssigned {
		t.Fatalf("busy implicit = %+v err=%v", res, err)
	}
}
