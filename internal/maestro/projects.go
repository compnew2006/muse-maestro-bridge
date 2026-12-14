package maestro

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// Long multi-step projects (Task 11), service layer. The store
// owns the DAG record and the dependency gate (a step task exists
// only after every dependency is review-accepted); the service
// sends the assign envelopes for newly started steps, surfaces
// progress/blocked/completed to the owner as persisted alerts (the
// maestro chat surface), and reconciles on review decisions, on
// the service cycle, and on startup — so a crash between a
// verdict commit and activation, or a member absence, resumes
// from durable state with no duplicated step, checkpoint, or
// envelope. A blocked step (dependency rejected, assignee gone)
// never auto-reassigns: recovery is the ordinary lifecycle
// decision (task-reassign / task-resolve / owner gate), and the
// next reconcile then releases the dependents.

// ProjectStepParams is one step: a full task brief plus its
// dependencies. Member set means named assignment (the default);
// Member empty puts the step in the available queue at activation.
type ProjectStepParams struct {
	StepID     string
	Member     string
	Candidates []string
	DependsOn  []string
	Assign     task.Assign
}

// CreateProjectParams is a new project. ProjectID may be empty
// (generated) or caller-chosen for retry safety: the same ID with
// the identical spec returns the existing project, a different
// spec is a conflict.
type CreateProjectParams struct {
	ProjectID string
	Title     string
	Goal      string
	Steps     []ProjectStepParams
}

// normalizeStepAssign applies the same brief normalization as
// AssignTask: mode from member/candidates, listed sensitive
// actions force sensitive, gate state recorded, strict parse.
func normalizeStepAssign(step ProjectStepParams, taskID string) ([]byte, error) {
	assign := step.Assign
	mode := task.ModeAvailable
	if step.Member != "" {
		mode = task.ModeNamed
	}
	if assign.AssignmentMode != "" && assign.AssignmentMode != mode {
		return nil, fmt.Errorf("maestro: step %s assignment_mode %q does not match %s step",
			step.StepID, assign.AssignmentMode, mode)
	}
	assign.AssignmentMode = mode
	actions, err := task.NormalizeSensitiveActions(assign.SensitiveActions)
	if err != nil {
		return nil, fmt.Errorf("%w: step %s: %v", task.ErrInvalidPayload, step.StepID, err)
	}
	assign.SensitiveActions = actions
	if len(actions) > 0 {
		assign.Sensitivity = task.SensitivitySensitive
	}
	if assign.PlanRevision < 1 {
		assign.PlanRevision = 1
	}
	if assign.Sensitivity == task.SensitivitySensitive {
		assign.OwnerApproval = task.OwnerApprovalPending
	} else {
		assign.OwnerApproval = task.OwnerApprovalNotRequired
	}
	// Every step travels under a contract too (ADR-0008): the
	// declared one completed from the step task's default.
	contract, err := task.FillContract(assign.Contract, taskID)
	if err != nil {
		return nil, fmt.Errorf("%w: step %s: %v", task.ErrInvalidPayload, step.StepID, err)
	}
	assign.Contract = &contract
	if contract.HasSensitiveEffect() {
		// Sensitive-effect step: owner gate + skill floor, as
		// for a listed sensitive action (ADR-0009).
		assign.Sensitivity = task.SensitivitySensitive
		assign.OwnerApproval = task.OwnerApprovalPending
	}
	payload, err := json.Marshal(assign)
	if err != nil {
		return nil, err
	}
	if _, err := task.ParseAssign(payload); err != nil {
		return nil, fmt.Errorf("%w: step %s: %v", task.ErrInvalidPayload, step.StepID, err)
	}
	return payload, nil
}

