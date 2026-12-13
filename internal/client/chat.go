package client

import (
	"context"
	"encoding/json"
	"fmt"

	"muse-maestro-bridge/internal/chat"
	"muse-maestro-bridge/internal/protocol"
)

// Side-chat replies (owner addition 2026-12-13). The maestro asks
// with chat.open; the woken agent answers exactly one of these to
// the maestro: opened (the side chat exists; title/id when the
// surface exposes them) or unavailable (a reason code on record —
// the agent then works in the current wake turn as the practical
// fallback and asks the owner to open the chat, per the team
// skill). Silence is not an answer.

func (c *Client) sendChatReply(ctx context.Context, typ protocol.MessageType, payload []byte, taskID, idempotencyKey string) (SendResult, error) {
	if err := chat.ValidatePayload(typ, payload); err != nil {
		return SendResult{}, err
	}
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: typ, TaskID: taskID,
		Scope: protocol.ScopePrivate, Payload: payload,
		IdempotencyKey: idempotencyKey,
	})
}

// ReplyChatOpened reports that the requested side chat was opened.
// chatTitle/chatID are reported when the surface exposes them.
func (c *Client) ReplyChatOpened(ctx context.Context, topic, taskID, chatTitle, chatID, idempotencyKey string) (SendResult, error) {
	payload, err := json.Marshal(chat.Opened{
		Topic: topic, ChatTitle: chatTitle, ChatID: chatID, TaskID: taskID,
	})
	if err != nil {
		return SendResult{}, err
	}
	return c.sendChatReply(ctx, protocol.MessageChatOpened, payload, taskID, idempotencyKey)
}

// ReplyChatUnavailable reports that the side chat could not be
// opened, with a closed-set reason code and a human detail.
func (c *Client) ReplyChatUnavailable(ctx context.Context, topic, taskID, reasonCode, detail, idempotencyKey string) (SendResult, error) {
	if !chat.ReasonCode(reasonCode).Valid() {
		return SendResult{}, fmt.Errorf(
			"%w: unknown reason_code %q (no_side_chat_tool|owner_must_open|other)",
			chat.ErrInvalidPayload, reasonCode)
	}
	payload, err := json.Marshal(chat.Unavailable{
		Topic: topic, ReasonCode: chat.ReasonCode(reasonCode),
		Detail: detail, TaskID: taskID,
	})
	if err != nil {
		return SendResult{}, err
	}
	return c.sendChatReply(ctx, protocol.MessageChatUnavailable, payload, taskID, idempotencyKey)
}
