package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"wakilmesh/internal/task"
)

// Long multi-step projects (Task 11). A project is a durable DAG
// of steps; each step is an ordinary lifecycle task (assignment,
// review by sensitivity, owner gates, stuck note to the maestro — Tasks
// 7-9) whose record is created only after every dependency is
// review-accepted. That ordering is enforced here, in the store
// transaction that marks the step started, not by the maestro
// agent remembering to wait: a dependent step has no task, no
// assign envelope, and no way to be accepted early.
//
// The full step spec (brief, named member or available-queue
// candidates, dependencies) rests in the store, so resume after a
// maestro crash or a member absence is ReconcileProject against
// durable state: sync newly accepted steps, write their
// checkpoints exactly once, activate newly ready steps exactly
// once. Reconcile is idempotent; running it twice, or after a
// restart, duplicates nothing.
//
// Checkpoints are the append-only progress record: created, one
// per accepted step, manual snapshots, completed, cancelled. The
// roll-up (accepted / in-flight / ready / waiting / blocked) is
// computed from the step and task records, never stored as a
// counter that could drift.

type ProjectState string

const (
	ProjectActive    ProjectState = "active"
	ProjectCompleted ProjectState = "completed"
	ProjectCancelled ProjectState = "cancelled"
)

// Step states. A step is pending until its dependencies are all
// accepted, started once its task record exists, and accepted
// once that task's result wins review. Blocked is not a state: it
// is a roll-up fact about a pending step whose dependency was
// rejected/cancelled (recoverable through the ordinary lifecycle)
// or whose assignee can no longer take work.
const (
	StepPending  = "pending"
	StepStarted  = "started"
	StepAccepted = "accepted"
)

const (
	CheckpointCreated      = "created"
	CheckpointStepAccepted = "step_accepted"
	CheckpointManual       = "manual"
	CheckpointCompleted    = "completed"
	CheckpointCancelled    = "cancelled"
)

var (
	ErrProjectNotFound = errors.New("store: project not found")
	ErrProjectExists   = errors.New("store: project already exists with a different spec")
	ErrProjectState    = errors.New("store: project transition not allowed from current state")
)

const (
	MaxProjectSteps = 64
	MaxStepDeps     = 32
)

var (
	projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	stepIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
)

// Project is the durable project record.
type Project struct {
	ID              string
	Title           string
	Goal            string
	State           ProjectState
	CreatedBy       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	CompletedAt     *time.Time
	CancelledReason string
}

// ProjectStep is one DAG node plus the live state of its task
// (TaskState/Assignee empty while pending: no task exists yet).
type ProjectStep struct {
	ProjectID  string
	StepID     string
	Position   int
	Title      string
	Member     string
	Candidates []string
	DependsOn  []string
	TaskID     string
	State      string
	TaskState  TaskState
	Assignee   string
	StartedAt  *time.Time
	AcceptedAt *time.Time
}

// ProjectCheckpoint is one append-only progress snapshot.
type ProjectCheckpoint struct {
	Seq           int
	Kind          string
	StepID        string
	AcceptedCount int
	TotalCount    int
	Detail        string
	Actor         string
	CreatedAt     time.Time
}

// ProjectRollup is the owner-facing progress summary, computed
// from the records. BlockedSteps names pending steps that cannot
// start until a dependency recovers or an assignee is fixed.
type ProjectRollup struct {
	Total        int
	Accepted     int
	InFlight     int
	Ready        int
	Waiting      int
	Blocked      int
	Percent      int
	ReadySteps   []string
	BlockedSteps []string
}

// ProjectDetail is a project with its steps, checkpoints, roll-up.
type ProjectDetail struct {
	Project     Project
	Steps       []ProjectStep
	Checkpoints []ProjectCheckpoint
	Rollup      ProjectRollup
}

// ProjectStepParams is one step of a new project. Member set means
// a named assignment; Member empty puts the step in the available
// queue (Candidates optional) when it activates. AssignPayload is
// the validated task.assign brief, stored verbatim so activation
// after a restart sends exactly the recorded work.
type ProjectStepParams struct {
	StepID        string
	Member        string
	Candidates    []string
	DependsOn     []string
	AssignPayload []byte
}

// CreateProjectParams is a new project spec. The same ID with the
// identical spec is an idempotent retry; the same ID with a
// different spec is a conflict.
type CreateProjectParams struct {
	ID    string
	Title string
	Goal  string
	Actor string
	Steps []ProjectStepParams
}

