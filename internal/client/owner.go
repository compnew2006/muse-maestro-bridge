package client

import (
	"context"
	"encoding/json"
	"fmt"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/task"
)

// Owner-gate member reports (Task 9, ADR-0006). Direct owner
// intervention in this member's own chat is highest authority:
// the member executes it immediately, stops conflicting work, and
// reports it to the maestro with ReportDirect — the report is
// recorded with this member as reporter and alerts the maestro
// at once. At a sensitive-action point the member requests owner
// approval and waits; any member may raise sensitivity. All
// three travel as strict escalate shapes to the maestro alone.

func (c *Client) sendOwnerEscalate(ctx context.Context, esc task.Escalate, idempotencyKey string) (SendResult, error) {
	payload, err := json.Marshal(esc)
	if err != nil {
		return SendResult{}, err
	}
	if _, err := task.ParseEscalate(payload); err != nil {
		return SendResult{}, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
	}
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageEscalate,
		TaskID: esc.TaskID, Scope: protocol.ScopePrivate,
		Payload: payload, IdempotencyKey: idempotencyKey,
	})
}

// ReportDirect reports a direct owner order given in this
// member's chat. action is pause/narrow/resume/cancel/
// approve_sensitive/reject_sensitive/lower_sensitivity/escalate;
// narrowedScope only for narrow, target only for lower.
func (c *Client) ReportDirect(ctx context.Context, taskID string, action task.DirectAction, detail, narrowedScope string, target task.Sensitivity, idempotencyKey string) (SendResult, error) {
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateOwnerOverrideDirect, TaskID: taskID,
		Detail: detail, Action: action, NarrowedScope: narrowedScope,
		Sensitivity: target,
	}, idempotencyKey)
}

// RequestOwnerApproval parks the task at the owner gate at the
// sensitive-action point: the named listed actions wait for
// recorded owner approval before execution.
func (c *Client) RequestOwnerApproval(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, idempotencyKey string) (SendResult, error) {
	normalized, err := task.NormalizeSensitiveActions(actions)
	if err != nil {
		return SendResult{}, err
	}
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateOwnerApproval, TaskID: taskID,
		Detail: detail, SensitiveActions: normalized,
	}, idempotencyKey)
}

// RaiseSensitivity reports that the task is sensitive; it parks
// at the owner gate until the owner approves or lowers (only the
// owner lowers).
func (c *Client) RaiseSensitivity(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, idempotencyKey string) (SendResult, error) {
	normalized, err := task.NormalizeSensitiveActions(actions)
	if err != nil {
		return SendResult{}, err
	}
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateSensitivityRaise, TaskID: taskID,
		Detail: detail, SensitiveActions: normalized,
	}, idempotencyKey)
}
