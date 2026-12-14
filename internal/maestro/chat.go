package maestro

import (
	"context"
	"encoding/json"
	"fmt"

	"wakilmesh/internal/chat"
	"wakilmesh/internal/protocol"
)

// ChatOpen asks a member to open a new side chat in the member's
// own account on topic, for purpose, optionally bound to a task
// (owner addition 2026-12-13). The request is a sealed chat.open
// envelope, durably queued like all maestro mail, so an absent
// member receives it on return; presence (maestro presence) shows
// whether the member is around to act on it now. The member
// answers chat.opened or chat.unavailable — unavailability raises a
// persisted alert in Submit, because the owner may have to open
// the chat. idempotencyKey makes a retry safe: same key+content
// returns the original envelope with duplicate=true.
func (s *Service) ChatOpen(ctx context.Context, member, topic, purpose, taskID, idempotencyKey string) (protocol.Envelope, bool, error) {
	if member == s.cfg.Name {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: chat.open asks a member, not the maestro itself")
	}
	member = s.canonical(member)
	recipient, ok, err := s.store.GetMember(member)
	if err != nil {
		return protocol.Envelope{}, false, err
	}
	if !ok {
		return protocol.Envelope{}, false, fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)
	}
	if recipient.Revoked {
		return protocol.Envelope{}, false, fmt.Errorf("%w: %s", protocol.ErrRevokedMember, member)
	}
	payload, err := json.Marshal(chat.Open{Topic: topic, Purpose: purpose, TaskID: taskID})
	if err != nil {
		return protocol.Envelope{}, false, err
	}
	if _, err := chat.ParseOpen(payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	return s.sendAsMaestro(ctx, member, protocol.MessageChatOpen,
		taskID, protocol.ScopePrivate, idempotencyKey, payload, true)
}