// CreateProject records the project durably, activates its root
// steps, and sends their assign envelopes. Dependent steps have
// no task and no envelope until their dependencies are accepted.
func (s *Service) CreateProject(ctx context.Context, params CreateProjectParams) (store.ProjectDetail, error) {
	projectID := params.ProjectID
	if projectID == "" {
		projectID = "proj-" + randomHex(8)
	}
	steps := make([]store.ProjectStepParams, len(params.Steps))
	for i, step := range params.Steps {
		payload, err := normalizeStepAssign(step, projectID+":"+step.StepID)
		if err != nil {
			return store.ProjectDetail{}, err
		}
		steps[i] = store.ProjectStepParams{
			StepID: step.StepID, Member: step.Member,
			Candidates: step.Candidates, DependsOn: step.DependsOn,
			AssignPayload: payload,
		}
	}
	detail, err := s.store.CreateProject(store.CreateProjectParams{
		ID: projectID, Title: params.Title, Goal: params.Goal,
		Actor: s.cfg.Name, Steps: steps,
	}, s.now())
	if err != nil {
		return store.ProjectDetail{}, err
	}
	result, err := s.store.ReconcileProject(projectID, s.cfg.Name, s.now())
	if err != nil {
		return detail, err
	}
	if err := s.dispatchStartedSteps(ctx, result.Started); err != nil {
		return result.Detail, err
	}
	s.surfaceProject(ctx, result)
	return result.Detail, nil
}

