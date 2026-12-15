package client

import (
	"context"
	"encoding/json"
	"fmt"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Owner-gate member reports (Task 9, ADR-0006). Direct owner
// intervention in this member's own chat is highest authority:
// the member executes it immediately, stops conflicting work, and
// reports it to the maestro with ReportDirect — the report is
// recorded with this member as reporter and alerts the maestro
// at once. At a sensitive-action point the member requests owner
// approval and waits; any member may raise sensitivity. All
// three travel as strict note to the maestro shapes to the maestro alone.
//
// Each carries the structured maestro-note code where one applies
// (ADR-0008): an approval request or sensitivity raise is
// permission_denied by default (the work waits on the owner's
// permission), a direct note to the maestro report is blocked; the
// WithCode variants let the caller name the precise
// result-error/blocker code instead. The maestro carries the
// code into the task event and audit record.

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
// approve_sensitive/reject_sensitive/lower_sensitivity/note to the maestro;
// narrowedScope only for narrow, target only for lower.
func (c *Client) ReportDirect(ctx context.Context, taskID string, action task.DirectAction, detail, narrowedScope string, target task.Sensitivity, idempotencyKey string) (SendResult, error) {
	return c.ReportDirectWithCode(ctx, taskID, action, detail,
		narrowedScope, target, "", idempotencyKey)
}

// ReportDirectWithCode is ReportDirect with an explicit
// structured maestro-note code (result-error/blocker category).
// Empty code: a direct note to the maestro action defaults to blocked;
// other direct orders are the owner's, not a member failure,
// and carry no code.
func (c *Client) ReportDirectWithCode(ctx context.Context, taskID string, action task.DirectAction, detail, narrowedScope string, target task.Sensitivity, code task.ErrorCode, idempotencyKey string) (SendResult, error) {
	if code == "" && action == task.DirectEscalate {
		code = task.ErrCodeBlocked
	}
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateOwnerOverrideDirect, TaskID: taskID,
		Detail: detail, Code: code, Action: action,
		NarrowedScope: narrowedScope, Sensitivity: target,
	}, idempotencyKey)
}

// RequestOwnerApproval parks the task at the owner gate at the
// sensitive-action point: the named listed actions wait for
// recorded owner approval before execution.
func (c *Client) RequestOwnerApproval(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, idempotencyKey string) (SendResult, error) {
	return c.RequestOwnerApprovalWithCode(ctx, taskID, detail,
		actions, "", idempotencyKey)
}

// RequestOwnerApprovalWithCode is RequestOwnerApproval with an
// explicit structured maestro-note code; empty defaults to
// permission_denied.
func (c *Client) RequestOwnerApprovalWithCode(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, code task.ErrorCode, idempotencyKey string) (SendResult, error) {
	normalized, err := task.NormalizeSensitiveActions(actions)
	if err != nil {
		return SendResult{}, err
	}
	if code == "" {
		code = task.ErrCodePermissionDenied
	}
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateOwnerApproval, TaskID: taskID,
		Detail: detail, Code: code, SensitiveActions: normalized,
	}, idempotencyKey)
}

// RaiseSensitivity reports that the task is sensitive; it parks
// at the owner gate until the owner approves or lowers (only the
// owner lowers).
func (c *Client) RaiseSensitivity(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, idempotencyKey string) (SendResult, error) {
	return c.RaiseSensitivityWithCode(ctx, taskID, detail,
		actions, "", idempotencyKey)
}

// RaiseSensitivityWithCode is RaiseSensitivity with an explicit
// structured maestro-note code; empty defaults to permission_denied.
func (c *Client) RaiseSensitivityWithCode(ctx context.Context, taskID, detail string, actions []task.SensitiveAction, code task.ErrorCode, idempotencyKey string) (SendResult, error) {
	normalized, err := task.NormalizeSensitiveActions(actions)
	if err != nil {
		return SendResult{}, err
	}
	if code == "" {
		code = task.ErrCodePermissionDenied
	}
	return c.sendOwnerEscalate(ctx, task.Escalate{
		Kind: task.EscalateSensitivityRaise, TaskID: taskID,
		Detail: detail, Code: code, SensitiveActions: normalized,
	}, idempotencyKey)
}
