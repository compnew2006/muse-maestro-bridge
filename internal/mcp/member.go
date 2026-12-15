package bridgemcp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"wakilmesh/internal/client"
	"wakilmesh/internal/memory"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// MemberBridge adapts one member client. Every tool goes through
// client.Send, so payload validation, direction rules, sealing,
// durable queueing, and idempotency are the native path's own:
// submit_result and review_verdict are addressed to the maestro by
// construction (never reviewer-to-reviewer), ask_memory only to a
// pinned peer, and send_task is not accepted because task.assign is
// maestro-only.
type MemberBridge struct {
	client *client.Client
}

func NewMemberBridge(c *client.Client) *MemberBridge {
	return &MemberBridge{client: c}
}

func (b *MemberBridge) SendTask(context.Context, SendTaskInput) (SendTaskOutput, error) {
	return SendTaskOutput{}, fmt.Errorf("%w: send_task is maestro-only; members do not assign work", ErrForbidden)
}

func (b *MemberBridge) send(ctx context.Context, to string, typ protocol.MessageType,
	taskID, scope string, payload []byte, idempotencyKey string) (EnvelopeOutput, error) {
	result, err := b.client.Send(ctx, client.SendParams{
		To: to, Type: typ, TaskID: taskID, Scope: protocol.Scope(scope),
		Payload: payload, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return EnvelopeOutput{
		EnvelopeID: result.Envelope.ID, From: result.Envelope.From,
		To: result.Envelope.To, Type: string(result.Envelope.Type),
		TaskID: result.Envelope.TaskID, Sent: result.Sent,
		Duplicate: result.Duplicate,
		Note:      envelopeNote(result.Sent, result.Duplicate),
	}, nil
}

func (b *MemberBridge) AskMemory(ctx context.Context, in AskMemoryInput) (EnvelopeOutput, error) {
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
	return b.send(ctx, in.To, protocol.MessageMemoryAsk, in.TaskID, scope, payload, in.IdempotencyKey)
}

func (b *MemberBridge) SubmitResult(ctx context.Context, in SubmitResultInput) (EnvelopeOutput, error) {
	var verification []task.VerificationEvidence
	for _, item := range in.Verification {
		verification = append(verification, task.VerificationEvidence{
			Kind: task.EvidenceKind(item.Kind), Detail: item.Detail,
			SHA256: item.SHA256, Ref: item.Ref,
		})
	}
	var structuredError *task.StructuredError
	if in.Error != nil {
		structuredError = &task.StructuredError{
			Code: task.ErrorCode(in.Error.Code), Detail: in.Error.Detail,
		}
	}
	payload, err := json.Marshal(task.Result{
		Outcome: in.Outcome, Evidence: in.Evidence, Files: in.Files,
		OpenRisks: in.OpenRisks, CitedInsights: in.CitedInsights,
		PlanRevision: in.PlanRevision, ContextHandle: in.ContextHandle,
		Verification: verification, Error: structuredError,
		ExecutedEffects: in.ExecutedEffects,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return b.send(ctx, b.client.MaestroName(), protocol.MessageTaskResult,
		in.TaskID, "pairwise", payload, in.IdempotencyKey)
}

func (b *MemberBridge) ReviewVerdict(ctx context.Context, in ReviewVerdictInput) (EnvelopeOutput, error) {
	var findingCodes []task.ErrorCode
	for _, code := range in.FindingCodes {
		findingCodes = append(findingCodes, task.ErrorCode(code))
	}
	payload, err := json.Marshal(task.ReviewVerdict{
		Verdict: task.Verdict(in.Verdict), Reason: in.Reason,
		Findings: in.Findings, FindingCodes: findingCodes,
		ResultRef: in.ResultRef, Round: in.Round,
		CitedInsights: in.CitedInsights,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return b.send(ctx, b.client.MaestroName(), protocol.MessageReviewVerdict,
		in.TaskID, "pairwise", payload, in.IdempotencyKey)
}

func (b *MemberBridge) TeamStatus(ctx context.Context, _ TeamStatusInput) (TeamStatusOutput, error) {
	status, err := b.client.Status()
	if err != nil {
		return TeamStatusOutput{}, err
	}
	peers, err := b.client.Peers()
	if err != nil {
		return TeamStatusOutput{}, err
	}
	out := TeamStatusOutput{
		Scope: "member", Self: status.Member, Role: string(status.Role),
		Members: []MemberStatus{},
		Queue: map[string]int{
			"pending": status.Pending, "claimed": status.Claimed,
			"refused": status.Refused, "rejected": status.Rejected,
			"outbound_pending": status.OutboundPending,
			"outbound_failed":  status.OutboundFailed,
		},
	}
	// Team board (ADR-0016): ask the maestro for a fresh board
	// and show the newest one already received. MCP never waits
	// for a reply, so the rows can lag one poll behind the
	// request; board_generated_at says how fresh they are.
	if _, err := b.client.RequestTeamBoard(ctx, ""); err == nil {
		out.BoardRequested = true
	}
	board, _, found, err := b.client.LatestTeamBoard()
	if err != nil {
		return TeamStatusOutput{}, err
	}
	if found {
		out.BoardGeneratedAt = board.GeneratedAt.UTC().Format(time.RFC3339)
		for _, member := range board.Members {
			line := MemberStatus{
				Name: member.Name, Role: string(member.Role),
				// The board lists confirmed, non-revoked members
				// only, so a board row is a confirmed teammate.
				Confirmed: true, Presence: member.Presence,
			}
			for _, current := range member.CurrentTasks {
				taskLine := CurrentTaskStatus{
					TaskID: current.TaskID, Title: current.Title,
					State: current.State, Sensitive: current.Sensitive,
				}
				if current.StartedAt != nil {
					taskLine.StartedAt = current.StartedAt.UTC().Format(time.RFC3339)
				}
				line.CurrentTasks = append(line.CurrentTasks, taskLine)
			}
			out.Members = append(out.Members, line)
		}
		out.Note = "Member scope: self, own queue, and the team board (names, roles, presence, current tasks; sensitive tasks show no title or id, and results/evidence never appear). A fresh board was requested; rows are the newest received. " + noWake
		return out, nil
	}
	for _, peer := range peers {
		out.Members = append(out.Members, MemberStatus{
			// A pinned peer is not an owner-confirmation claim:
			// confirmation lives on the maestro roster.
			Name: peer.Identity.Member, Role: string(peer.Identity.Role),
			Confirmed: false, Revoked: peer.Revoked,
		})
	}
	out.Note = "Member scope: self, pinned peers, and own queue; no team board received yet — one was requested, so look again after the next poll. " + noWake
	return out, nil
}

func (b *MemberBridge) ProposeEffect(ctx context.Context, in ProposeEffectInput) (EnvelopeOutput, error) {
	payload, err := json.Marshal(task.EffectProposal{
		EffectType: task.EffectType(in.EffectType), ContextHandle: in.ContextHandle,
		Description: in.Description, Target: in.Target,
		IdempotencyKey: in.EffectKey, PlanRevision: in.PlanRevision,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return b.send(ctx, b.client.MaestroName(), protocol.MessageEffectPropose,
		in.TaskID, "pairwise", payload, in.IdempotencyKey)
}

func (b *MemberBridge) ConfirmEffect(ctx context.Context, in ConfirmEffectInput) (EnvelopeOutput, error) {
	payload, err := json.Marshal(task.EffectConfirmation{
		EffectID: in.EffectID, IdempotencyKey: in.EffectKey,
		Receipt: in.Receipt, PlanRevision: in.PlanRevision,
	})
	if err != nil {
		return EnvelopeOutput{}, err
	}
	return b.send(ctx, b.client.MaestroName(), protocol.MessageEffectConfirm,
		in.TaskID, "pairwise", payload, in.IdempotencyKey)
}