// dispatchStartedSteps sends assign envelopes for newly started
// steps: named steps get their sealed assign, sensitive steps
// alert the owner gate instead (no envelope before approval),
// available steps go through available-queue dispatch. The task
// records already committed; a send failure leaves an assigned
// step whose envelope ResumeProjects re-offers idempotently.
func (s *Service) dispatchStartedSteps(ctx context.Context, started []store.ProjectStep) error {
	available := false
	var firstErr error
	for _, step := range started {
		t, found, err := s.store.GetTask(step.TaskID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !found {
			continue
		}
		switch t.State {
		case store.TaskAwaitingOwnerApproval:
			s.alertApprovalNeeded(ctx, t)
		case store.TaskAssigned:
			if err := s.sendAssign(ctx, t); err != nil && firstErr == nil {
				firstErr = err
			}
		case store.TaskAvailable:
			available = true
		}
	}
	if available {
		if _, err := s.DispatchAvailable(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// projectSummary is the one-line roll-up for the owner surface.
func projectSummary(detail store.ProjectDetail) string {
	r := detail.Rollup
	summary := fmt.Sprintf("project %s (%s) %s: %d/%d accepted (%d%%), %d in flight, %d ready, %d waiting, %d blocked",
		detail.Project.ID, detail.Project.Title, detail.Project.State,
		r.Accepted, r.Total, r.Percent, r.InFlight, r.Ready, r.Waiting, r.Blocked)
	if len(r.BlockedSteps) > 0 {
		summary += " [blocked: " + strings.Join(r.BlockedSteps, ",") + "]"
	}
	return summary
}

// raiseProjectAlert raises one project alert, replacing the open
// one only when the detail changed: the periodic reconcile must
// not re-notify the owner every cycle about the same block, and
// a changed roll-up must not be renotify-suppressed as stale.
func (s *Service) raiseProjectAlert(ctx context.Context, kind, projectID, detail string) {
	if open, err := s.store.ListAlerts(true); err == nil {
		for _, alert := range open {
			if alert.Kind == kind && alert.Member == projectID &&
				alert.Detail == detail {
				return
			}
		}
	}
	_, _ = s.store.ClearAlerts(kind, projectID, s.now())
	s.raiseAlert(ctx, kind, projectID, detail)
}

// surfaceProject raises the owner-facing alert for a reconcile
// outcome. Progress/blocked alerts are cleared before re-raising
// so the open alert always carries the latest roll-up instead of
// being renotify-suppressed with stale counts.
func (s *Service) surfaceProject(ctx context.Context, result store.ReconcileResult) {
	detail := result.Detail
	id := detail.Project.ID
	if result.Completed {
		_, _ = s.store.ClearAlerts("project_progress", id, s.now())
		_, _ = s.store.ClearAlerts("project_blocked", id, s.now())
		s.raiseAlert(ctx, "project_completed", id,
			projectSummary(detail)+"; every step review-accepted, checkpoints in the project record")
		return
	}
	if len(result.NewlyAccepted) > 0 || len(result.Started) > 0 {
		detailText := projectSummary(detail)
		if len(result.NewlyAccepted) > 0 {
			detailText += "; newly accepted [" +
				strings.Join(result.NewlyAccepted, ",") + "]"
		}
		if len(result.Started) > 0 {
			started := make([]string, len(result.Started))
			for i, step := range result.Started {
				started[i] = step.StepID
			}
			detailText += "; started [" + strings.Join(started, ",") + "]"
		}
		s.raiseProjectAlert(ctx, "project_progress", id, detailText)
	}
	if detail.Rollup.Blocked > 0 && detail.Project.State == store.ProjectActive {
		s.raiseProjectAlert(ctx, "project_blocked", id,
			projectSummary(detail)+"; a dependency was rejected/cancelled or an assignee can no longer take work — recover the step through the task lifecycle (task-reassign/task-resolve), dependents wait")
	} else {
		_, _ = s.store.ClearAlerts("project_blocked", id, s.now())
	}
}

// reconcileProject advances one project and dispatches/surfaces
// the outcome.
func (s *Service) reconcileProject(ctx context.Context, projectID string) (store.ReconcileResult, error) {
	result, err := s.store.ReconcileProject(projectID, s.cfg.Name, s.now())
	if err != nil {
		return result, err
	}
	if err := s.dispatchStartedSteps(ctx, result.Started); err != nil {
		s.surfaceProject(ctx, result)
		return result, err
	}
	s.surfaceProject(ctx, result)
	return result, nil
}

// reconcileProjectForTask advances the project a task belongs to
// (review decision, cancel, reassign, outcome resolution). Tasks
// outside projects are a no-op.
func (s *Service) reconcileProjectForTask(ctx context.Context, taskID string) {
	projectID, _, found, err := s.store.ProjectForTask(taskID)
	if err != nil || !found {
		return
	}
	if _, err := s.reconcileProject(ctx, projectID); err != nil {
		s.cfg.Logger.Warn("project reconcile", "project", projectID, "error", err)
		s.raiseAlert(ctx, "project_blocked", projectID,
			fmt.Sprintf("project %s reconcile failed: %v; dependents wait until it succeeds (project-resume)", projectID, err))
	}
}

// ReconcileProjects is the periodic advance pass (service cycle):
// newly accepted steps checkpoint, newly ready steps start.
// Idempotent; a quiet pass changes and sends nothing.
func (s *Service) ReconcileProjects(ctx context.Context) ([]store.ReconcileResult, error) {
	projects, err := s.store.ListProjects("")
	if err != nil {
		return nil, err
	}
	var results []store.ReconcileResult
	var firstErr error
	for _, detail := range projects {
		if detail.Project.State == store.ProjectCompleted {
			continue
		}
		result, err := s.reconcileProject(ctx, detail.Project.ID)
		if err != nil && firstErr == nil {
			// One project's failure never stalls the others;
			// its dependents wait and the next pass retries.
			firstErr = err
		}
		results = append(results, result)
	}
	return results, firstErr
}

// ResumeProjects is the restart/absence recovery pass: reconcile
// every project, then re-offer what a crash may have stranded —
// assign envelopes for assigned steps (idempotent, no second
// copy), available-queue dispatch, and review dispatch for steps
// awaiting review with no round sent. Running steps are left to
// their members; absence is the stuck mechanism's call, never an
// automatic reassignment.
func (s *Service) ResumeProjects(ctx context.Context) ([]store.ReconcileResult, error) {
	results, err := s.ReconcileProjects(ctx)
	if err != nil {
		return results, err
	}
	for _, result := range results {
		if err := s.resumeResult(ctx, result); err != nil {
			return results, err
		}
	}
	if _, err := s.DispatchAvailable(ctx); err != nil {
		s.cfg.Logger.Warn("project resume available dispatch", "error", err)
	}
	return results, nil
}

// ResumeProject is ResumeProjects for one project.
func (s *Service) ResumeProject(ctx context.Context, projectID string) (store.ReconcileResult, error) {
	result, err := s.reconcileProject(ctx, projectID)
	if err != nil {
		return result, err
	}
	if err := s.resumeResult(ctx, result); err != nil {
		return result, err
	}
	if _, err := s.DispatchAvailable(ctx); err != nil {
		s.cfg.Logger.Warn("project resume available dispatch", "error", err)
	}
	return result, nil
}

// resumeResult re-offers what a crash may have stranded for one
// reconciled project.
func (s *Service) resumeResult(ctx context.Context, result store.ReconcileResult) error {
	for _, step := range result.Detail.Steps {
		if step.State != store.StepStarted {
			continue
		}
		t, found, err := s.store.GetTask(step.TaskID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		switch t.State {
		case store.TaskAssigned:
			if err := s.sendAssign(ctx, t); err != nil {
				s.cfg.Logger.Warn("project resume re-offer assign",
					"task", t.ID, "error", err)
			}
		case store.TaskAwaitingOwnerApproval:
			s.alertApprovalNeeded(ctx, t)
		case store.TaskAwaitingReview:
			if _, err := s.DispatchReview(ctx, t.ID, nil, ""); err != nil {
				s.cfg.Logger.Warn("project resume review dispatch",
					"task", t.ID, "error", err)
			}
		}
	}
	return nil
}

// CheckpointProject records a manual progress snapshot.
func (s *Service) CheckpointProject(projectID, detail string) (store.ProjectCheckpoint, error) {
	return s.store.RecordProjectCheckpoint(projectID, s.cfg.Name, detail, s.now())
}

// CancelProject stops activation permanently and settles the
// in-flight steps through the task record: each cancellable step
// task is cancelled with the project reason and its assignee told
// to stop; a step that cannot be cancelled (owner-paused,
// never-auto-retry running) is alerted for the owner/maestro to
// settle — never silently left running under a cancelled project.
func (s *Service) CancelProject(ctx context.Context, projectID, reason string) (store.ProjectDetail, error) {
	detail, err := s.store.CancelProject(projectID, s.cfg.Name, reason, s.now())
	if err != nil {
		return store.ProjectDetail{}, err
	}
	for _, step := range detail.Steps {
		if step.State != store.StepStarted {
			continue
		}
		t, found, err := s.store.GetTask(step.TaskID)
		if err != nil || !found {
			continue
		}
		switch t.State {
		case store.TaskAccepted, store.TaskRejected, store.TaskCancelled,
			store.TaskOutcomeResolved:
			continue
		}
		if _, err := s.CancelTask(ctx, step.TaskID,
			"project "+projectID+" cancelled: "+reason); err != nil {
			s.raiseAlert(ctx, "project_blocked", projectID,
				fmt.Sprintf("project %s cancelled but step %s task %s (%s) could not be cancelled: %v; settle it through the task lifecycle",
					projectID, step.StepID, step.TaskID, t.State, err))
		}
	}
	_, _ = s.store.ClearAlerts("project_progress", projectID, s.now())
	s.raiseAlert(ctx, "project_cancelled", projectID,
		projectSummary(detail)+"; cancelled: "+reason)
	updated, _, err := s.store.GetProject(projectID)
	if err != nil {
		return detail, err
	}
	return updated, nil
}

// projectResumeOnStart runs the resume pass once when the service
// loop starts, bounded so a dead relay cannot hang startup.
func (s *Service) projectResumeOnStart(ctx context.Context) {
	resumeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := s.ResumeProjects(resumeCtx); err != nil && ctx.Err() == nil {
		s.cfg.Logger.Warn("project resume on start", "error", err)
	}
}
