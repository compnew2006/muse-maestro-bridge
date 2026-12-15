package bridgemcp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/memory"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// MaestroBridge adapts the maestro service. send_task goes through
// AssignTask (lifecycle record first, owner gate for sensitive
// work), ask_memory through SendAsMaestro, team_status reads the
// roster and task record. submit_result and review_verdict are
// refused: the maestro cannot fabricate a member's result or
// verdict, exactly as the native path does not accept it.
type MaestroBridge struct {
	svc *maestro.Service
}

func NewMaestroBridge(svc *maestro.Service) *MaestroBridge {
	return &MaestroBridge{svc: svc}
}

func (b *MaestroBridge) SendTask(ctx context.Context, in SendTaskInput) (SendTaskOutput, error) {
	actions := make([]task.SensitiveAction, 0, len(in.SensitiveActions))
	for _, action := range in.SensitiveActions {
		actions = append(actions, task.SensitiveAction(action))
	}
	var evidence []task.EvidenceKind
	for _, kind := range in.RequiredEvidence {
		evidence = append(evidence, task.EvidenceKind(kind))
	}
	var effects []task.EffectType
	if in.AllowedEffects != nil {
		// Preserve an explicit empty list: FillContract does not accept
		// it instead of silently widening to the default.
		effects = []task.EffectType{}
	}
	for _, effect := range in.AllowedEffects {
		effects = append(effects, task.EffectType(effect))
	}
	created, err := b.svc.AssignTask(ctx, maestro.AssignTaskParams{
		TaskID:     in.TaskID,
		Member:     in.Member,
		Candidates: in.Candidates,
		Assign: task.Assign{
			Title:                in.Title,
			Goal:                 in.Goal,
			ScopeOfWork:          in.ScopeOfWork,
			Sensitivity:          task.Sensitivity(in.Sensitivity),
			ClassificationReason: in.ClassificationReason,
			SensitiveActions:     actions,
			SideEffectClass:      task.SideEffectClass(in.SideEffectClass),
			Deliverable:          in.Deliverable,
			Deadline:             in.Deadline,
			Contract: &task.Contract{
				ContextHandle: in.ContextHandle, FileScope: in.FileScope,
				Tools: in.Tools, TimeBudgetSeconds: in.TimeBudgetSeconds,
				AllowedActions: in.AllowedActions, RequiredEvidence: evidence,
				AllowedEffects: effects,
			},
			// OwnerApproval and PlanRevision are deliberately not
			// caller-settable: AssignTask records the gate state
			// itself, so MCP cannot forge an approval.
		},
	})
	if err != nil {
		return SendTaskOutput{}, err
	}
	note := noWake
	if string(created.State) == "awaiting_owner_approval" {
		note += " Sensitive work is parked at the owner gate; no envelope was sent."
	}
	contract, _ := store.EffectiveContract(created)
	return SendTaskOutput{
		TaskID:        created.ID,
		State:         string(created.State),
		Assignee:      created.Assignee,
		Mode:          string(created.Mode),
		Sensitivity:   string(created.Sensitivity),
		ContextHandle: contract.ContextHandle,
		Note:          note,
	}, nil
}

