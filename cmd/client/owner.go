package main

import (
	"fmt"
	"strings"

	"wakilmesh/internal/client"
	"wakilmesh/internal/task"
)

// Owner-gate member CLI (Task 9): report direct owner
// intervention from this member's chat, request owner approval at
// a sensitive-action point, or raise sensitivity. All three send
// strict note to the maestro shapes to the maestro alone.

func parseSensitiveActions(raw string) []task.SensitiveAction {
	var actions []task.SensitiveAction
	for _, name := range strings.Split(raw, ",") {
		if name = strings.TrimSpace(name); name != "" {
			actions = append(actions, task.SensitiveAction(name))
		}
	}
	return actions
}

func (c *cliEnv) printSendResult(result client.SendResult) {
	state := "queued"
	if result.Sent {
		state = "sent"
	}
	if result.Duplicate {
		state += " (duplicate, already queued)"
	}
	fmt.Fprintf(c.stdout, "%s %s to %s (%s)\n", state, result.Envelope.ID, result.Envelope.To, result.Envelope.Type)
}

func (c *cliEnv) cmdOwnerDirectReport(args []string) error {
	fs := c.flags("owner-direct-report")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	taskID := fs.String("task", "", "task id")
	action := fs.String("action", "", "pause|narrow|resume|cancel|approve_sensitive|reject_sensitive|lower_sensitivity|note to the maestro")
	detail := fs.String("detail", "", "what the owner ordered in your chat (recorded with you as reporter)")
	narrowed := fs.String("narrowed-scope", "", "narrowed scope (narrow only)")
	to := fs.String("to", "", "lower target normal|large (lower_sensitivity only)")
	code := fs.String("code", "", "structured maestro-note code (result-error/blocker category; default blocked for action note to the maestro)")
	key := fs.String("idempotency-key", "", "retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.ReportDirectWithCode(c.ctx, *taskID, task.DirectAction(*action),
		*detail, *narrowed, task.Sensitivity(*to), task.ErrorCode(*code), *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}

func (c *cliEnv) cmdOwnerApprovalRequest(args []string) error {
	fs := c.flags("owner-approval-request")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	taskID := fs.String("task", "", "task id")
	detail := fs.String("detail", "", "the sensitive action waiting (recorded)")
	actions := fs.String("sensitive-actions", "", "comma-separated approved-list actions")
	code := fs.String("code", "", "structured maestro-note code (result-error/blocker category; default permission_denied)")
	key := fs.String("idempotency-key", "", "retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.RequestOwnerApprovalWithCode(c.ctx, *taskID, *detail,
		parseSensitiveActions(*actions), task.ErrorCode(*code), *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}

func (c *cliEnv) cmdSensitivityRaise(args []string) error {
	fs := c.flags("sensitivity-raise")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	taskID := fs.String("task", "", "task id")
	detail := fs.String("detail", "", "why it is sensitive (recorded)")
	actions := fs.String("sensitive-actions", "", "comma-separated approved-list actions (optional)")
	code := fs.String("code", "", "structured maestro-note code (result-error/blocker category; default permission_denied)")
	key := fs.String("idempotency-key", "", "retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.RaiseSensitivityWithCode(c.ctx, *taskID, *detail,
		parseSensitiveActions(*actions), task.ErrorCode(*code), *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}
