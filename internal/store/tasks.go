package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Task lifecycle states (Task 7). The maestro store is the record:
// every transition is audited with actor and reason, and no
// transition happens off-record (the service does not accept lifecycle
// mail that sits outside the maestro).
//
//	available            in the available queue, awaiting dispatch
//	assigned             offered to a named member, awaiting accept
//	running              accepted; the member's one running task
//	awaiting_review      result submitted, review round open (Task 8)
//	awaiting_tiebreak    split verdicts; maestro decides (Task 8)
//	repair               returned to the executor with findings (Task 8)
//	noted to the maestro_owner      repair cap reached; owner decides (Task 8)
//	rejected             review rejected the result (Task 8)
//	accepted             first review-accepted result won (terminal)
//	awaiting_assignment  declined / resolved-not-happened; maestro reassigns
//	stuck                noted to the maestro before any reassignment
//	outcome_unknown      never-auto-retry fate unresolved; blocks reassign
//	outcome_resolved     never-auto-retry confirmed happened (terminal)
//	awaiting_owner_approval sensitive work parked at the owner gate (Task 9)
//	paused_owner         stopped by owner intervention, direct or relayed (Task 9)
//	cancelled            maestro/owner cancelled (terminal)
//
// awaiting_owner_approval and paused_owner carry PausedFrom: the
// lifecycle state to return to when the gate/pause releases. A
// paused task keeps occupying its member when PausedFrom was
// running/repair (or stuck from there), so no second task starts
// under a stopped plan.
type TaskState string

const (
	TaskAvailable             TaskState = "available"
	TaskAssigned              TaskState = "assigned"
	TaskRunning               TaskState = "running"
	TaskAwaitingReview        TaskState = "awaiting_review"
	TaskAwaitingTieBreak      TaskState = "awaiting_tiebreak"
	TaskRepair                TaskState = "repair"
	TaskEscalatedOwner        TaskState = "escalated_owner"
	TaskRejected              TaskState = "rejected"
	TaskAccepted              TaskState = "accepted"
	TaskAwaitingAssignment    TaskState = "awaiting_assignment"
	TaskStuck                 TaskState = "stuck"
	TaskOutcomeUnknown        TaskState = "outcome_unknown"
	TaskOutcomeResolved       TaskState = "outcome_resolved"
	TaskAwaitingOwnerApproval TaskState = "awaiting_owner_approval"
	TaskPausedOwner           TaskState = "paused_owner"
	TaskCancelled             TaskState = "cancelled"
)

// Result dispositions in the append-only task_results log. A late
// result (after reassignment, after a pending result, after
// acceptance) is logged and never substitutes; a rejected result
// (unknown task, stranger, no accept) is logged with its decline.
const (
	ResultPendingReview   = "pending_review"
	ResultAccepted        = "accepted"
	ResultLate            = "late"
	ResultRejected        = "rejected"
	ResultRepairRequested = "repair_requested"
	ResultReviewRejected  = "review_rejected"
	// ResultReturnedUnverified is a result the verification gate
	// returned (ADR-0008): missing/invalid evidence, context
	// mismatch, or an honest structured error. The task does not
	// complete; it stays running/repair for a corrected result,
	// and the return is logged in false_commits with its code.
	// An honest error is recorded there but is not a false
	// commit (see store contract.go).
	ResultReturnedUnverified = "returned_unverified"
)

// OutcomeResolution is how a never-auto-retry unknown fate was
// settled by the maestro/owner. Reassignment stays blocked until
// one of these is recorded with actor and reason.
type OutcomeResolution string

const (
	OutcomeHappened     OutcomeResolution = "happened"
	OutcomeDidNotHappen OutcomeResolution = "did_not_happen"
)

var (
	ErrTaskNotFound   = errors.New("store: task not found")
	ErrTaskExists     = errors.New("store: task already exists")
	ErrTaskTransition = errors.New("store: task transition not allowed from current state")
	// ErrOutcomeUnknown blocks reassignment/resume/cancel of a
	// never-auto-retry task whose first attempt's fate is
	// unresolved: retrying could double-send, double-pay, or
	// double-delete.
	ErrOutcomeUnknown = errors.New("store: never-auto-retry outcome unknown; resolve it before reassignment")
)

// Task is one lifecycle record. AssignPayload is the
// maestro-originated brief, kept verbatim so reassignment resends
// exactly the same work; it is sealed on the wire and never
// audited (audit details carry metadata only).
type Task struct {
	ID                       string
	Title                    string
	Mode                     task.AssignmentMode
	Sensitivity              task.Sensitivity
	SideEffectClass          task.SideEffectClass
	State                    TaskState
	Assignee                 string
	Candidates               []string
	Excluded                 []string
	PastAssignees            []string
	Attempt                  int
	AssignPayload            []byte
	Deadline                 *time.Time
	CreatedAt                time.Time
	UpdatedAt                time.Time
	AssignedAt               *time.Time
	AcceptedAt               *time.Time
	LastProgressAt           *time.Time
	StuckAt                  *time.Time
	StuckReason              string
	StuckFrom                TaskState
	ResultEnvelopeID         string
	AcceptedResultEnvelopeID string
	OutcomeResolution        OutcomeResolution
	// RepairRounds counts repair rounds ordered so far (Task 8);
	// at MaxRepairRounds the next repair outcome notes to the maestro to
	// the owner instead of ordering another round.
	RepairRounds int
	// Owner gates (Task 9): the recorded classification, the
	// approved-list actions the task carries, the current gate
	// state/request, and the pause bookkeeping. PlanRevision
	// moves when the plan changes under the member (narrowing
	// resume); lifecycle replies answering an older revision
	// are stale and not accepted.
	ClassificationReason string
	SensitiveActions     []task.SensitiveAction
	OwnerApprovalState   task.OwnerApprovalState
	OwnerApprovalID      string
	PausedFrom           TaskState
	PauseSource          string
	PauseReason          string
	NarrowedScope        string
	PlanRevision         int
	// ClosedAt is when the task entered a purgeable terminal
	// state (accepted/cancelled/outcome_resolved), nil while it
	// is still live work. Evidence retention and participant
	// access expiry count from here (ADR-0013); leaving a
	// terminal state (where the lifecycle allows it) clears it.
	ClosedAt *time.Time
}

// TaskResultRecord is one submitted result envelope and what the
// lifecycle did with it.
type TaskResultRecord struct {
	TaskID      string
	EnvelopeID  string
	From        string
	Disposition string
	At          time.Time
}

// CreateTaskParams is a new assignment. Named mode requires
// Assignee; available mode takes optional Candidates (empty = any
// eligible member) and waits for dispatch.
type CreateTaskParams struct {
	ID                   string
	Title                string
	Mode                 task.AssignmentMode
	Assignee             string
	Candidates           []string
	Sensitivity          task.Sensitivity
	ClassificationReason string
	SensitiveActions     []task.SensitiveAction
	SideEffectClass      task.SideEffectClass
	AssignPayload        []byte
	Deadline             *time.Time
	Actor                string
}

