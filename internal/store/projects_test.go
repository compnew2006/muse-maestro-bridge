package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/task"
)

// Task 11: long multi-step projects. A project is a durable DAG of
// steps; each step is an ordinary lifecycle task, created only
// after every dependency is review-accepted. Checkpoints are the
// append-only progress record; reconcile is the resume path after
// a maestro crash or a member absence.

func stepPayload(t *testing.T, title string, sens task.Sensitivity) []byte {
	t.Helper()
	approval := task.OwnerApprovalNotRequired
	if sens == task.SensitivitySensitive {
		approval = task.OwnerApprovalPending
	}
	raw, err := json.Marshal(task.Assign{
		Title: title, Goal: "goal " + title, ScopeOfWork: "bounded",
		Sensitivity: sens, ClassificationReason: "routine",
		SensitiveActions: []task.SensitiveAction{}, OwnerApproval: approval,
		PlanRevision: 1, SideEffectClass: task.SideEffectRepeatable,
		Deliverable: "result with evidence", AssignmentMode: task.ModeNamed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func projectStep(t *testing.T, id string, deps ...string) ProjectStepParams {
	t.Helper()
	return ProjectStepParams{
		StepID: id, Member: "worker-a", DependsOn: deps,
		AssignPayload: stepPayload(t, "Step "+id, task.SensitivityNormal),
	}
}

func diamondProject(t *testing.T) CreateProjectParams {
	t.Helper()
	return CreateProjectParams{
		ID: "proj-1", Title: "Diamond", Goal: "ship it", Actor: "maestro",
		Steps: []ProjectStepParams{
			projectStep(t, "a"),
			projectStep(t, "b", "a"),
			projectStep(t, "c", "a"),
			projectStep(t, "d", "b", "c"),
		},
	}
}

// acceptStepTask drives one started step task through
// accept -> result -> review accept, the only way a dependency is
// satisfied.
func acceptStepTask(t *testing.T, st *Store, taskID string, at time.Time) {
	t.Helper()
	if _, err := st.RecordAccept(taskID, "worker-a", true, "", "env-acc-"+taskID+"-"+at.Format("150405"), at); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordResult(taskID, "worker-a", "env-res-"+taskID+"-"+at.Format("150405"), at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenReview(taskID, []string{"reviewer-a"}, "maestro", at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rounds, err := st.ReviewRounds(taskID)
	if err != nil || len(rounds) == 0 {
		t.Fatalf("rounds for %s = %+v err=%v", taskID, rounds, err)
	}
	out, err := st.recordTaskEvent(taskID, "reviewer-a", "env-ver-"+taskID+"-"+at.Format("150405"),
		verdictEvent(task.VerdictAccept, "env-res-"+taskID+"-"+at.Format("150405"),
			rounds[len(rounds)-1].Round.Round), at.Add(3*time.Minute))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("verdict for %s = %+v err=%v", taskID, out, err)
	}
}

func taskExists(t *testing.T, st *Store, id string) bool {
	t.Helper()
	_, found, err := st.GetTask(id)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestProjectDependencyOrderingDiamond(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	detail, err := st.CreateProject(diamondProject(t), t0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Project.State != ProjectActive || detail.Rollup.Total != 4 ||
		detail.Rollup.Accepted != 0 || len(detail.Checkpoints) != 1 ||
		detail.Checkpoints[0].Kind != CheckpointCreated {
		t.Fatalf("created = %+v rollup=%+v checkpoints=%+v",
			detail.Project, detail.Rollup, detail.Checkpoints)
	}
	// No step task exists before reconcile, and reconcile starts
	// only the root: b/c wait on a, d waits on b+c.
	for _, id := range []string{"proj-1:a", "proj-1:b", "proj-1:c", "proj-1:d"} {
		if taskExists(t, st, id) {
			t.Fatalf("task %s exists before reconcile", id)
		}
	}
	res, err := st.ReconcileProject("proj-1", "maestro", t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Started) != 1 || res.Started[0].StepID != "a" {
		t.Fatalf("started = %+v, want only a", res.Started)
	}
	if !taskExists(t, st, "proj-1:a") || taskExists(t, st, "proj-1:b") ||
		taskExists(t, st, "proj-1:d") {
		t.Fatal("dependency gate leaked a step task")
	}
	if res.Detail.Rollup.InFlight != 1 || res.Detail.Rollup.Waiting != 3 ||
		res.Detail.Rollup.Percent != 0 {
		t.Fatalf("rollup = %+v", res.Detail.Rollup)
	}

	// a accepted -> b and c start, d still waits.
	acceptStepTask(t, st, "proj-1:a", t0.Add(10*time.Minute))
	res, err = st.ReconcileProject("proj-1", "maestro", t0.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.NewlyAccepted) != 1 || res.NewlyAccepted[0] != "a" ||
		len(res.Started) != 2 {
		t.Fatalf("after a: newly=%v started=%+v", res.NewlyAccepted, res.Started)
	}
	if taskExists(t, st, "proj-1:d") {
		t.Fatal("d started before b and c accepted")
	}
	if res.Detail.Rollup.Accepted != 1 || res.Detail.Rollup.Percent != 25 {
		t.Fatalf("rollup = %+v, want 1/4 = 25%%", res.Detail.Rollup)
	}
	last := res.Detail.Checkpoints[len(res.Detail.Checkpoints)-1]
	if last.Kind != CheckpointStepAccepted || last.StepID != "a" ||
		last.AcceptedCount != 1 || last.TotalCount != 4 {
		t.Fatalf("checkpoint = %+v", last)
	}

	// b accepted alone does not release d.
	acceptStepTask(t, st, "proj-1:b", t0.Add(30*time.Minute))
	res, err = st.ReconcileProject("proj-1", "maestro", t0.Add(40*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Started) != 0 || taskExists(t, st, "proj-1:d") {
		t.Fatalf("d released on b alone: started=%+v", res.Started)
	}

	// c accepted -> d starts; d accepted -> project completed with
	// a completion checkpoint, and reconcile is then a no-op.
	acceptStepTask(t, st, "proj-1:c", t0.Add(50*time.Minute))
	res, err = st.ReconcileProject("proj-1", "maestro", t0.Add(60*time.Minute))
	if err != nil || len(res.Started) != 1 || res.Started[0].StepID != "d" {
		t.Fatalf("after c: started=%+v err=%v", res.Started, err)
	}
	acceptStepTask(t, st, "proj-1:d", t0.Add(70*time.Minute))
	res, err = st.ReconcileProject("proj-1", "maestro", t0.Add(80*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Completed || res.Detail.Project.State != ProjectCompleted ||
		res.Detail.Rollup.Accepted != 4 || res.Detail.Rollup.Percent != 100 {
		t.Fatalf("completed = %+v rollup=%+v", res.Detail.Project, res.Detail.Rollup)
	}
	kinds := []string{}
	for _, cp := range res.Detail.Checkpoints {
		kinds = append(kinds, cp.Kind)
	}
	want := "created,step_accepted,step_accepted,step_accepted,step_accepted,completed"
	if strings.Join(kinds, ",") != want {
		t.Fatalf("checkpoint kinds = %v, want %s", kinds, want)
	}
	again, err := st.ReconcileProject("proj-1", "maestro", t0.Add(90*time.Minute))
	if err != nil || len(again.Started) != 0 || len(again.NewlyAccepted) != 0 ||
		len(again.Detail.Checkpoints) != len(res.Detail.Checkpoints) {
		t.Fatalf("reconcile after completion not a no-op: %+v err=%v", again, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectValidationRejectsBadDAG(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	base := diamondProject(t)
	cases := map[string]func(p *CreateProjectParams){
		"cycle": func(p *CreateProjectParams) {
			p.Steps[0].DependsOn = []string{"d"}
		},
		"unknown dependency": func(p *CreateProjectParams) {
			p.Steps[1].DependsOn = []string{"nope"}
		},
		"self dependency": func(p *CreateProjectParams) {
			p.Steps[0].DependsOn = []string{"a"}
		},
		"duplicate step": func(p *CreateProjectParams) {
			p.Steps[1].StepID = "a"
		},
		"duplicate dependency": func(p *CreateProjectParams) {
			p.Steps[3].DependsOn = []string{"b", "b"}
		},
		"no steps": func(p *CreateProjectParams) { p.Steps = nil },
		"unknown member": func(p *CreateProjectParams) {
			p.Steps[0].Member = "ghost"
		},
		"maestro as member": func(p *CreateProjectParams) {
			p.Steps[0].Member = "maestro"
		},
		"bad step id": func(p *CreateProjectParams) {
			p.Steps[0].StepID = "a/b"
		},
		"bad payload": func(p *CreateProjectParams) {
			p.Steps[0].AssignPayload = []byte(`{"title":"x"}`)
		},
	}
	for name, mutate := range cases {
		params := base
		params.ID = "proj-" + strings.ReplaceAll(name, " ", "-")
		params.Steps = append([]ProjectStepParams(nil), base.Steps...)
		for i := range params.Steps {
			params.Steps[i].DependsOn = append([]string(nil), base.Steps[i].DependsOn...)
		}
		mutate(&params)
		if _, err := st.CreateProject(params, t0); err == nil {
			t.Fatalf("%s: invalid project accepted", name)
		}
		if _, found, err := st.GetProject(params.ID); err != nil || found {
			t.Fatalf("%s: rejected project left a record (found=%v err=%v)", name, found, err)
		}
	}
	// A pre-existing manual task with a step's deterministic ID is a
	// collision, never silently adopted as the step.
	createNamed(t, st, "proj-1:a", "worker-a", task.SideEffectRepeatable)
	if _, err := st.CreateProject(base, t0); err == nil {
		t.Fatal("project adopted a pre-existing task as a step")
	}
}

func TestProjectCreateIdempotentAndConflict(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	first, err := st.CreateProject(diamondProject(t), t0)
	if err != nil {
		t.Fatal(err)
	}
	again, err := st.CreateProject(diamondProject(t), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if again.Project.ID != first.Project.ID || len(again.Checkpoints) != 1 {
		t.Fatalf("retry created a second project/checkpoint: %+v", again)
	}
	changed := diamondProject(t)
	changed.Goal = "different goal"
	if _, err := st.CreateProject(changed, t0.Add(2*time.Minute)); err == nil {
		t.Fatal("same project ID with different spec accepted")
	}
}

func TestProjectResumeAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maestro.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedTeam(t, st)
	if _, err := st.CreateProject(diamondProject(t), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReconcileProject("proj-1", "maestro", t0); err != nil {
		t.Fatal(err)
	}
	// Crash: root accepted in the record, maestro dies before
	// reconcile activates the dependents.
	acceptStepTask(t, st, "proj-1:a", t0.Add(10*time.Minute))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := st.ReconcileProject("proj-1", "maestro", t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.NewlyAccepted) != 1 || len(res.Started) != 2 {
		t.Fatalf("resume: newly=%v started=%+v", res.NewlyAccepted, res.Started)
	}
	// Resume again (second restart): nothing duplicated — no second
	// checkpoint for a, no second task for b/c.
	again, err := st.ReconcileProject("proj-1", "maestro", t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Started) != 0 || len(again.NewlyAccepted) != 0 ||
		len(again.Detail.Checkpoints) != len(res.Detail.Checkpoints) {
		t.Fatalf("second resume duplicated work: %+v", again)
	}
	// Manual checkpoint records the durable roll-up snapshot.
	cp, err := st.RecordProjectCheckpoint("proj-1", "maestro", "owner asked", t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if cp.Kind != CheckpointManual || cp.AcceptedCount != 1 || cp.TotalCount != 4 {
		t.Fatalf("manual checkpoint = %+v", cp)
	}
	detail, found, err := st.GetProject("proj-1")
	if err != nil || !found || detail.Rollup.Accepted != 1 ||
		detail.Rollup.InFlight != 2 || detail.Rollup.Waiting != 1 {
		t.Fatalf("detail after restart = %+v found=%v err=%v", detail.Rollup, found, err)
	}
}

func TestProjectBlockedStepNeverReleasesDependent(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	params := CreateProjectParams{
		ID: "proj-block", Title: "Blocked", Goal: "g", Actor: "maestro",
		Steps: []ProjectStepParams{projectStep(t, "a"), projectStep(t, "b", "a")},
	}
	if _, err := st.CreateProject(params, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReconcileProject("proj-block", "maestro", t0); err != nil {
		t.Fatal(err)
	}
	// a is review-rejected: b must not start, roll-up names the block.
	if _, err := st.RecordAccept("proj-block:a", "worker-a", true, "", "env-acc", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordResult("proj-block:a", "worker-a", "env-res", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenReview("proj-block:a", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("proj-block:a", "reviewer-a", "env-ver",
		verdictEvent(task.VerdictReject, "env-res", 1), t0)
	if err != nil || out.ReviewState != ReviewRejected {
		t.Fatalf("reject verdict = %+v err=%v", out, err)
	}
	res, err := st.ReconcileProject("proj-block", "maestro", t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Started) != 0 || taskExists(t, st, "proj-block:b") {
		t.Fatal("dependent started after dependency rejection")
	}
	if res.Detail.Rollup.Blocked != 1 ||
		len(res.Detail.Rollup.BlockedSteps) != 1 ||
		res.Detail.Rollup.BlockedSteps[0] != "b" {
		t.Fatalf("rollup = %+v, want b blocked", res.Detail.Rollup)
	}
	// Recovery is the ordinary lifecycle: reassign the rejected
	// step, get it accepted, and only then b starts.
	if _, err := st.ReassignTask("proj-block:a", "worker-a", "maestro",
		"retry after rejection", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	acceptStepTask(t, st, "proj-block:a", t0.Add(3*time.Hour))
	res, err = st.ReconcileProject("proj-block", "maestro", t0.Add(4*time.Hour))
	if err != nil || len(res.Started) != 1 || res.Started[0].StepID != "b" {
		t.Fatalf("after recovery started=%+v err=%v", res.Started, err)
	}
}

func TestProjectSensitiveStepWaitsForOwnerGateAndAcceptance(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	sensitive := ProjectStepParams{
		StepID: "pay", Member: "worker-a",
		AssignPayload: stepPayload(t, "Step pay", task.SensitivitySensitive),
	}
	params := CreateProjectParams{
		ID: "proj-sens", Title: "Sensitive", Goal: "g", Actor: "maestro",
		Steps: []ProjectStepParams{sensitive, projectStep(t, "after", "pay")},
	}
	if _, err := st.CreateProject(params, t0); err != nil {
		t.Fatal(err)
	}
	res, err := st.ReconcileProject("proj-sens", "maestro", t0)
	if err != nil || len(res.Started) != 1 {
		t.Fatalf("started=%+v err=%v", res.Started, err)
	}
	gated, found, err := st.GetTask("proj-sens:pay")
	if err != nil || !found || gated.State != TaskAwaitingOwnerApproval {
		t.Fatalf("sensitive step task = %+v found=%v err=%v", gated, found, err)
	}
	// Owner approval releases the step itself, not its dependent:
	// the dependent still waits for review acceptance.
	approveGate(t, st, "proj-sens:pay", t0.Add(time.Hour))
	res, err = st.ReconcileProject("proj-sens", "maestro", t0.Add(2*time.Hour))
	if err != nil || len(res.Started) != 0 || taskExists(t, st, "proj-sens:after") {
		t.Fatalf("dependent released by gate approval: %+v err=%v", res.Started, err)
	}
}

func TestProjectCancelStopsActivation(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	if _, err := st.CreateProject(diamondProject(t), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReconcileProject("proj-1", "maestro", t0); err != nil {
		t.Fatal(err)
	}
	detail, err := st.CancelProject("proj-1", "owner", "no longer needed", t0.Add(time.Hour))
	if err != nil || detail.Project.State != ProjectCancelled {
		t.Fatalf("cancel = %+v err=%v", detail.Project, err)
	}
	// Even if the in-flight root is later accepted, no dependent
	// ever starts under a cancelled project.
	acceptStepTask(t, st, "proj-1:a", t0.Add(2*time.Hour))
	res, err := st.ReconcileProject("proj-1", "maestro", t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Started) != 0 || taskExists(t, st, "proj-1:b") {
		t.Fatal("cancelled project activated a step")
	}
	if _, err := st.CancelProject("proj-1", "owner", "again", t0.Add(4*time.Hour)); err == nil {
		t.Fatal("double cancel accepted")
	}
}

// ADR-0009 phase 1: retrying creation of a project stored by
// ADR-0008-era code (contract present, no allowed_effects) stays
// idempotent after the upgrade fills default effects in.
func TestProjectRetryPreEffectsSpec(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	// Stored form: custom contract without allowed_effects.
	legacyAssign := task.Assign{
		Title: "Step a", Goal: "goal Step a", ScopeOfWork: "bounded",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
		SensitiveActions: []task.SensitiveAction{},
		OwnerApproval:    task.OwnerApprovalNotRequired,
		PlanRevision:     1, SideEffectClass: task.SideEffectRepeatable,
		Deliverable: "result with evidence", AssignmentMode: task.ModeNamed,
		Contract: &task.Contract{
			ContextHandle: "ctx-proj-eff:a", FileScope: []string{"scope_of_work"},
			Tools: []string{"exec", "read", "write"}, TimeBudgetSeconds: 14400,
			AllowedActions:   []string{"read", "test", "write"},
			RequiredEvidence: []task.EvidenceKind{task.EvidenceExecutionReceipt},
		},
	}
	legacyPayload, err := json.Marshal(legacyAssign)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyPayload), "allowed_effects") {
		t.Fatal("legacy payload unexpectedly carries allowed_effects")
	}
	legacy := CreateProjectParams{
		ID: "proj-eff", Title: "Effects", Goal: "ship it", Actor: "maestro",
		Steps: []ProjectStepParams{
			{StepID: "a", Member: "worker-a", AssignPayload: legacyPayload},
		},
	}
	if _, err := st.CreateProject(legacy, t0); err != nil {
		t.Fatal(err)
	}
	// Retry form: same spec, contract normalized by phase-1 code
	// (default effects filled in).
	retryAssign := legacyAssign
	normalized, err := legacyAssign.Contract.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	retryAssign.Contract = &normalized
	retryPayload, err := json.Marshal(retryAssign)
	if err != nil {
		t.Fatal(err)
	}
	retry := legacy
	retry.Steps = []ProjectStepParams{
		{StepID: "a", Member: "worker-a", AssignPayload: retryPayload},
	}
	if _, err := st.CreateProject(retry, t0); err != nil {
		t.Fatalf("pre-effects project retry conflicted: %v", err)
	}
	// A genuinely different effects declaration still conflicts.
	changedAssign := retryAssign
	changed := normalized
	changed.AllowedEffects = []task.EffectType{task.EffectReadOnly}
	changedAssign.Contract = &changed
	changedPayload, _ := json.Marshal(changedAssign)
	changedParams := legacy
	changedParams.Steps = []ProjectStepParams{
		{StepID: "a", Member: "worker-a", AssignPayload: changedPayload},
	}
	if _, err := st.CreateProject(changedParams, t0); err == nil {
		t.Fatal("changed allowed_effects retry accepted as idempotent")
	}
}
