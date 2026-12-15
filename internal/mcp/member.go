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
	// unless the newest one received is seconds old (coalesced,
	// so repeated status looks do not queue a request each), and
	// show the newest board received. MCP never waits for a
	// reply, so the rows can lag one poll behind the request;
	// board_generated_at says how fresh they are, and the note
	// says exactly whether a request was queued, skipped as
	// fresh enough, or failed.
	requested, requestErr := b.client.RequestTeamBoardIfStale(ctx, 0)
	out.BoardRequested = requested
	board, _, found, err := b.client.LatestTeamBoard()
	if err != nil {
		return TeamStatusOutput{}, err
	}
	boardNote := func() string {
		switch {
		case requestErr != nil:
			return fmt.Sprintf("A fresh board request failed (%v); rows are the newest received, if any.", requestErr)
		case requested:
			return "A fresh board was requested; rows are the newest received."
		default:
			return "The newest board is seconds old, so no fresh board was re-requested (coalesced)."
		}
	}
	if found {
		out.BoardGeneratedAt = board.GeneratedAt.UTC().Format(time.RFC3339)
		out.OmittedMembers = board.OmittedMembers
		onBoard := make(map[string]bool, len(board.Members))
		for _, member := range board.Members {
			onBoard[member.Name] = true
			out.Members = append(out.Members, boardMemberStatus(member))
		}
		// Pinned peers the board does not list stay visible:
		// the board is the confirmed roster, a pinned peer may
		// be pending, revoked, or simply not confirmed yet, and
		// dropping them once a board exists would hide exactly
		// the peers the member pinned by hand.
		for _, peer := range peers {
			if onBoard[peer.Identity.Member] {
				continue
			}
			out.Members = append(out.Members, MemberStatus{
				// A pinned peer is not an owner-confirmation
				// claim: confirmation lives on the maestro
				// roster.
				Name: peer.Identity.Member, Role: string(peer.Identity.Role),
				Confirmed: false, Revoked: peer.Revoked,
			})
		}
		out.Note = "Member scope: self, own queue, the team board (names, roles, presence, current tasks; sensitive tasks show no title or id, and results/evidence never appear), and any pinned peers the board does not list. " + boardNote() + " " + noWake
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
	out.Note = "Member scope: self, pinned peers, and own queue; no team board received yet. " + boardNote() + " Look again after the next poll. " + noWake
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