const taskColumns = `task_id, title, mode, sensitivity, side_effect_class,
	state, assignee, candidates, excluded, past_assignees, attempt,
	assign_payload, deadline, created_at, updated_at, assigned_at,
	accepted_at, last_progress_at, stuck_at, stuck_reason, stuck_from,
	result_envelope_id, accepted_result_envelope_id, outcome_resolution,
	repair_rounds, classification_reason, sensitive_actions,
	owner_approval_state, owner_approval_id, paused_from, pause_source,
	pause_reason, narrowed_scope, plan_revision, closed_at`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var candidates, excluded, past, sensitiveActions string
	var deadline, assigned, accepted, progress, stuck, closed sql.NullInt64
	var created, updated int64
	err := row.Scan(&t.ID, &t.Title, &t.Mode, &t.Sensitivity, &t.SideEffectClass,
		&t.State, &t.Assignee, &candidates, &excluded, &past, &t.Attempt,
		&t.AssignPayload, &deadline, &created, &updated, &assigned,
		&accepted, &progress, &stuck, &t.StuckReason, &t.StuckFrom,
		&t.ResultEnvelopeID, &t.AcceptedResultEnvelopeID, &t.OutcomeResolution,
		&t.RepairRounds, &t.ClassificationReason, &sensitiveActions,
		&t.OwnerApprovalState, &t.OwnerApprovalID, &t.PausedFrom,
		&t.PauseSource, &t.PauseReason, &t.NarrowedScope, &t.PlanRevision, &closed)
	if err != nil {
		return Task{}, err
	}
	for _, pair := range []struct {
		raw string
		dst *[]string
	}{{candidates, &t.Candidates}, {excluded, &t.Excluded}, {past, &t.PastAssignees}} {
		if err := json.Unmarshal([]byte(pair.raw), pair.dst); err != nil {
			return Task{}, fmt.Errorf("store: task %s member list: %w", t.ID, err)
		}
	}
	if err := json.Unmarshal([]byte(sensitiveActions), &t.SensitiveActions); err != nil {
		return Task{}, fmt.Errorf("store: task %s sensitive actions: %w", t.ID, err)
	}
	if t.SensitiveActions == nil {
		t.SensitiveActions = []task.SensitiveAction{}
	}
	if t.OwnerApprovalState == "" {
		t.OwnerApprovalState = task.OwnerApprovalNotRequired
	}
	if t.PlanRevision < 1 {
		t.PlanRevision = 1
	}
	t.Deadline = nullNanos(deadline)
	t.CreatedAt = fromNanos(created)
	t.UpdatedAt = fromNanos(updated)
	t.AssignedAt = nullNanos(assigned)
	t.AcceptedAt = nullNanos(accepted)
	t.LastProgressAt = nullNanos(progress)
	t.StuckAt = nullNanos(stuck)
	t.ClosedAt = nullNanos(closed)
	return t, nil
}

func getTaskTx(tx *sql.Tx, id string) (Task, bool, error) {
	t, err := scanTask(tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, err
	}
	return t, true, nil
}

// GetTask returns one task record.
func (s *Store) GetTask(id string) (Task, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := scanTask(s.db.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, err
	}
	return t, true, nil
}

// ListTasks returns tasks oldest first, optionally filtered by state.
func (s *Store) ListTasks(state TaskState) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT ` + taskColumns + ` FROM tasks`
	var args []any
	if state != "" {
		query += ` WHERE state = ?`
		args = append(args, string(state))
	}
	query += ` ORDER BY created_at, task_id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func marshalNames(names []string) string {
	if names == nil {
		names = []string{}
	}
	raw, _ := json.Marshal(names)
	return string(raw)
}

func timePtrNanos(t *time.Time) any {
	if t == nil {
		return nil
	}
	return nanos(*t)
}

