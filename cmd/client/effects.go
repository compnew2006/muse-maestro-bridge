package main

// Effects monitor CLI (ADR-0009, phases 2-3): propose an effect
// before executing it; the maestro's decision returns as
// effect.decision in the inbox. Deny means stop; needs_approval means wait for owner
// approval, then re-propose with the same key. Confirm an allowed effect with its receipt.

import (
	"fmt"

	"wakilmesh/internal/task"
)

func (c *cliEnv) cmdEffectPropose(args []string) error {
	fs := c.flags("effect-propose")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	taskID := fs.String("task", "", "task id the effect belongs to")
	effectType := fs.String("type", "", "external_send|external_publish|spend|delete_overwrite|settings_change|disclose|internal_write|read_only")
	handle := fs.String("context-handle", "", "contract context handle from task.assign")
	description := fs.String("description", "", "what the effect does")
	target := fs.String("target", "", "who or what the effect acts on")
	effectKey := fs.String("effect-key", "", "idempotency key for this effect (redelivery is the same effect)")
	planRevision := fs.Int("plan-revision", 1, "plan revision this proposal answers")
	key := fs.String("idempotency-key", "", "envelope retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *taskID == "" || *effectType == "" || *handle == "" || *effectKey == "" {
		return fmt.Errorf("--task, --type, --context-handle and --effect-key are required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.ProposeEffect(c.ctx, *taskID, task.EffectProposal{
		EffectType: task.EffectType(*effectType), ContextHandle: *handle,
		Description: *description, Target: *target,
		IdempotencyKey: *effectKey, PlanRevision: *planRevision,
	}, *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	fmt.Fprintln(c.stdout, "effect proposed; wait for effect.decision — deny means stop; needs_approval means wait for the owner's one-effect-once decision, then re-propose with the same key")
	return nil
}

func (c *cliEnv) cmdEffectConfirm(args []string) error {
	fs := c.flags("effect-confirm")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	taskID := fs.String("task", "", "task id the effect belongs to")
	effectID := fs.Int64("effect-id", 0, "effect id from the allow decision")
	effectKey := fs.String("effect-key", "", "the proposal's effect idempotency key")
	receipt := fs.String("receipt", "", "execution receipt: what happened, with its reference")
	planRevision := fs.Int("plan-revision", 1, "plan revision this confirmation answers")
	key := fs.String("idempotency-key", "", "envelope retry-safe idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *taskID == "" || *effectID < 1 || *effectKey == "" || *receipt == "" {
		return fmt.Errorf("--task, --effect-id, --effect-key and --receipt are required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.ConfirmEffect(c.ctx, *taskID, task.EffectConfirmation{
		EffectID: *effectID, IdempotencyKey: *effectKey,
		Receipt: *receipt, PlanRevision: *planRevision,
	}, *key)
	if err != nil {
		return err
	}
	c.printSendResult(result)
	return nil
}
