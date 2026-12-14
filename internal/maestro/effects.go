package maestro

// Effects monitor relay (ADR-0009, phase 2): after the store
// decides a proposal/confirmation inside the accept transaction,
// the decision goes back to the member as effect.decision,
// idempotency-keyed on the proposal envelope so a redelivery
// never queues a second copy. A refused proposal (not the
// assignee, stale plan, handle mismatch) gets an escalate notice
// naming the refusal, never silence.

import (
	"context"
	"encoding/json"
	"fmt"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

func (s *Service) afterEffectOutcome(ctx context.Context, env protocol.Envelope, outcome *store.EffectOutcome) {
	if outcome == nil {
		return
	}
	if outcome.Refusal != "" {
		s.notifyMember(ctx, env.From, "effect_refused", env.TaskID,
			fmt.Sprintf("effect %s for task %s refused: %s", env.Type, env.TaskID, outcome.Refusal),
			"effect-notice:"+env.ID+":refused")
		return
	}
	payload, err := json.Marshal(outcome.DecisionPayload())
	if err != nil {
		s.cfg.Logger.Warn("effect decision marshal", "error", err)
		return
	}
	if _, _, err := s.sendAsMaestro(ctx, env.From, protocol.MessageEffectDecision,
		env.TaskID, protocol.ScopePairwise,
		"effect-decision:"+env.ID, payload, true); err != nil {
		s.cfg.Logger.Warn("effect decision send", "member", env.From, "error", err)
	}
	if outcome.Record.Decision == task.EffectNeedsApproval {
		s.raiseAlert(ctx, fmt.Sprintf("effect_needs_approval:%d", outcome.Record.ID),
			env.From, fmt.Sprintf(
				"effect %d (%s, target %s) on task %s needs recorded owner approval for this effect before execution; description: %s",
				outcome.Record.ID, outcome.Record.EffectType, outcome.Record.Target,
				env.TaskID, outcome.Record.Description))
	}
}