// ReconcileResult reports what one reconcile pass changed: steps
// whose acceptance was newly checkpointed, steps newly started
// (their assign envelopes are the service's to send), and whether
// the project completed in this pass.
type ReconcileResult struct {
	Detail        ProjectDetail
	NewlyAccepted []string
	Started       []ProjectStep
	Completed     bool
}

func projectTaskID(projectID, stepID string) string {
	return projectID + ":" + stepID
}

// validateProjectSpec checks the DAG shape and every step brief
// before anything is recorded: ids, uniqueness, known acyclic
// dependencies, strict assign payloads whose mode matches the
// member/candidates shape. Member eligibility needs the roster
// and is checked in the create transaction.
func validateProjectSpec(params CreateProjectParams) ([]task.Assign, error) {
	if !projectIDPattern.MatchString(params.ID) {
		return nil, fmt.Errorf("store: project id %q must match %s", params.ID, projectIDPattern)
	}
	if strings.TrimSpace(params.Title) == "" || len(params.Title) > task.MaxTitleBytes {
		return nil, fmt.Errorf("store: project title must be 1..%d bytes", task.MaxTitleBytes)
	}
	if strings.TrimSpace(params.Goal) == "" || len(params.Goal) > task.MaxGoalBytes {
		return nil, fmt.Errorf("store: project goal must be 1..%d bytes", task.MaxGoalBytes)
	}
	if strings.TrimSpace(params.Actor) == "" {
		return nil, fmt.Errorf("store: project actor is required")
	}
	if len(params.Steps) == 0 || len(params.Steps) > MaxProjectSteps {
		return nil, fmt.Errorf("store: project needs 1..%d steps, got %d", MaxProjectSteps, len(params.Steps))
	}
	assigns := make([]task.Assign, len(params.Steps))
	seen := map[string]bool{}
	for i, step := range params.Steps {
		if !stepIDPattern.MatchString(step.StepID) {
			return nil, fmt.Errorf("store: step id %q must match %s", step.StepID, stepIDPattern)
		}
		if seen[step.StepID] {
			return nil, fmt.Errorf("store: duplicate step id %q", step.StepID)
		}
		seen[step.StepID] = true
		if len(step.DependsOn) > MaxStepDeps {
			return nil, fmt.Errorf("store: step %s has %d dependencies, cap is %d",
				step.StepID, len(step.DependsOn), MaxStepDeps)
		}
		assign, err := task.ParseAssign(step.AssignPayload)
		if err != nil {
			return nil, fmt.Errorf("store: step %s brief: %w", step.StepID, err)
		}
		mode := task.ModeAvailable
		if step.Member != "" {
			mode = task.ModeNamed
		}
		if assign.AssignmentMode != mode {
			return nil, fmt.Errorf("store: step %s assignment_mode %q does not match %s step",
				step.StepID, assign.AssignmentMode, mode)
		}
		if step.Member != "" && len(step.Candidates) > 0 {
			return nil, fmt.Errorf("store: step %s names a member and candidates; pick one", step.StepID)
		}
		assigns[i] = assign
	}
	for _, step := range params.Steps {
		deps := map[string]bool{}
		for _, dep := range step.DependsOn {
			if dep == step.StepID {
				return nil, fmt.Errorf("store: step %s depends on itself", step.StepID)
			}
			if !seen[dep] {
				return nil, fmt.Errorf("store: step %s depends on unknown step %q", step.StepID, dep)
			}
			if deps[dep] {
				return nil, fmt.Errorf("store: step %s lists dependency %q twice", step.StepID, dep)
			}
			deps[dep] = true
		}
	}
	// Acyclicity (Kahn): every step must become reachable from the
	// roots; leftovers are a cycle, and a cycle can never start.
	indegree := map[string]int{}
	dependents := map[string][]string{}
	for _, step := range params.Steps {
		indegree[step.StepID] = len(step.DependsOn)
		for _, dep := range step.DependsOn {
			dependents[dep] = append(dependents[dep], step.StepID)
		}
	}
	queue := []string{}
	for id, deg := range indegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	visited := 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range dependents[id] {
			indegree[next]--
			if indegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(params.Steps) {
		return nil, fmt.Errorf("store: project steps contain a dependency cycle")
	}
	return assigns, nil
}

// projectSpecHash fingerprints the normalized spec for idempotent
// create: dependency/candidate order is not significant, step
// order and briefs are.
func projectSpecHash(params CreateProjectParams) string {
	return projectSpecHashForm(params, specCurrent)
}

// legacyProjectSpecHash fingerprints the spec as pre-contract code
// stored it: step payloads without the deterministic default
// contract the maestro now fills (ADR-0008). A retry of a project
// created before the contract layer matches this form and stays
// idempotent instead of conflicting with itself. A step whose
// contract is not the default keeps it in both forms, so a
// genuinely different contract still conflicts.
func legacyProjectSpecHash(params CreateProjectParams) string {
	return projectSpecHashForm(params, specLegacyNoContract)
}

// preEffectsProjectSpecHash fingerprints the spec as ADR-0008-era
// code stored it: contracts present but without allowed_effects
// (ADR-0009 phase 1 fills the default effects in). A retry of a
// project created before phase 1 matches this form.
func preEffectsProjectSpecHash(params CreateProjectParams) string {
	return projectSpecHashForm(params, specLegacyNoEffects)
}

type specForm int

const (
	specCurrent specForm = iota
	specLegacyNoContract
	specLegacyNoEffects
)

func projectSpecHashForm(params CreateProjectParams, form specForm) string {
	type stepSpec struct {
		StepID     string   `json:"step_id"`
		Member     string   `json:"member"`
		Candidates []string `json:"candidates"`
		DependsOn  []string `json:"depends_on"`
		Payload    string   `json:"payload"`
	}
	spec := struct {
		Title string     `json:"title"`
		Goal  string     `json:"goal"`
		Steps []stepSpec `json:"steps"`
	}{Title: params.Title, Goal: params.Goal}
	for _, step := range params.Steps {
		candidates := append([]string(nil), step.Candidates...)
		deps := append([]string(nil), step.DependsOn...)
		sort.Strings(candidates)
		sort.Strings(deps)
		spec.Steps = append(spec.Steps, stepSpec{
			StepID: step.StepID, Member: step.Member,
			Candidates: candidates, DependsOn: deps,
			Payload: specPayload(params.ID, step, form),
		})
	}
	raw, _ := json.Marshal(spec)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func specPayload(projectID string, step ProjectStepParams, form specForm) string {
	if form == specCurrent {
		return string(step.AssignPayload)
	}
	assign, err := task.ParseAssign(step.AssignPayload)
	if err != nil || assign.Contract == nil {
		return string(step.AssignPayload)
	}
	if form == specLegacyNoEffects {
		// Strip only the default effects phase 1 fills in; a
		// contract declaring other effects keeps them, so a
		// genuinely different declaration still conflicts.
		def := task.DefaultAllowedEffects()
		effects := assign.Contract.AllowedEffects
		if len(effects) != len(def) {
			return string(step.AssignPayload)
		}
		for i := range def {
			if effects[i] != def[i] {
				return string(step.AssignPayload)
			}
		}
		contract := *assign.Contract
		contract.AllowedEffects = nil
		assign.Contract = &contract
		raw, err := json.Marshal(assign)
		if err != nil {
			return string(step.AssignPayload)
		}
		return string(raw)
	}
	normalized, err := assign.Contract.Normalize()
	if err != nil || !contractsEqual(normalized,
		task.DefaultContract(projectTaskID(projectID, step.StepID))) {
		return string(step.AssignPayload)
	}
	assign.Contract = nil
	raw, err := json.Marshal(assign)
	if err != nil {
		return string(step.AssignPayload)
	}
	return string(raw)
}

func contractsEqual(a, b task.Contract) bool {
	rawA, errA := json.Marshal(a)
	rawB, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(rawA) == string(rawB)
}

// CreateProject records the project, its steps, and the created
// checkpoint in one transaction. No step task is created here:
// activation is ReconcileProject's job, so creation and first
// activation are separately retryable after a crash. Named
// members and candidates are eligibility-checked now (a typo
// fails at creation, not weeks later at activation), and a
// pre-existing task with a step's deterministic ID is a collision
// — never silently adopted as the step.
func (s *Store) CreateProject(params CreateProjectParams, now time.Time) (ProjectDetail, error) {
	if err := requireNow(now); err != nil {
		return ProjectDetail{}, err
	}
	assigns, err := validateProjectSpec(params)
	if err != nil {
		return ProjectDetail{}, err
	}
	specHash := projectSpecHash(params)
	var detail ProjectDetail
	err = s.withTxAudited(func(tx *sql.Tx) error {
		var existingHash string
		err := tx.QueryRow(`SELECT spec_hash FROM projects WHERE project_id = ?`,
			params.ID).Scan(&existingHash)
		if err == nil {
			if existingHash != specHash &&
				existingHash != legacyProjectSpecHash(params) &&
				existingHash != preEffectsProjectSpecHash(params) {
				return &rejection{fmt.Errorf("%w: %s", ErrProjectExists, params.ID)}
			}
			detail, err = loadProjectTx(tx, params.ID)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := checkActiveProjectQuotaTx(tx, params.Actor, params.ID, now); err != nil {
			return err
		}
		for i, step := range params.Steps {
			if step.Member != "" {
				if _, err := eligibleMemberTx(tx, step.Member, assigns[i].Sensitivity, true); err != nil {
					return &rejection{fmt.Errorf("store: step %s: %w", step.StepID, err)}
				}
			}
			for _, candidate := range step.Candidates {
				if _, err := eligibleMemberTx(tx, candidate, assigns[i].Sensitivity, false); err != nil {
					return &rejection{fmt.Errorf("store: step %s candidate: %w", step.StepID, err)}
				}
			}
			if _, exists, err := getTaskTx(tx, projectTaskID(params.ID, step.StepID)); err != nil {
				return err
			} else if exists {
				return &rejection{fmt.Errorf("%w: %s (step %s of project %s)",
					ErrTaskExists, projectTaskID(params.ID, step.StepID), step.StepID, params.ID)}
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO projects (project_id, title, goal, state, spec_hash,
				created_by, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			params.ID, params.Title, params.Goal, string(ProjectActive), specHash,
			params.Actor, nanos(now), nanos(now)); err != nil {
			return err
		}
		for i, step := range params.Steps {
			if _, err := tx.Exec(
				`INSERT INTO project_steps (project_id, step_id, position, title,
					member, candidates, assign_payload, task_id, state)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				params.ID, step.StepID, i, assigns[i].Title, step.Member,
				marshalNames(step.Candidates), step.AssignPayload,
				projectTaskID(params.ID, step.StepID), StepPending); err != nil {
				return err
			}
			for _, dep := range step.DependsOn {
				if _, err := tx.Exec(
					`INSERT INTO project_step_deps (project_id, step_id, depends_on_step_id)
					 VALUES (?, ?, ?)`, params.ID, step.StepID, dep); err != nil {
					return err
				}
			}
		}
		if _, err := appendCheckpointTx(tx, params.ID, CheckpointCreated, "",
			0, len(params.Steps), "", params.Actor, now); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, params.Actor, "project.created", params.ID,
			map[string]any{"title": params.Title, "steps": len(params.Steps)}, now); err != nil {
			return err
		}
		detail, err = loadProjectTx(tx, params.ID)
		return err
	})
	return detail, err
}

func appendCheckpointTx(tx *sql.Tx, projectID, kind, stepID string,
	accepted, total int, detail, actor string, now time.Time) (ProjectCheckpoint, error) {
	var seq int
	if err := tx.QueryRow(
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM project_checkpoints WHERE project_id = ?`,
		projectID).Scan(&seq); err != nil {
		return ProjectCheckpoint{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO project_checkpoints (project_id, seq, kind, step_id,
			accepted_count, total_count, detail, actor, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		projectID, seq, kind, stepID, accepted, total, detail, actor, nanos(now)); err != nil {
		return ProjectCheckpoint{}, err
	}
	return ProjectCheckpoint{
		Seq: seq, Kind: kind, StepID: stepID, AcceptedCount: accepted,
		TotalCount: total, Detail: detail, Actor: actor, CreatedAt: now.UTC(),
	}, nil
}

// loadProjectTx reads the whole project record inside tx and
// computes the roll-up, including activation-blocked ready steps
// (assignee revoked/unknown/unconfirmed since creation).
func loadProjectTx(tx *sql.Tx, projectID string) (ProjectDetail, error) {
	var detail ProjectDetail
	var created, updated int64
	var completed sql.NullInt64
	err := tx.QueryRow(
		`SELECT project_id, title, goal, state, created_by, created_at,
			updated_at, completed_at, cancelled_reason
		 FROM projects WHERE project_id = ?`, projectID).Scan(
		&detail.Project.ID, &detail.Project.Title, &detail.Project.Goal,
		&detail.Project.State, &detail.Project.CreatedBy, &created, &updated,
		&completed, &detail.Project.CancelledReason)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectDetail{}, fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
	}
	if err != nil {
		return ProjectDetail{}, err
	}
	detail.Project.CreatedAt = fromNanos(created)
	detail.Project.UpdatedAt = fromNanos(updated)
	detail.Project.CompletedAt = nullNanos(completed)

	rows, err := tx.Query(
		`SELECT s.step_id, s.position, s.title, s.member, s.candidates,
			s.task_id, s.state, s.started_at, s.accepted_at,
			COALESCE(t.state, ''), COALESCE(t.assignee, '')
		 FROM project_steps s LEFT JOIN tasks t ON t.task_id = s.task_id
		 WHERE s.project_id = ? ORDER BY s.position`, projectID)
	if err != nil {
		return ProjectDetail{}, err
	}
	for rows.Next() {
		var step ProjectStep
		var candidates string
		var started, accepted sql.NullInt64
		step.ProjectID = projectID
		if err := rows.Scan(&step.StepID, &step.Position, &step.Title, &step.Member,
			&candidates, &step.TaskID, &step.State, &started, &accepted,
			&step.TaskState, &step.Assignee); err != nil {
			rows.Close()
			return ProjectDetail{}, err
		}
		if err := json.Unmarshal([]byte(candidates), &step.Candidates); err != nil {
			rows.Close()
			return ProjectDetail{}, err
		}
		step.StartedAt = nullNanos(started)
		step.AcceptedAt = nullNanos(accepted)
		detail.Steps = append(detail.Steps, step)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ProjectDetail{}, err
	}

	depRows, err := tx.Query(
		`SELECT step_id, depends_on_step_id FROM project_step_deps
		 WHERE project_id = ? ORDER BY step_id, depends_on_step_id`, projectID)
	if err != nil {
		return ProjectDetail{}, err
	}
	deps := map[string][]string{}
	for depRows.Next() {
		var stepID, dep string
		if err := depRows.Scan(&stepID, &dep); err != nil {
			depRows.Close()
			return ProjectDetail{}, err
		}
		deps[stepID] = append(deps[stepID], dep)
	}
	depRows.Close()
	if err := depRows.Err(); err != nil {
		return ProjectDetail{}, err
	}
	for i := range detail.Steps {
		detail.Steps[i].DependsOn = deps[detail.Steps[i].StepID]
	}

	cpRows, err := tx.Query(
		`SELECT seq, kind, step_id, accepted_count, total_count, detail, actor, created_at
		 FROM project_checkpoints WHERE project_id = ? ORDER BY seq`, projectID)
	if err != nil {
		return ProjectDetail{}, err
	}
	for cpRows.Next() {
		var cp ProjectCheckpoint
		var at int64
		if err := cpRows.Scan(&cp.Seq, &cp.Kind, &cp.StepID, &cp.AcceptedCount,
			&cp.TotalCount, &cp.Detail, &cp.Actor, &at); err != nil {
			cpRows.Close()
			return ProjectDetail{}, err
		}
		cp.CreatedAt = fromNanos(at)
		detail.Checkpoints = append(detail.Checkpoints, cp)
	}
	cpRows.Close()
	if err := cpRows.Err(); err != nil {
		return ProjectDetail{}, err
	}

	rollup, err := computeRollupTx(tx, detail)
	if err != nil {
		return ProjectDetail{}, err
	}
	detail.Rollup = rollup
	return detail, nil
}

// terminalBadTask reports a task state that will never become
// accepted without maestro/owner recovery (reassign a rejected
// step, resolve an outcome): dependents wait, visibly blocked.
func terminalBadTask(state TaskState) bool {
	switch state {
	case TaskRejected, TaskCancelled, TaskOutcomeResolved:
		return true
	}
	return false
}

func computeRollupTx(tx *sql.Tx, detail ProjectDetail) (ProjectRollup, error) {
	rollup := ProjectRollup{Total: len(detail.Steps)}
	byID := map[string]ProjectStep{}
	for _, step := range detail.Steps {
		byID[step.StepID] = step
	}
	for _, step := range detail.Steps {
		switch step.State {
		case StepAccepted:
			rollup.Accepted++
		case StepStarted:
			rollup.InFlight++
		case StepPending:
			ready, blocked := true, false
			for _, dep := range step.DependsOn {
				depStep := byID[dep]
				if depStep.State != StepAccepted {
					ready = false
				}
				if terminalBadTask(depStep.TaskState) {
					blocked = true
				}
			}
			if ready && detail.Project.State == ProjectActive {
				startable, err := stepStartableTx(tx, step)
				if err != nil {
					return ProjectRollup{}, err
				}
				if !startable {
					blocked = true
					ready = false
				}
			}
			switch {
			case blocked:
				rollup.Blocked++
				rollup.BlockedSteps = append(rollup.BlockedSteps, step.StepID)
			case ready:
				rollup.Ready++
				rollup.ReadySteps = append(rollup.ReadySteps, step.StepID)
			default:
				rollup.Waiting++
			}
		}
	}
	if rollup.Total > 0 {
		rollup.Percent = rollup.Accepted * 100 / rollup.Total
	}
	return rollup, nil
}

// stepStartableTx checks the step's assignee/candidates can still
// take work at activation time. A member revoked or (for
// sensitive work) unconfirmed since project creation blocks the
// step visibly instead of failing the whole reconcile.
func stepStartableTx(tx *sql.Tx, step ProjectStep) (bool, error) {
	var payload []byte
	err := tx.QueryRow(
		`SELECT assign_payload FROM project_steps WHERE project_id = ? AND step_id = ?`,
		step.ProjectID, step.StepID).Scan(&payload)
	if err != nil {
		return false, err
	}
	assign, err := task.ParseAssign(payload)
	if err != nil {
		return false, err
	}
	if step.Member != "" {
		if _, err := eligibleMemberTx(tx, step.Member, assign.Sensitivity, true); err != nil {
			return false, nil
		}
		return true, nil
	}
	for _, candidate := range step.Candidates {
		if _, err := eligibleMemberTx(tx, candidate, assign.Sensitivity, false); err != nil {
			return false, nil
		}
	}
	return true, nil
}

// GetProject returns one project with steps, checkpoints, roll-up.
func (s *Store) GetProject(projectID string) (ProjectDetail, bool, error) {
	var detail ProjectDetail
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		detail, err = loadProjectTx(tx, projectID)
		return err
	})
	if errors.Is(err, ErrProjectNotFound) {
		return ProjectDetail{}, false, nil
	}
	return detail, err == nil, err
}

// ListProjects returns projects oldest first, optionally by state.
func (s *Store) ListProjects(state ProjectState) ([]ProjectDetail, error) {
	s.mu.Lock()
	rows, err := s.db.Query(`SELECT project_id FROM projects
		WHERE (? = '' OR state = ?) ORDER BY created_at, project_id`,
		string(state), string(state))
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			s.mu.Unlock()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	s.mu.Unlock()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var details []ProjectDetail
	for _, id := range ids {
		detail, found, err := s.GetProject(id)
		if err != nil {
			return nil, err
		}
		if found {
			details = append(details, detail)
		}
	}
	return details, nil
}

// ProjectForTask names the project step a task belongs to, if any.
func (s *Store) ProjectForTask(taskID string) (projectID, stepID string, found bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.QueryRow(
		`SELECT project_id, step_id FROM project_steps WHERE task_id = ?`,
		taskID).Scan(&projectID, &stepID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return projectID, stepID, err == nil, err
}

// ReconcileProject is the resume/advance pass, one transaction:
//
//  1. sync: started steps whose task is review-accepted become
//     accepted, each with its checkpoint (exactly once — the step
//     state transition guards it);
//  2. completion: all steps accepted completes the project with
//     its checkpoint;
//  3. activation (active projects only): pending steps whose
//     dependencies are all accepted get their task record created
//     and are marked started, atomically. A step whose assignee
//     can no longer take work stays pending and shows blocked in
//     the roll-up; it never blocks the other steps or the sync.
//
// A cancelled project still syncs acceptance (the record stays
// truthful) but never activates another step.
func (s *Store) ReconcileProject(projectID, actor string, now time.Time) (ReconcileResult, error) {
	if err := requireNow(now); err != nil {
		return ReconcileResult{}, err
	}
	if strings.TrimSpace(actor) == "" {
		return ReconcileResult{}, fmt.Errorf("store: reconcile actor is required")
	}
	var result ReconcileResult
	err := s.withTxAudited(func(tx *sql.Tx) error {
		detail, err := loadProjectTx(tx, projectID)
		if err != nil {
			return &rejection{err}
		}
		total := len(detail.Steps)
		accepted := 0
		for _, step := range detail.Steps {
			if step.State == StepAccepted {
				accepted++
			}
		}
		// 1. Sync acceptance.
		for i := range detail.Steps {
			step := &detail.Steps[i]
			if step.State != StepStarted || step.TaskState != TaskAccepted {
				continue
			}
			if _, err := tx.Exec(
				`UPDATE project_steps SET state = ?, accepted_at = ?
				 WHERE project_id = ? AND step_id = ? AND state = ?`,
				StepAccepted, nanos(now), projectID, step.StepID, StepStarted); err != nil {
				return err
			}
			step.State = StepAccepted
			accepted++
			result.NewlyAccepted = append(result.NewlyAccepted, step.StepID)
			if _, err := appendCheckpointTx(tx, projectID, CheckpointStepAccepted,
				step.StepID, accepted, total, "", actor, now); err != nil {
				return err
			}
			if _, err := appendAuditTx(tx, actor, "project.step_accepted", projectID,
				map[string]any{"step": step.StepID, "task": step.TaskID,
					"accepted": accepted, "total": total}, now); err != nil {
				return err
			}
		}
		// 2. Completion.
		if detail.Project.State == ProjectActive && accepted == total {
			if _, err := tx.Exec(
				`UPDATE projects SET state = ?, completed_at = ?, updated_at = ?
				 WHERE project_id = ?`,
				string(ProjectCompleted), nanos(now), nanos(now), projectID); err != nil {
				return err
			}
			detail.Project.State = ProjectCompleted
			result.Completed = true
			if _, err := appendCheckpointTx(tx, projectID, CheckpointCompleted, "",
				accepted, total, "", actor, now); err != nil {
				return err
			}
			if _, err := appendAuditTx(tx, actor, "project.completed", projectID,
				map[string]any{"steps": total}, now); err != nil {
				return err
			}
		}
		// 3. Activation.
		if detail.Project.State == ProjectActive {
			acceptedSteps := map[string]bool{}
			for _, step := range detail.Steps {
				if step.State == StepAccepted {
					acceptedSteps[step.StepID] = true
				}
			}
			for i := range detail.Steps {
				step := &detail.Steps[i]
				if step.State != StepPending {
					continue
				}
				ready := true
				for _, dep := range step.DependsOn {
					if !acceptedSteps[dep] {
						ready = false
						break
					}
				}
				if !ready {
					continue
				}
				startable, err := stepStartableTx(tx, *step)
				if err != nil {
					return err
				}
				if !startable {
					continue // visible as blocked in the roll-up
				}
				var payload []byte
				if err := tx.QueryRow(
					`SELECT assign_payload FROM project_steps
					 WHERE project_id = ? AND step_id = ?`,
					projectID, step.StepID).Scan(&payload); err != nil {
					return err
				}
				assign, err := task.ParseAssign(payload)
				if err != nil {
					return err
				}
				var deadline *time.Time
				if assign.Deadline != "" {
					parsed, err := time.Parse(time.RFC3339, assign.Deadline)
					if err != nil {
						return err
					}
					deadline = &parsed
				}
				created, err := createTaskTx(tx, CreateTaskParams{
					ID: step.TaskID, Title: assign.Title, Mode: assign.AssignmentMode,
					Assignee: step.Member, Candidates: step.Candidates,
					Sensitivity:          assign.Sensitivity,
					ClassificationReason: assign.ClassificationReason,
					SensitiveActions:     assign.SensitiveActions,
					SideEffectClass:      assign.SideEffectClass,
					AssignPayload:        payload, Deadline: deadline, Actor: actor,
				}, now)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(
					`UPDATE project_steps SET state = ?, started_at = ?
					 WHERE project_id = ? AND step_id = ? AND state = ?`,
					StepStarted, nanos(now), projectID, step.StepID, StepPending); err != nil {
					return err
				}
				step.State = StepStarted
				step.TaskState = created.State
				step.Assignee = created.Assignee
				startedAt := now.UTC()
				step.StartedAt = &startedAt
				result.Started = append(result.Started, *step)
				if _, err := appendAuditTx(tx, actor, "project.step_started", projectID,
					map[string]any{"step": step.StepID, "task": step.TaskID,
						"assignee": created.Assignee, "state": string(created.State),
						"depends_on": step.DependsOn}, now); err != nil {
					return err
				}
			}
		}
		if len(result.NewlyAccepted) > 0 || len(result.Started) > 0 || result.Completed {
			if _, err := tx.Exec(
				`UPDATE projects SET updated_at = ? WHERE project_id = ?`,
				nanos(now), projectID); err != nil {
				return err
			}
		}
		detail, err = loadProjectTx(tx, projectID)
		if err != nil {
			return err
		}
		result.Detail = detail
		return nil
	})
	return result, err
}

// ReconcileAllProjects reconciles every non-completed project
// (cancelled ones sync acceptance only). This is the maestro
// restart / periodic resume pass.
func (s *Store) ReconcileAllProjects(actor string, now time.Time) ([]ReconcileResult, error) {
	projects, err := s.ListProjects("")
	if err != nil {
		return nil, err
	}
	var results []ReconcileResult
	for _, detail := range projects {
		if detail.Project.State == ProjectCompleted {
			continue
		}
		result, err := s.ReconcileProject(detail.Project.ID, actor, now)
		if err != nil {
			return results, err
		}
		results = append(results, result)
	}
	return results, nil
}

// RecordProjectCheckpoint writes a manual progress snapshot with
// the current roll-up counts.
func (s *Store) RecordProjectCheckpoint(projectID, actor, detail string, now time.Time) (ProjectCheckpoint, error) {
	if err := requireNow(now); err != nil {
		return ProjectCheckpoint{}, err
	}
	if strings.TrimSpace(detail) == "" || len(detail) > 512 {
		return ProjectCheckpoint{}, fmt.Errorf("store: checkpoint detail must be 1..512 bytes")
	}
	var cp ProjectCheckpoint
	err := s.withTxAudited(func(tx *sql.Tx) error {
		project, err := loadProjectTx(tx, projectID)
		if err != nil {
			return &rejection{err}
		}
		cp, err = appendCheckpointTx(tx, projectID, CheckpointManual, "",
			project.Rollup.Accepted, project.Rollup.Total, detail, actor, now)
		if err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "project.checkpoint", projectID,
			map[string]any{"seq": cp.Seq, "accepted": cp.AcceptedCount,
				"total": cp.TotalCount, "detail": detail}, now)
		return err
	})
	return cp, err
}

// CancelProject stops activation permanently, with reason and a
// checkpoint. In-flight step tasks keep their own lifecycle (the
// service notifies/cancels them through the task record); pending
// steps never start, even if an in-flight step is later accepted.
func (s *Store) CancelProject(projectID, actor, reason string, now time.Time) (ProjectDetail, error) {
	if err := requireNow(now); err != nil {
		return ProjectDetail{}, err
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ProjectDetail{}, fmt.Errorf("store: project cancel requires a reason of at most 512 bytes")
	}
	var detail ProjectDetail
	err := s.withTxAudited(func(tx *sql.Tx) error {
		var err error
		detail, err = loadProjectTx(tx, projectID)
		if err != nil {
			return &rejection{err}
		}
		if detail.Project.State != ProjectActive {
			return &rejection{fmt.Errorf("%w: project %s is %s",
				ErrProjectState, projectID, detail.Project.State)}
		}
		if _, err := tx.Exec(
			`UPDATE projects SET state = ?, cancelled_reason = ?, updated_at = ?
			 WHERE project_id = ?`,
			string(ProjectCancelled), reason, nanos(now), projectID); err != nil {
			return err
		}
		if _, err := appendCheckpointTx(tx, projectID, CheckpointCancelled, "",
			detail.Rollup.Accepted, detail.Rollup.Total, reason, actor, now); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, actor, "project.cancelled", projectID,
			map[string]any{"reason": reason, "accepted": detail.Rollup.Accepted,
				"total": detail.Rollup.Total}, now); err != nil {
			return err
		}
		detail, err = loadProjectTx(tx, projectID)
		return err
	})
	return detail, err
}