func updateTaskTx(tx *sql.Tx, t Task, now time.Time) error {
	// ClosedAt tracks entry into a purgeable terminal state
	// (ADR-0013): stamped on entry, kept while terminal (later
	// updates do not move the retention clock), cleared if the
	// task leaves the terminal state.
	if PurgeableTaskState(t.State) {
		if t.ClosedAt == nil {
			closedAt := now.UTC()
			t.ClosedAt = &closedAt
		}
	} else {
		t.ClosedAt = nil
	}
	_, err := tx.Exec(
		`UPDATE tasks SET title = ?, mode = ?, sensitivity = ?, side_effect_class = ?,
			state = ?, assignee = ?, candidates = ?, excluded = ?, past_assignees = ?,
			attempt = ?, assign_payload = ?, deadline = ?, updated_at = ?,
			assigned_at = ?, accepted_at = ?, last_progress_at = ?, stuck_at = ?,
			stuck_reason = ?, stuck_from = ?, result_envelope_id = ?,
			accepted_result_envelope_id = ?, outcome_resolution = ?,
			repair_rounds = ?, classification_reason = ?,
			sensitive_actions = ?, owner_approval_state = ?,
			owner_approval_id = ?, paused_from = ?, pause_source = ?,
			pause_reason = ?, narrowed_scope = ?, plan_revision = ?, closed_at = ?
		 WHERE task_id = ?`,
		t.Title, t.Mode, t.Sensitivity, t.SideEffectClass, t.State, t.Assignee,
		marshalNames(t.Candidates), marshalNames(t.Excluded), marshalNames(t.PastAssignees),
		t.Attempt, t.AssignPayload, timePtrNanos(t.Deadline), nanos(now),
		timePtrNanos(t.AssignedAt), timePtrNanos(t.AcceptedAt),
		timePtrNanos(t.LastProgressAt), timePtrNanos(t.StuckAt),
		t.StuckReason, t.StuckFrom, t.ResultEnvelopeID,
		t.AcceptedResultEnvelopeID, t.OutcomeResolution, t.RepairRounds,
		t.ClassificationReason, marshalSensitiveActions(t.SensitiveActions),
		string(t.OwnerApprovalState), t.OwnerApprovalID, string(t.PausedFrom),
		t.PauseSource, t.PauseReason, t.NarrowedScope, t.PlanRevision,
		timePtrNanos(t.ClosedAt), t.ID)
	return err
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func addName(names []string, name string) []string {
	if name == "" || containsName(names, name) {
		return names
	}
	return append(names, name)
}

func removeName(names []string, name string) []string {
	out := names[:0]
	for _, n := range names {
		if n != name {
			out = append(out, n)
		}
	}
	return out
}

// eligibleMemberTx checks a member may take work: on the roster,
// unrevoked, not the maestro, and — for sensitive work —
// fingerprint-confirmed by the owner (ADR-0006). requireConfirmed
// is false only for available-queue candidates, who may confirm
// while the task waits; dispatch re-checks.
func eligibleMemberTx(tx *sql.Tx, name string, sensitivity task.Sensitivity, requireConfirmed bool) (Member, error) {
	member, ok, err := getMemberTx(tx, name)
	if err != nil {
		return Member{}, err
	}
	if !ok {
		return Member{}, fmt.Errorf("%w: %s", protocol.ErrUnknownMember, name)
	}
	if member.Revoked {
		return Member{}, fmt.Errorf("%w: %s", protocol.ErrRevokedMember, name)
	}
	if member.CurrentRole == protocol.RoleMaestro {
		return Member{}, fmt.Errorf("store: the maestro does not take assigned tasks")
	}
	if requireConfirmed && sensitivity == task.SensitivitySensitive && !member.Confirmed {
		return Member{}, fmt.Errorf("store: sensitive task cannot go to unconfirmed member %q", name)
	}
	if requireConfirmed && sensitivity == task.SensitivitySensitive && !protocol.SkillAllowsSensitive(member.SkillVersion) {
		return Member{}, fmt.Errorf("%w: member %q announced %q, sensitive work needs %s",
			ErrStaleSkill, name, member.SkillVersion, protocol.MinSensitiveSkillVersion)
	}
	return member, nil
}

// occupyingPredicate matches the tasks that occupy a member: the
// one running task, a task in repair (executor working findings),
// a task stuck from running/repair (it may still revive on
// progress), a never-auto-retry task whose outcome is unknown
// (its attempt may still be live), and a task parked at the owner
// gate or paused by owner intervention from running/repair (or
// stuck from there) — the stopped plan still holds the member, so
// no second task starts under it. Assigned and stuck-from-assigned
// tasks do not occupy: the member never accepted them.
const occupyingPredicate = `(state IN (?, ?, ?) OR (state = ? AND stuck_from IN (?, ?)) OR (state IN (?, ?) AND (paused_from IN (?, ?) OR (paused_from = ? AND stuck_from IN (?, ?)))))`

func occupyingArgs() []any {
	return []any{string(TaskRunning), string(TaskRepair), string(TaskOutcomeUnknown),
		string(TaskStuck), string(TaskRunning), string(TaskRepair),
		string(TaskAwaitingOwnerApproval), string(TaskPausedOwner),
		string(TaskRunning), string(TaskRepair),
		string(TaskStuck), string(TaskRunning), string(TaskRepair)}
}

func occupyingTaskForTx(tx *sql.Tx, member, excludeTaskID string) (string, bool, error) {
	var id string
	err := tx.QueryRow(
		`SELECT task_id FROM tasks WHERE assignee = ? AND task_id != ? AND `+
			occupyingPredicate+` LIMIT 1`,
		append([]any{member, excludeTaskID}, occupyingArgs()...)...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// CreateTask records a new assignment. Named tasks start assigned
// (attempt 1); available tasks wait for dispatch (attempt 0).
// Sensitive tasks — declared sensitive, or carrying a listed
// sensitive action whatever was declared — start parked at the
// owner gate (awaiting_owner_approval, PausedFrom the intended
// start state) with a pending approval request in the same
// transaction: the assign envelope is not sent and no execution
// transition applies until the owner approves on record, even
// while the owner sleeps. Normal/large work proceeds unattended.
// The record precedes any envelope, durable and auditable.
func (s *Store) CreateTask(params CreateTaskParams, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(params.ID) == "" || len(params.ID) > 128 {
		return Task{}, fmt.Errorf("store: task id must be 1..128 bytes")
	}
	if strings.TrimSpace(params.Title) == "" || len(params.Title) > task.MaxTitleBytes {
		return Task{}, fmt.Errorf("store: task title must be 1..%d bytes", task.MaxTitleBytes)
	}
	if !params.Mode.Valid() || !params.Sensitivity.Valid() || !params.SideEffectClass.Valid() {
		return Task{}, fmt.Errorf("store: invalid mode/sensitivity/side_effect_class %q/%q/%q",
			params.Mode, params.Sensitivity, params.SideEffectClass)
	}
	if strings.TrimSpace(params.ClassificationReason) == "" ||
		len(params.ClassificationReason) > task.MaxClassificationBytes {
		return Task{}, fmt.Errorf("store: classification reason is required (maestro classification is recorded, ADR-0006)")
	}
	actions, err := task.NormalizeSensitiveActions(params.SensitiveActions)
	if err != nil {
		return Task{}, err
	}
	params.SensitiveActions = actions
	if len(actions) > 0 {
		params.Sensitivity = task.SensitivitySensitive
	}
	if len(params.AssignPayload) == 0 {
		return Task{}, fmt.Errorf("store: assign payload is required")
	}
	if strings.TrimSpace(params.Actor) == "" {
		return Task{}, fmt.Errorf("store: task actor is required")
	}
	var created Task
	err = s.withTxAudited(func(tx *sql.Tx) error {
		var err error
		created, err = createTaskTx(tx, params, now)
		return err
	})
	return created, err
}

// createTaskTx is CreateTask's transaction body, shared with
// project step activation (Task 11): the step task record and the
// step's started mark commit together, so a crash cannot leave a
// started step with no task or a task nobody recorded. params must
// already be validated (CreateTask) or built from a validated
// project step spec.
func createTaskTx(tx *sql.Tx, params CreateTaskParams, now time.Time) (Task, error) {
	actions := params.SensitiveActions
	if _, exists, err := getTaskTx(tx, params.ID); err != nil {
		return Task{}, err
	} else if exists {
		return Task{}, &rejection{fmt.Errorf("%w: %s", ErrTaskExists, params.ID)}
	}
	if err := checkActiveTaskQuotaTx(tx, params.Actor, params.ID, now); err != nil {
		return Task{}, err
	}
	created := Task{
		ID: params.ID, Title: params.Title, Mode: params.Mode,
		Sensitivity: params.Sensitivity, SideEffectClass: params.SideEffectClass,
		ClassificationReason: params.ClassificationReason,
		SensitiveActions:     actions,
		OwnerApprovalState:   task.OwnerApprovalNotRequired,
		PlanRevision:         1,
		Candidates:           params.Candidates, AssignPayload: params.AssignPayload,
		Deadline: params.Deadline, CreatedAt: now.UTC(), UpdatedAt: now.UTC(),
	}
	switch params.Mode {
	case task.ModeNamed:
		if _, err := eligibleMemberTx(tx, params.Assignee, params.Sensitivity, true); err != nil {
			return Task{}, &rejection{err}
		}
		created.State = TaskAssigned
		created.Assignee = params.Assignee
		created.Attempt = 1
		assignedAt := now.UTC()
		created.AssignedAt = &assignedAt
	case task.ModeAvailable:
		for _, candidate := range params.Candidates {
			if _, err := eligibleMemberTx(tx, candidate, params.Sensitivity, false); err != nil {
				return Task{}, &rejection{err}
			}
		}
		created.State = TaskAvailable
	}
	if created.Sensitivity == task.SensitivitySensitive {
		created.PausedFrom = created.State
		created.State = TaskAwaitingOwnerApproval
		created.OwnerApprovalState = task.OwnerApprovalPending
	}
	if _, err := tx.Exec(
		`INSERT INTO tasks (`+taskColumns+`)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		created.ID, created.Title, created.Mode, created.Sensitivity,
		created.SideEffectClass, created.State, created.Assignee,
		marshalNames(created.Candidates), marshalNames(created.Excluded),
		marshalNames(created.PastAssignees), created.Attempt,
		created.AssignPayload, timePtrNanos(created.Deadline),
		nanos(created.CreatedAt), nanos(created.UpdatedAt),
		timePtrNanos(created.AssignedAt), nil, nil, nil, "", "", "", "", "", 0,
		created.ClassificationReason, marshalSensitiveActions(created.SensitiveActions),
		string(created.OwnerApprovalState), "", string(created.PausedFrom),
		"", "", "", created.PlanRevision, nil); err != nil {
		return Task{}, err
	}
	if _, err := appendAuditTx(tx, params.Actor, "task.created", created.ID,
		map[string]any{
			"mode": string(created.Mode), "assignee": created.Assignee,
			"candidates":            len(created.Candidates),
			"sensitivity":           string(created.Sensitivity),
			"classification_reason": created.ClassificationReason,
			"sensitive_actions":     sensitiveActionNames(created.SensitiveActions),
			"owner_approval":        string(created.OwnerApprovalState),
			"side_effect_class":     string(created.SideEffectClass),
		}, now); err != nil {
		return Task{}, err
	}
	if created.OwnerApprovalState == task.OwnerApprovalPending {
		req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, created.ID,
			created.ID, "", created.SensitiveActions,
			created.ClassificationReason, params.Actor, now)
		if err != nil {
			return Task{}, err
		}
		created.OwnerApprovalID = req.ID
		if err := updateTaskTx(tx, created, now); err != nil {
			return Task{}, err
		}
	}
	return created, nil
}

// TaskOutcome reports what one lifecycle envelope did. Decline and
// Disposition are recorded outcomes, not errors: a refused accept
// or a late result is audited and visible, and the envelope still
// lands in the maestro inbox.
type TaskOutcome struct {
	TaskID      string
	Kind        string // accept | progress | result | verdict | owner_direct | owner_approval | sensitivity_raise
	Found       bool
	Accepted    bool   // accept only
	Recorded    bool   // progress only
	Decline     string // decline code, "" when applied
	Disposition string // result only
	// ErrorCode/ErrorDetail/ContextHandle are the verification
	// gate's structured return (result only, disposition
	// returned_unverified): the code the member is notified
	// with, why, and the contract handle the result must echo.
	ErrorCode     task.ErrorCode
	ErrorDetail   string
	ContextHandle string
	Verdict       task.Verdict // verdict only
	ReviewState   string       // verdict only: round state after applying
	Round         int          // verdict only
	ApprovalID    string       // owner-gate kinds: the pending/decided request
	Task          Task
}

// TaskEvent is the parsed lifecycle content of one envelope,
// applied inside the accept transaction (see AcceptOptions) so a
// crash cannot leave an accepted envelope whose transition was
// lost, and a duplicate redelivery cannot apply it twice.
type TaskEvent struct {
	Kind     string // accept | progress | result | verdict | owner_direct | owner_approval | sensitivity_raise
	Accepted bool   // accept only
	Reason   string // decline reason, audit metadata only as a code path
	// PlanRevision binds accept/progress/result to the current
	// plan; 0 is the standalone-record path (tests) and means
	// the current revision. Envelope paths always set it.
	PlanRevision int
	// Verdict fields (review.verdict): the judgment and the
	// result+round it binds to. Findings stay in the sealed
	// envelope; the record keeps metadata only.
	Verdict   task.Verdict
	ResultRef string
	Round     int
	// Owner-gate fields (Task 9): direct action reported by the
	// member, approval-request detail/actions, narrowing scope,
	// and the lower target for a direct lower.
	OwnerAction task.DirectAction
	Detail      string
	// Contract fields (ADR-0008): the parsed result the
	// verification gate judges, and the structured codes a
	// decline/blocker/verdict carried (audit metadata).
	Result           *task.Result
	DeclineCode      task.ErrorCode
	BlockerCode      task.ErrorCode
	FindingCodes     []task.ErrorCode
	EscalateCode     task.ErrorCode
	NarrowedScope    string
	Sensitivity      task.Sensitivity
	SensitiveActions []task.SensitiveAction
}

func applyTaskEventTx(tx *sql.Tx, env protocol.Envelope, event TaskEvent, now time.Time) (TaskOutcome, error) {
	outcome := TaskOutcome{TaskID: env.TaskID, Kind: event.Kind}
	t, found, err := getTaskTx(tx, env.TaskID)
	if err != nil {
		return outcome, err
	}
	outcome.Found = found
	if found {
		outcome.Task = t
	}
	switch event.Kind {
	case "accept":
		return applyAcceptTx(tx, t, found, env, event, now, outcome)
	case "progress":
		return applyProgressTx(tx, t, found, env, event, now, outcome)
	case "result":
		return applyResultTx(tx, t, found, env, event, now, outcome)
	case "verdict":
		return applyVerdictTx(tx, t, found, env, event, now, outcome)
	case "owner_direct", "owner_approval", "sensitivity_raise":
		return applyOwnerEventTx(tx, t, found, env, event, now, outcome)
	}
	return outcome, fmt.Errorf("store: unknown task event kind %q", event.Kind)
}

func applyAcceptTx(tx *sql.Tx, t Task, found bool, env protocol.Envelope, event TaskEvent, now time.Time, outcome TaskOutcome) (TaskOutcome, error) {
	decline := func(code string) (TaskOutcome, error) {
		outcome.Decline = code
		_, err := appendAuditTx(tx, env.From, "task.accept_refused", env.TaskID,
			map[string]any{"envelope_id": env.ID, "reason": code,
				"state": string(t.State), "assignee": t.Assignee}, now)
		return outcome, err
	}
	if !found {
		return decline("unknown_task")
	}
	if env.From != t.Assignee {
		return decline("not_assignee")
	}
	if code := gateDeclineCode(t); code != "" {
		return decline(code)
	}
	if event.PlanRevision != 0 && event.PlanRevision != t.PlanRevision {
		return decline("stale_plan")
	}
	if t.State != TaskAssigned {
		return decline("wrong_state")
	}
	if !event.Accepted {
		// Decline: named tasks wait for the maestro; available
		// tasks return to the queue excluding the decliner.
		t.PastAssignees = addName(t.PastAssignees, env.From)
		t.Excluded = addName(t.Excluded, env.From)
		t.Assignee = ""
		t.AssignedAt = nil
		if t.Mode == task.ModeAvailable {
			t.State = TaskAvailable
		} else {
			t.State = TaskAwaitingAssignment
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return outcome, err
		}
		outcome.Task = t
		outcome.Decline = "declined"
		_, err := appendAuditTx(tx, env.From, "task.declined", t.ID,
			map[string]any{"envelope_id": env.ID, "attempt": t.Attempt,
				"next_state":   string(t.State),
				"decline_code": string(event.DeclineCode)}, now)
		return outcome, err
	}
	// One occupying task per member in v1 (running, stuck from
	// running, or outcome_unknown), enforced here at the record —
	// dispatch and skill agreement are conveniences, this is the gate.
	if busyID, busy, err := occupyingTaskForTx(tx, env.From, t.ID); err != nil {
		return outcome, err
	} else if busy {
		_ = busyID
		return decline("member_busy")
	}
	acceptedAt := now.UTC()
	t.State = TaskRunning
	t.AcceptedAt = &acceptedAt
	t.LastProgressAt = &acceptedAt
	if err := updateTaskTx(tx, t, now); err != nil {
		return outcome, err
	}
	outcome.Task = t
	outcome.Accepted = true
	_, err := appendAuditTx(tx, env.From, "task.accepted", t.ID,
		map[string]any{"envelope_id": env.ID, "attempt": t.Attempt}, now)
	return outcome, err
}

func applyProgressTx(tx *sql.Tx, t Task, found bool, env protocol.Envelope, event TaskEvent, now time.Time, outcome TaskOutcome) (TaskOutcome, error) {
	decline := func(code string) (TaskOutcome, error) {
		outcome.Decline = code
		_, err := appendAuditTx(tx, env.From, "task.progress_refused", env.TaskID,
			map[string]any{"envelope_id": env.ID, "reason": code,
				"state": string(t.State), "assignee": t.Assignee}, now)
		return outcome, err
	}
	if !found {
		return decline("unknown_task")
	}
	if env.From != t.Assignee {
		return decline("not_assignee")
	}
	if code := gateDeclineCode(t); code != "" {
		return decline(code)
	}
	if event.PlanRevision != 0 && event.PlanRevision != t.PlanRevision {
		return decline("stale_plan")
	}
	switch t.State {
	case TaskRunning, TaskRepair:
		// normal progress (repair work reports like running work)
	case TaskStuck:
		if t.StuckFrom != TaskRunning && t.StuckFrom != TaskRepair {
			return decline("wrong_state")
		}
		// Revival must not produce a second occupying task: if
		// another task already occupies the member (e.g. a record
		// written before stuck-from-running counted as occupying),
		// the progress is not accepted and recorded, task stays stuck.
		if _, busy, err := occupyingTaskForTx(tx, env.From, t.ID); err != nil {
			return outcome, err
		} else if busy {
			return decline("member_busy")
		}
		// Progress proves life: the stuck note to the maestro clears.
		t.State = t.StuckFrom
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
	case TaskOutcomeUnknown:
		// Progress is recorded but does not resolve the fate of a
		// never-auto-retry attempt; only a result or an explicit
		// maestro/owner resolution does.
	default:
		return decline("wrong_state")
	}
	progressAt := now.UTC()
	t.LastProgressAt = &progressAt
	if err := updateTaskTx(tx, t, now); err != nil {
		return outcome, err
	}
	outcome.Task = t
	outcome.Recorded = true
	_, err := appendAuditTx(tx, env.From, "task.progress", t.ID,
		map[string]any{"envelope_id": env.ID, "state": string(t.State),
			"blocker_code": string(event.BlockerCode)}, now)
	return outcome, err
}

func applyResultTx(tx *sql.Tx, t Task, found bool, env protocol.Envelope, event TaskEvent, now time.Time, outcome TaskOutcome) (TaskOutcome, error) {
	// One record per result envelope, whatever its disposition.
	var existingDisposition string
	err := tx.QueryRow(`SELECT disposition FROM task_results WHERE envelope_id = ?`, env.ID).
		Scan(&existingDisposition)
	if err == nil {
		outcome.Disposition = existingDisposition
		return outcome, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return outcome, err
	}
	disposition := ResultRejected
	auditKind := "task.result_rejected"
	declineCode := ""
	if found {
		if code := gateDeclineCode(t); code != "" {
			declineCode = code
		} else if event.PlanRevision != 0 && event.PlanRevision != t.PlanRevision {
			declineCode = "stale_plan"
		}
	}
	// Verification gate (ADR-0008, effects linkage ADR-0009
	// phase 4): a candidate result — the assignee's, from a
	// state that could yield the pending result — completes
	// only if it echoes the contract's context handle, carries
	// well-formed evidence of every required kind, does not
	// honestly report an error, and its executed_effects claim
	// matches the task's effect log in both directions
	// (verifyExecutedEffectsTx; judged only after VerifyResult
	// passes, so an honest error is never judged on effects
	// and stays honest). Otherwise it is returned: disposition
	// returned_unverified,
	// a false_commits row and audit event with the structured
	// code (an honest error's row is marked honest, not a false
	// commit), and the task stays running/repair (a stuck task
	// returns to its pre-stuck state: the result proves life,
	// it just does not prove completion). The gate applies
	// whenever the task carries a contract (every assignment
	// the maestro now sends) or the envelope carried a parsed
	// result (legacy stored payloads gate against their
	// deterministic default contract); the standalone
	// RecordResult path over a pre-contract record has no
	// result content to judge and stays the legacy path.
	returned := false
	implicitAccept := found && env.From == t.Assignee &&
		(t.State == TaskAssigned ||
			(t.State == TaskStuck && t.StuckFrom == TaskAssigned))
	implicitApplied := false
	if implicitAccept && declineCode == "" {
		// One occupying task per member is a record invariant, not
		// waived by implicit accept: a member already running other
		// work gets a recorded member_busy decline, exactly as an
		// explicit accept would.
		if _, busy, err := occupyingTaskForTx(tx, env.From, t.ID); err != nil {
			return outcome, err
		} else if busy {
			declineCode = "member_busy"
		}
	}
	if found && declineCode == "" && env.From == t.Assignee &&
		(t.State == TaskRunning || t.State == TaskRepair ||
			t.State == TaskOutcomeUnknown || implicitAccept ||
			(t.State == TaskStuck && (t.StuckFrom == TaskRunning || t.StuckFrom == TaskRepair))) {
		contract, hasContract := EffectiveContract(t)
		if hasContract || event.Result != nil {
			var result task.Result
			if event.Result != nil {
				result = *event.Result
			}
			code, detail, ok := task.VerifyResult(contract, result)
			if ok {
				// Gate-to-effects linkage (ADR-0009 phase 4):
				// same returned path as any gate failure —
				// contract_violation, false-commit row, audit,
				// notice/alert via the outcome, task stays
				// running/repair (implicit accept and
				// outcome_unknown handling below unchanged: a
				// returned outcome_unknown result does not
				// resolve the fate it failed to declare).
				fxDetail, fxOK, err := verifyExecutedEffectsTx(tx, t.ID, result.ExecutedEffects)
				if err != nil {
					return outcome, err
				}
				if !fxOK {
					code, detail, ok = task.ErrCodeContractViolation, fxDetail, false
				}
			}
			if !ok {
				returned = true
				disposition = ResultReturnedUnverified
				auditKind = "task.result_returned"
				declineCode = string(code)
				outcome.ErrorCode = code
				// Cap at the record boundary too: this detail
				// rides the false_commits row, the audit record
				// (4096-byte cap), the member notice, and the
				// alert, so an oversized echo must never roll
				// back the accept transaction (VerifyResult
				// already caps; this keeps the invariant local).
				outcome.ErrorDetail = task.CapGateDetail(detail)
				outcome.ContextHandle = contract.ContextHandle
				if implicitAccept {
					// The result itself is the accept (ADR-0010):
					// returned for evidence, the task is running,
					// never stuck awaiting an accept already proven.
					t.State = TaskRunning
					t.StuckAt = nil
					t.StuckReason = ""
					t.StuckFrom = ""
					if t.AcceptedAt == nil {
						acceptedAt := now.UTC()
						t.AcceptedAt = &acceptedAt
						t.LastProgressAt = &acceptedAt
					}
					implicitApplied = true
				} else if t.State == TaskStuck {
					t.State = t.StuckFrom
					t.StuckAt = nil
					t.StuckReason = ""
					t.StuckFrom = ""
				}
			}
		}
	}
	if found && declineCode == "" && !returned {
		switch {
		case env.From == t.Assignee && (t.State == TaskRunning || t.State == TaskRepair ||
			implicitAccept ||
			(t.State == TaskStuck && (t.StuckFrom == TaskRunning || t.StuckFrom == TaskRepair))):
			// Work the member accepted and ran yields the pending
			// result. A signed result from the assignee before an
			// explicit accept is itself the accept (ADR-0010): it
			// still passed the contract gate above and still needs
			// review, so rejecting it only lost finished work.
			disposition = ResultPendingReview
			auditKind = "task.result"
			t.State = TaskAwaitingReview
			t.ResultEnvelopeID = env.ID
			t.StuckAt = nil
			t.StuckReason = ""
			t.StuckFrom = ""
			if implicitAccept {
				implicitApplied = true
			}
			if t.AcceptedAt == nil {
				acceptedAt := now.UTC()
				t.AcceptedAt = &acceptedAt
				t.LastProgressAt = &acceptedAt
			}
		case env.From == t.Assignee && t.State == TaskOutcomeUnknown:
			// The result itself is evidence the attempt happened:
			// the unknown outcome resolves and the result goes to
			// review like any other.
			disposition = ResultPendingReview
			auditKind = "task.result"
			t.State = TaskAwaitingReview
			t.ResultEnvelopeID = env.ID
			t.OutcomeResolution = OutcomeHappened
			// Fate evidence moots only the never-auto-retry
			// retry gate. A gate covering another listed action
			// stays pending — the result neither cancels it nor
			// claims an approval the owner never gave; review
			// dispatch waits for that gate. A mooted retry gate
			// ends superseded, never approved.
			if t.OwnerApprovalState == task.OwnerApprovalPending {
				req, found, err := getApprovalTx(tx, t.OwnerApprovalID)
				if err != nil {
					return outcome, err
				}
				if !found || !gateCoversOtherAction(req.Categories) {
					if err := supersedePendingApprovalsTx(tx, t.ID, "outcome proven by result", now,
						ApprovalKindTaskSensitive); err != nil {
						return outcome, err
					}
					t.OwnerApprovalState = task.OwnerApprovalSuperseded
				}
			}
			if _, err := appendAuditTx(tx, env.From, "task.outcome_resolved", t.ID,
				map[string]any{"resolution": string(OutcomeHappened),
					"by": "result", "envelope_id": env.ID}, now); err != nil {
				return outcome, err
			}
		case env.From == t.Assignee || containsName(t.PastAssignees, env.From):
			// Late: after reassignment, after a pending result, or
			// after acceptance. Logged, never substituted — the
			// first review-accepted result wins.
			disposition = ResultLate
			auditKind = "task.result_late"
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO task_results (task_id, envelope_id, from_member, disposition, at)
		 VALUES (?, ?, ?, ?, ?)`,
		env.TaskID, env.ID, env.From, disposition, nanos(now)); err != nil {
		return outcome, err
	}
	if returned {
		if _, err := tx.Exec(
			`INSERT INTO false_commits (task_id, envelope_id, from_member, code, detail, at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			env.TaskID, env.ID, env.From, string(outcome.ErrorCode),
			outcome.ErrorDetail, nanos(now)); err != nil {
			return outcome, err
		}
	}
	if found && (disposition == ResultPendingReview || returned) {
		if err := updateTaskTx(tx, t, now); err != nil {
			return outcome, err
		}
		outcome.Task = t
	}
	outcome.Disposition = disposition
	outcome.Decline = declineCode
	// An honest structured error is returned and logged with
	// its code, but it is not a false commit.
	honest := returned && outcome.ErrorCode == task.ErrCodeHonestError
	_, err = appendAuditTx(tx, env.From, auditKind, env.TaskID,
		map[string]any{"envelope_id": env.ID, "disposition": disposition,
			"reason": declineCode, "code": string(outcome.ErrorCode),
			"detail": outcome.ErrorDetail, "false_commit": returned && !honest,
			"honest_error":   honest,
			"context_handle": outcome.ContextHandle, "implicit_accept": implicitApplied,
			"state": string(t.State), "assignee": t.Assignee}, now)
	return outcome, err
}

// recordTaskEvent is the standalone form used by tests and any
// caller without an envelope accept transaction.
func (s *Store) recordTaskEvent(taskID, member, envelopeID string, event TaskEvent, now time.Time) (TaskOutcome, error) {
	if err := requireNow(now); err != nil {
		return TaskOutcome{}, err
	}
	env := protocol.Envelope{ID: envelopeID, From: member, TaskID: taskID}
	var outcome TaskOutcome
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		outcome, err = applyTaskEventTx(tx, env, event, now)
		return err
	})
	return outcome, err
}

// RecordAccept applies a task.accept from member.
func (s *Store) RecordAccept(taskID, member string, accepted bool, reason, envelopeID string, now time.Time) (TaskOutcome, error) {
	return s.recordTaskEvent(taskID, member, envelopeID,
		TaskEvent{Kind: "accept", Accepted: accepted, Reason: reason}, now)
}

// RecordProgress applies a task.progress from member.
func (s *Store) RecordProgress(taskID, member, envelopeID string, now time.Time) (TaskOutcome, error) {
	return s.recordTaskEvent(taskID, member, envelopeID, TaskEvent{Kind: "progress"}, now)
}

// RecordResult applies a task.result from member without parsed
// result content: the standalone/test path. Over a task carrying
// a contract the verification gate still applies (no content is
// missing evidence, returned and logged); over a pre-contract
// record it is the legacy path. The envelope path always carries
// the parsed result (TaskEvent.Result).
func (s *Store) RecordResult(taskID, member, envelopeID string, now time.Time) (TaskOutcome, error) {
	return s.recordTaskEvent(taskID, member, envelopeID, TaskEvent{Kind: "result"}, now)
}

// RecordResultContent is RecordResult with the parsed result, so
// the verification gate judges handle and evidence exactly as on
// the envelope path.
func (s *Store) RecordResultContent(taskID, member, envelopeID string, result task.Result, now time.Time) (TaskOutcome, error) {
	return s.recordTaskEvent(taskID, member, envelopeID,
		TaskEvent{Kind: "result", PlanRevision: result.PlanRevision, Result: &result}, now)
}

// TaskResults returns every result submitted for a task, in order.
func (s *Store) TaskResults(taskID string) ([]TaskResultRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT task_id, envelope_id, from_member, disposition, at
		 FROM task_results WHERE task_id = ? ORDER BY seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []TaskResultRecord
	for rows.Next() {
		var rec TaskResultRecord
		var at int64
		if err := rows.Scan(&rec.TaskID, &rec.EnvelopeID, &rec.From, &rec.Disposition, &at); err != nil {
			return nil, err
		}
		rec.At = fromNanos(at)
		records = append(records, rec)
	}
	return records, rows.Err()
}

// RecordAcceptedResult re-records the winning result idempotently.
// Since Task 8 there is no direct acceptance path: a result wins
// only through a completed review round (quorum verdicts, maestro
// tie-break, or owner decision on note to the maestro), applied inside the
// verdict/decision transaction. Calling this for a result no round
// accepted is not accepted — first review-accepted result wins,
// permanently, and nothing sits outside the quorum.
func (s *Store) RecordAcceptedResult(taskID, envelopeID, actor string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if t.State == TaskAccepted && t.AcceptedResultEnvelopeID == envelopeID {
			return nil // idempotent re-record of the same winner
		}
		return &rejection{fmt.Errorf("%w: task %s state %s, result %q was not accepted by a completed review round",
			ErrTaskTransition, taskID, t.State, envelopeID)}
	})
	return updated, err
}

// StuckCandidate is one task meeting the stuck definition, with
// the reason code the note to the maestro will carry.
type StuckCandidate struct {
	Task   Task
	Reason string
}

// StuckCandidates applies the stuck definition — heartbeat plus
// progress, never either signal alone at the first threshold:
//
//   - assigned and unaccepted past acceptTimeout: accept_timeout
//   - running, progress stale past progressTimeout AND heartbeat
//     (member last-seen) stale past heartbeatTimeout:
//     heartbeat_and_progress_timeout (the member is gone)
//   - running, progress stale past 2×progressTimeout even with a
//     fresh heartbeat: progress_timeout (alive but silent)
func (s *Store) StuckCandidates(now time.Time, acceptTimeout, progressTimeout, heartbeatTimeout time.Duration) ([]StuckCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT `+taskColumns+` FROM tasks WHERE state IN (?, ?, ?) ORDER BY created_at, task_id`,
		string(TaskAssigned), string(TaskRunning), string(TaskRepair))
	if err != nil {
		return nil, err
	}
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var candidates []StuckCandidate
	for _, t := range tasks {
		var lastSeen sql.NullInt64
		err := s.db.QueryRow(`SELECT last_seen_at FROM members WHERE name = ?`, t.Assignee).
			Scan(&lastSeen)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		heartbeatStale := !lastSeen.Valid ||
			now.Sub(fromNanos(lastSeen.Int64)) > heartbeatTimeout
		switch t.State {
		case TaskAssigned:
			if t.AssignedAt != nil && now.Sub(*t.AssignedAt) > acceptTimeout {
				candidates = append(candidates, StuckCandidate{t, "accept_timeout"})
			}
		case TaskRunning, TaskRepair:
			progressAt := t.AcceptedAt
			if t.LastProgressAt != nil {
				progressAt = t.LastProgressAt
			}
			if progressAt == nil {
				continue
			}
			stale := now.Sub(*progressAt)
			switch {
			case stale > progressTimeout && heartbeatStale:
				candidates = append(candidates, StuckCandidate{t, "heartbeat_and_progress_timeout"})
			case stale > 2*progressTimeout:
				candidates = append(candidates, StuckCandidate{t, "progress_timeout"})
			}
		}
	}
	return candidates, nil
}

// MarkStuck notes to the maestro one task to the maestro. A running
// never-auto-retry task notes to the maestro to outcome_unknown instead: its
// attempt may already have happened, so reassignment blocks until
// resolution. Returns changed=false when the task was no longer
// assigned/running (already noted to the maestro or moved on).
func (s *Store) MarkStuck(taskID, reason string, now time.Time) (Task, bool, error) {
	if err := requireNow(now); err != nil {
		return Task{}, false, err
	}
	var updated Task
	changed := false
	err := s.withTx(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)
		}
		updated = t
		if t.State != TaskAssigned && t.State != TaskRunning && t.State != TaskRepair {
			return nil
		}
		stuckAt := now.UTC()
		t.StuckAt = &stuckAt
		t.StuckReason = reason
		t.StuckFrom = t.State
		kind := "task.stuck_escalated"
		approvalID := ""
		if t.State == TaskRunning && t.SideEffectClass == task.SideEffectNeverAutoRetry {
			t.State = TaskOutcomeUnknown
			kind = "task.outcome_unknown"
			// An unresolved never-auto-retry attempt is itself
			// a listed sensitive action (ADR-0006): any retry
			// waits for owner approval, whatever the original
			// classification. The pending request is created
			// now so the gate is visible while fate is settled.
			t.Sensitivity = task.SensitivitySensitive
			t.SensitiveActions = mergeSensitiveActions(t.SensitiveActions,
				[]task.SensitiveAction{task.SensitiveNeverRetryUnknown})
			req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, t.ID, t.ID, "",
				[]task.SensitiveAction{task.SensitiveNeverRetryUnknown},
				"never-auto-retry outcome unresolved: retry requires owner approval",
				"maestro", now)
			if err != nil {
				return err
			}
			approvalID = req.ID
			t.OwnerApprovalState = task.OwnerApprovalPending
			t.OwnerApprovalID = req.ID
		} else {
			t.State = TaskStuck
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		changed = true
		_, err = appendAuditTx(tx, "maestro", kind, t.ID,
			map[string]any{"reason": reason, "from_state": string(t.StuckFrom),
				"assignee": t.Assignee, "side_effect_class": string(t.SideEffectClass),
				"approval_id": approvalID,
				"attempt":     t.Attempt}, now)
		return err
	})
	return updated, changed, err
}

// AvailableMembers lists who an available-queue task may dispatch
// to right now: candidate (or any member), unrevoked, not the
// maestro, not excluded by an earlier decline, confirmed for
// sensitive work, seen within seenWithin, and not already occupied
// by a task (running, stuck from running, or outcome_unknown).
// Most recently seen first, then name — deterministic.
func (s *Store) AvailableMembers(t Task, now time.Time, seenWithin time.Duration) ([]string, error) {
	if t.State != TaskAvailable || t.OwnerApprovalState == task.OwnerApprovalPending {
		return nil, nil // gated work dispatches to nobody
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT ` + memberColumns + ` FROM members ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var members []Member
	for rows.Next() {
		member, err := scanMember(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, member)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type candidate struct {
		name     string
		lastSeen time.Time
	}
	var eligible []candidate
	for _, member := range members {
		if member.Revoked || member.CurrentRole == protocol.RoleMaestro {
			continue
		}
		if len(t.Candidates) > 0 && !containsName(t.Candidates, member.Name) {
			continue
		}
		if containsName(t.Excluded, member.Name) {
			continue
		}
		if t.Sensitivity == task.SensitivitySensitive &&
			(!member.Confirmed || !protocol.SkillAllowsSensitive(member.SkillVersion)) {
			continue
		}
		if member.LastSeenAt == nil || now.Sub(*member.LastSeenAt) > seenWithin {
			continue
		}
		var occupying int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM tasks WHERE assignee = ? AND `+occupyingPredicate,
			append([]any{member.Name}, occupyingArgs()...)...).Scan(&occupying); err != nil {
			return nil, err
		}
		if occupying > 0 {
			continue
		}
		eligible = append(eligible, candidate{member.Name, *member.LastSeenAt})
	}
	sort.Slice(eligible, func(i, j int) bool {
		if !eligible[i].lastSeen.Equal(eligible[j].lastSeen) {
			return eligible[i].lastSeen.After(eligible[j].lastSeen)
		}
		return eligible[i].name < eligible[j].name
	})
	names := make([]string, len(eligible))
	for i, c := range eligible {
		names[i] = c.name
	}
	return names, nil
}

// ReassignTask moves a task to a member: dispatch from the
// available queue, recovery after decline, or reassignment after
// stuck note to the maestro. A running task does not accept — raise it with the
// maestro comes first, always. An outcome_unknown task does not accept
// until its fate is resolved. Explicit maestro reassignment to a
// member who declined earlier is allowed and clears the exclusion
// (a decision, audited with its reason).
func (s *Store) ReassignTask(taskID, member, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: reassignment requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		switch t.State {
		case TaskAvailable, TaskAwaitingAssignment, TaskStuck, TaskAssigned, TaskRejected:
			if t.OwnerApprovalState == task.OwnerApprovalPending {
				return &rejection{fmt.Errorf("%w: task %s awaits owner approval %s",
					ErrOwnerGate, taskID, t.OwnerApprovalID)}
			}
		case TaskAwaitingOwnerApproval, TaskPausedOwner:
			return &rejection{fmt.Errorf("%w: task %s is %s",
				ErrOwnerGate, taskID, t.State)}
		case TaskOutcomeUnknown:
			return &rejection{fmt.Errorf("%w: task %s", ErrOutcomeUnknown, taskID)}
		default:
			return &rejection{fmt.Errorf("%w: task %s is %s; stuck note to the maestro precedes reassignment",
				ErrTaskTransition, taskID, t.State)}
		}
		if _, err := eligibleMemberTx(tx, member, t.Sensitivity, true); err != nil {
			return &rejection{err}
		}
		from := t.Assignee
		if from != "" && from != member {
			t.PastAssignees = addName(t.PastAssignees, from)
		}
		t.Excluded = removeName(t.Excluded, member)
		assignedAt := now.UTC()
		t.Assignee = member
		t.State = TaskAssigned
		t.Attempt++
		t.AssignedAt = &assignedAt
		t.AcceptedAt = nil
		t.LastProgressAt = nil
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		_, err = appendAuditTx(tx, actor, "task.assigned", t.ID,
			map[string]any{"from": from, "to": member, "attempt": t.Attempt,
				"reason": reason}, now)
		return err
	})
	return updated, err
}

// DispatchTask assigns an available-queue task to a member, only
// if it is still in the queue: concurrent dispatchers (heartbeat
// pass beside a CLI dispatch) cannot steal a task another pass
// just assigned. changed=false means someone else dispatched it.
func (s *Store) DispatchTask(taskID, member string, now time.Time) (Task, bool, error) {
	if err := requireNow(now); err != nil {
		return Task{}, false, err
	}
	var updated Task
	changed := false
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if t.State != TaskAvailable {
			return nil
		}
		if _, err := eligibleMemberTx(tx, member, t.Sensitivity, true); err != nil {
			return &rejection{err}
		}
		assignedAt := now.UTC()
		t.Assignee = member
		t.State = TaskAssigned
		t.Attempt++
		t.AssignedAt = &assignedAt
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		changed = true
		_, err = appendAuditTx(tx, "maestro", "task.assigned", t.ID,
			map[string]any{"from": "", "to": member, "attempt": t.Attempt,
				"reason": "available-queue dispatch"}, now)
		return err
	})
	return updated, changed, err
}

// ResumeTask returns a stuck task to its pre-stuck state with the
// relevant clock reset — the maestro checked, the member is on it.
// Resuming into running does not accept while another task occupies the
// member, so resume can never create a second occupying task.
func (s *Store) ResumeTask(taskID, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: resume requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if t.State == TaskOutcomeUnknown {
			return &rejection{fmt.Errorf("%w: task %s", ErrOutcomeUnknown, taskID)}
		}
		if t.State != TaskStuck {
			return &rejection{fmt.Errorf("%w: task %s is %s, not stuck",
				ErrTaskTransition, taskID, t.State)}
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			return &rejection{fmt.Errorf("%w: task %s awaits owner approval %s",
				ErrOwnerGate, taskID, t.OwnerApprovalID)}
		}
		if t.StuckFrom == TaskRunning || t.StuckFrom == TaskRepair {
			if busyID, busy, err := occupyingTaskForTx(tx, t.Assignee, t.ID); err != nil {
				return err
			} else if busy {
				return &rejection{fmt.Errorf(
					"%w: task %s cannot resume to running; member %s already occupied by task %s",
					ErrTaskTransition, taskID, t.Assignee, busyID)}
			}
		}
		nowUTC := now.UTC()
		t.State = t.StuckFrom
		if t.State == TaskAssigned {
			t.AssignedAt = &nowUTC
		} else {
			t.LastProgressAt = &nowUTC
		}
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		_, err = appendAuditTx(tx, actor, "task.resumed", t.ID,
			map[string]any{"reason": reason, "state": string(t.State),
				"assignee": t.Assignee}, now)
		return err
	})
	return updated, err
}

// ResolveOutcome settles a never-auto-retry unknown fate.
// did_not_happen frees the task for reassignment (available tasks
// return to the queue, excluding the member who vanished);
// happened is terminal — the work occurred, and any result the
// member later submits is late evidence, logged not substituted.
func (s *Store) ResolveOutcome(taskID string, resolution OutcomeResolution, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if resolution != OutcomeHappened && resolution != OutcomeDidNotHappen {
		return Task{}, fmt.Errorf("store: unknown outcome resolution %q", resolution)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: outcome resolution requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		if t.State != TaskOutcomeUnknown {
			return &rejection{fmt.Errorf("%w: task %s is %s, outcome not unknown",
				ErrTaskTransition, taskID, t.State)}
		}
		t.OutcomeResolution = resolution
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
		if resolution == OutcomeHappened {
			t.State = TaskOutcomeResolved
			if err := supersedePendingApprovalsTx(tx, t.ID,
				"outcome happened; no retry to approve", now,
				ApprovalKindTaskSensitive); err != nil {
				return err
			}
			if t.OwnerApprovalState == task.OwnerApprovalPending {
				t.OwnerApprovalState = task.OwnerApprovalSuperseded
			}
		} else {
			t.PastAssignees = addName(t.PastAssignees, t.Assignee)
			t.Excluded = addName(t.Excluded, t.Assignee)
			t.Assignee = ""
			t.AssignedAt = nil
			t.AcceptedAt = nil
			t.LastProgressAt = nil
			if t.Mode == task.ModeAvailable {
				t.PausedFrom = TaskAvailable
			} else {
				t.PausedFrom = TaskAwaitingAssignment
			}
			// Fate resolution is not retry authorization: the
			// task parks at the owner gate until the owner
			// approves a retry on record.
			t.State = TaskAwaitingOwnerApproval
			if t.OwnerApprovalState != task.OwnerApprovalPending {
				req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, t.ID, t.ID, "",
					t.SensitiveActions,
					"never-auto-retry did not happen: retry requires owner approval",
					actor, now)
				if err != nil {
					return err
				}
				t.OwnerApprovalState = task.OwnerApprovalPending
				t.OwnerApprovalID = req.ID
			}
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		_, err = appendAuditTx(tx, actor, "task.outcome_resolved", t.ID,
			map[string]any{"resolution": string(resolution), "reason": reason,
				"approval_id": t.OwnerApprovalID,
				"next_state":  string(t.State)}, now)
		return err
	})
	return updated, err
}

// CancelTask cancels work that has not produced a result. A
// running never-auto-retry task cannot be cancelled into
// oblivion: its fate must be resolved first.
func (s *Store) CancelTask(taskID, actor, reason string, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: cancel requires a reason of at most 512 bytes")
	}
	var updated Task
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		switch t.State {
		case TaskAvailable, TaskAssigned, TaskAwaitingAssignment, TaskStuck, TaskRepair,
			TaskAwaitingOwnerApproval:
		case TaskPausedOwner:
			// A task stopped by owner intervention is cancelled
			// only by the owner (or a direct report), never by
			// the maestro around the stop.
			if actor != "owner" {
				return &rejection{fmt.Errorf("%w: task %s paused by %s; only the owner cancels it",
					ErrOwnerGate, taskID, t.PauseSource)}
			}
			if t.PausedFrom == TaskRunning && t.SideEffectClass == task.SideEffectNeverAutoRetry {
				return &rejection{fmt.Errorf("%w: task %s", ErrOutcomeUnknown, taskID)}
			}
		case TaskRunning:
			if t.SideEffectClass == task.SideEffectNeverAutoRetry {
				return &rejection{fmt.Errorf("%w: task %s", ErrOutcomeUnknown, taskID)}
			}
		case TaskOutcomeUnknown:
			return &rejection{fmt.Errorf("%w: task %s", ErrOutcomeUnknown, taskID)}
		default:
			return &rejection{fmt.Errorf("%w: task %s is %s",
				ErrTaskTransition, taskID, t.State)}
		}
		from := t.State
		if err := supersedePendingApprovalsTx(tx, t.ID, "task cancelled: "+reason, now,
			ApprovalKindTaskSensitive, ApprovalKindEffect); err != nil {
			return err
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			t.OwnerApprovalState = task.OwnerApprovalSuperseded
		}
		if err := closeOpenRoundTx(tx, t.ID, "cancelled", now); err != nil {
			return err
		}
		t.State = TaskCancelled
		t.PausedFrom = ""
		t.PauseSource = ""
		t.PauseReason = ""
		t.StuckAt = nil
		t.StuckReason = ""
		t.StuckFrom = ""
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		_, err = appendAuditTx(tx, actor, "task.cancelled", t.ID,
			map[string]any{"reason": reason, "from_state": string(from),
				"assignee": t.Assignee}, now)
		return err
	})
	return updated, err
}