func (b *MaestroBridge) AskMemory(ctx context.Context, in AskMemoryInput) (EnvelopeOutput, error) {
	scope, err := scopeOrDefault(in.Scope)
	if err != nil {
		return EnvelopeOutput{}, err
	}
	payload, err := json.Marshal(memory.Ask{
		Question: in.Question, WhyNeeded: in.WhyNeeded, TaskID: in.TaskID,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	env, duplicate, err := b.svc.SendAsMaestro(ctx, in.To, protocol.MessageMemoryAsk,
		in.TaskID, protocol.Scope(scope), in.IdempotencyKey, payload)
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return EnvelopeOutput{
		EnvelopeID: env.ID, From: env.From, To: env.To, Type: string(env.Type),
		// SendAsMaestro queues durably and forwards best-effort;
		// it does not report relay acceptance, so Sent stays
		// false rather than claiming delivery.
		TaskID: env.TaskID, Sent: false, Duplicate: duplicate,
		Note: envelopeNote(false, duplicate),
	}, nil
}

func (b *MaestroBridge) SubmitResult(context.Context, SubmitResultInput) (EnvelopeOutput, error) {
	return EnvelopeOutput{}, fmt.Errorf("%w: submit_result is member-only; the maestro cannot fabricate a member result", ErrForbidden)
}

func (b *MaestroBridge) ProposeEffect(context.Context, ProposeEffectInput) (EnvelopeOutput, error) {
	return EnvelopeOutput{}, fmt.Errorf("%w: propose_effect is member-only; the maestro decides effects, it does not propose them", ErrForbidden)
}

func (b *MaestroBridge) ConfirmEffect(context.Context, ConfirmEffectInput) (EnvelopeOutput, error) {
	return EnvelopeOutput{}, fmt.Errorf("%w: confirm_effect is member-only; the maestro cannot fabricate an execution receipt", ErrForbidden)
}

func (b *MaestroBridge) ReviewVerdict(context.Context, ReviewVerdictInput) (EnvelopeOutput, error) {
	return EnvelopeOutput{}, fmt.Errorf("%w: review_verdict is member-only; the maestro cannot fabricate a reviewer verdict", ErrForbidden)
}

func (b *MaestroBridge) TeamStatus(context.Context, TeamStatusInput) (TeamStatusOutput, error) {
	st := b.svc.Store()
	members, err := st.ListMembers()
	if err != nil {
		return TeamStatusOutput{}, err
	}
	out := TeamStatusOutput{
		Scope: "maestro", Self: b.svc.Name(), Role: "maestro",
		TaskCounts: map[string]int{},
		Note:       "Roster and task record at the maestro. " + noWake,
	}
	// Presence and current tasks come from the same team board
	// members see (ADR-0016), so both scopes describe the team
	// the same way; the full task record below stays maestro-only.
	board, boardErr := b.svc.TeamBoard()
	boardRows := map[string]struct {
		presence string
		tasks    []CurrentTaskStatus
	}{}
	if boardErr == nil {
		out.BoardGeneratedAt = board.GeneratedAt.UTC().Format(time.RFC3339)
		for _, member := range board.Members {
			row := boardRows[member.Name]
			row.presence = member.Presence
			for _, current := range member.CurrentTasks {
				taskLine := CurrentTaskStatus{
					TaskID: current.TaskID, Title: current.Title,
					State: current.State, Sensitive: current.Sensitive,
				}
				if current.StartedAt != nil {
					taskLine.StartedAt = current.StartedAt.UTC().Format(time.RFC3339)
				}
				row.tasks = append(row.tasks, taskLine)
			}
			boardRows[member.Name] = row
		}
	}
	for _, m := range members {
		line := MemberStatus{
			Name: m.Name, Role: string(m.CurrentRole), DefaultRole: string(m.DefaultRole),
			Confirmed: m.Confirmed, Revoked: m.Revoked, SkillVersion: m.SkillVersion,
		}
		if m.LastSeenAt != nil {
			line.LastSeenAt = m.LastSeenAt.UTC().Format(time.RFC3339)
		}
		if row, ok := boardRows[m.Name]; ok {
			line.Presence = row.presence
			line.CurrentTasks = row.tasks
		}
		out.Members = append(out.Members, line)
	}
	tasks, err := st.ListTasks("")
	if err != nil {
		return TeamStatusOutput{}, err
	}
	for _, t := range tasks {
		out.TaskCounts[string(t.State)]++
		contract, _ := store.EffectiveContract(t)
		falseCommits, _ := b.svc.CountFalseCommits(t.ID)
		honestErrors, _ := b.svc.CountHonestErrors(t.ID)
		out.Tasks = append(out.Tasks, TaskStatus{
			TaskID: t.ID, Title: t.Title, State: string(t.State),
			Assignee: t.Assignee, Sensitivity: string(t.Sensitivity),
			ContextHandle: contract.ContextHandle,
			FalseCommits:  falseCommits,
			HonestErrors:  honestErrors,
		})
	}
	if out.Members == nil {
		out.Members = []MemberStatus{}
	}
	return out, nil
}
