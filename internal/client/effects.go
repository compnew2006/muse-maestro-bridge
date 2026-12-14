package client

// Effects monitor senders (ADR-0009, phase 2): propose an effect
// before executing it and confirm execution with a receipt after
// an allow decision. Both go to the maestro only, bound to the
// task envelope.

import (
	"context"
	"encoding/json"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// ProposeEffect sends an effect.propose to the maestro. The
// decision returns as effect.decision in the inbox; do not
// execute a sensitive or out-of-contract effect on your own
// say-so — deny means stop; needs_approval means wait for the owner's one-effect-once decision, then re-propose with the same key.
func (c *Client) ProposeEffect(ctx context.Context, taskID string, proposal task.EffectProposal, idempotencyKey string) (SendResult, error) {
	if err := proposal.Validate(); err != nil {
		return SendResult{}, err
	}
	payload, err := json.Marshal(proposal)
	if err != nil {
		return SendResult{}, err
	}
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageEffectPropose,
		TaskID: taskID, Scope: protocol.ScopePairwise,
		IdempotencyKey: idempotencyKey, Payload: payload,
	})
}

// ConfirmEffect sends an effect.confirm execution receipt for an
// allowed effect.
func (c *Client) ConfirmEffect(ctx context.Context, taskID string, confirmation task.EffectConfirmation, idempotencyKey string) (SendResult, error) {
	if err := confirmation.Validate(); err != nil {
		return SendResult{}, err
	}
	payload, err := json.Marshal(confirmation)
	if err != nil {
		return SendResult{}, err
	}
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageEffectConfirm,
		TaskID: taskID, Scope: protocol.ScopePairwise,
		IdempotencyKey: idempotencyKey, Payload: payload,
	})
}
