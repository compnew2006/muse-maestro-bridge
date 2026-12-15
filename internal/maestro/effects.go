package maestro

// Effects monitor relay (ADR-0009, phases 2–3): after the store
// decides a proposal/confirmation inside the accept transaction,
// the decision goes back to the member as effect.decision,
// idempotency-keyed on the proposal envelope so a redelivery
// never queues a second copy. A refused proposal (not the
// assignee, stale plan, handle mismatch) gets a note to the maestro notice
// naming the decline, never silence.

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
	if outcome.Decline != "" {
		s.notifyMember(ctx, env.From, "effect_refused", env.TaskID,
			fmt.Sprintf("effect %s for task %s refused: %s", env.Type, env.TaskID, outcome.Decline),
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
			s.canonical(env.From), fmt.Sprintf(
				"effect %d (%s, target %s) on task %s needs recorded owner approval for this effect before execution; approval %s; description: %s. Approve or reject with owner-approve/owner-reject --approval %s.",
				outcome.Record.ID, outcome.Record.EffectType, outcome.Record.Target,
				env.TaskID, outcome.Record.ApprovalID, outcome.Record.Description,
				outcome.Record.ApprovalID))
	}
}

// FreezeEffects records an owner freeze of sensitive effects
// (global/member/task scope) and alerts; UnfreezeEffects lifts
// it. Only the owner's recorded decision moves either way —
// the store does not accept any other actor.
func (s *Service) FreezeEffects(ctx context.Context, scope, subject, reason string) (store.EffectFreeze, error) {
	return s.setEffectFreeze(ctx, scope, subject, reason, true)
}

func (s *Service) UnfreezeEffects(ctx context.Context, scope, subject, reason string) (store.EffectFreeze, error) {
	return s.setEffectFreeze(ctx, scope, subject, reason, false)
}

func (s *Service) setEffectFreeze(ctx context.Context, scope, subject, reason string, freeze bool) (store.EffectFreeze, error) {
	var (
		record store.EffectFreeze
		err    error
	)
	if freeze {
		record, err = s.store.FreezeEffects(scope, subject, "owner", reason, s.now())
	} else {
		record, err = s.store.UnfreezeEffects(scope, subject, "owner", reason, s.now())
	}
	if err != nil {
		return record, err
	}
	verb := "froze"
	if !freeze {
		verb = "unfroze"
	}
	s.raiseAlert(ctx, "effect_"+record.Action+":"+scope+":"+subject, subject,
		fmt.Sprintf("owner %s sensitive effects (scope %s, subject %q): %s",
			verb, scope, subject, reason))
	return record, nil
}
