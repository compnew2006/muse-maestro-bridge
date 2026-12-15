package main

import (
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// Owner gate CLI (Task 9): list pending approvals, record the
// owner's approve/reject, relay an owner override (pause/narrow/
// note to the maestro only), resume a pause, and lower sensitivity (owner
// only). The local CLI is the trusted operator surface: an
// owner-approve here records the owner's decision as reported to
// the maestro agent — auditable, not cryptographic proof.

func printApproval(c *cliEnv, req store.ApprovalRequest) {
	fmt.Fprintf(c.stdout, "%s kind=%s subject=%s task=%s state=%s requested_by=%s categories=%s detail=%q",
		req.ID, req.Kind, req.Subject, req.TaskID, req.State, req.RequestedBy,
		strings.Join(sensitiveActionNames(req.Categories), ","), req.Detail)
	if req.DecidedBy != "" {
		fmt.Fprintf(c.stdout, " decided_by=%s decision_reason=%q", req.DecidedBy, req.DecisionReason)
	}
	fmt.Fprintln(c.stdout)
}

func sensitiveActionNames(actions []task.SensitiveAction) []string {
	names := make([]string, len(actions))
	for i, a := range actions {
		names[i] = string(a)
	}
	return names
}

// alertApprovalRequest persists the gate alert for a CLI-created
// request so it surfaces like service-created gates.
func alertApprovalRequest(st *store.Store, req store.ApprovalRequest) {
	_, _, _ = st.RaiseAlert("owner_approval_needed:"+req.ID, req.Subject,
		fmt.Sprintf("%s waits for owner approval %s: %s. Approve or reject with owner-approve/owner-reject %s.",
			req.Kind, req.ID, req.Detail, req.ID),
		time.Now().UTC(), 0)
}

func (c *cliEnv) cmdOwnerApprovals(args []string) error {
	fs := c.flags("owner-approvals")
	dbPath := c.dbFlag(fs)
	state := fs.String("state", store.ApprovalPending, "pending|approved|rejected|superseded|consumed|all")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	filter := *state
	if filter == "all" {
		filter = ""
	}
	requests, err := st.ListApprovals(filter)
	if err != nil {
		return err
	}
	if len(requests) == 0 {
		fmt.Fprintln(c.stdout, "no owner approvals")
		return nil
	}
	for _, req := range requests {
		printApproval(c, req)
	}
	return nil
}

func (c *cliEnv) cmdOwnerDecide(approve bool) func([]string) error {
	name := "owner-reject"
	if approve {
		name = "owner-approve"
	}
	return func(args []string) error {
		fs := c.flags(name)
		dbPath := c.dbFlag(fs)
		identityPath := c.identityFlag(fs)
		mailboxURL := c.mailboxFlag(fs)
		approval := fs.String("approval", "", "approval id (see owner-approvals)")
		reason := fs.String("reason", "", "owner decision reason (required, recorded)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *approval == "" {
			return fmt.Errorf("--approval is required")
		}
		svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
		if err != nil {
			return err
		}
		defer st.Close()
		req, t, err := svc.DecideOwnerApproval(c.ctx, *approval, approve, *reason)
		if err != nil {
			return err
		}
		printApproval(c, req)
		if t.ID != "" {
			printTask(c, t)
		}
		return nil
	}
}

func (c *cliEnv) cmdOwnerOverride(args []string) error {
	fs := c.flags("owner-override")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	member := fs.String("member", "", "member to notify (default: assignee)")
	action := fs.String("action", "", "pause|narrow|note to the maestro (relayed claims never approve/resume/widen/lower)")
	detail := fs.String("detail", "", "what the owner ordered (recorded)")
	narrowed := fs.String("narrowed-scope", "", "narrowed scope (required for narrow)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, event, err := svc.RelayOwnerOverride(c.ctx, *taskID, *member, *action, *detail, *narrowed)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "override %s action=%s outcome=%s envelope=%s\n",
		event.ID, event.Action, event.Outcome, event.EnvelopeID)
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdOwnerResume(args []string) error {
	fs := c.flags("owner-resume")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	actor := fs.String("actor", "maestro", "maestro (relayed pause only) | owner (any pause)")
	reason := fs.String("reason", "", "why (recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.ResumeOwnerPause(c.ctx, *taskID, *actor, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdTaskLowerSensitivity(args []string) error {
	fs := c.flags("task-lower-sensitivity")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	to := fs.String("to", "", "normal|large (owner only; listed sensitive actions cannot be lowered away)")
	reason := fs.String("reason", "", "owner reason (required, recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.LowerSensitivity(c.ctx, *taskID, task.Sensitivity(*to), *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

// Effect freeze CLI (ADR-0009 phase 3): the owner freezes or
// unfreezes sensitive effects globally, per member, or per task;
// effects-freezes lists what is currently in force. The local
// CLI is the trusted operator surface, as with owner-approve.
func (c *cliEnv) cmdEffectsFreeze(freeze bool) func([]string) error {
	name := "effects-unfreeze"
	if freeze {
		name = "effects-freeze"
	}
	return func(args []string) error {
		fs := c.flags(name)
		dbPath := c.dbFlag(fs)
		identityPath := c.identityFlag(fs)
		mailboxURL := c.mailboxFlag(fs)
		scope := fs.String("scope", store.FreezeScopeGlobal, "global|member|task")
		subject := fs.String("subject", "", "member name or task id (member/task scope)")
		reason := fs.String("reason", "", "owner reason (required, recorded)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
		if err != nil {
			return err
		}
		defer st.Close()
		var record store.EffectFreeze
		if freeze {
			record, err = svc.FreezeEffects(c.ctx, *scope, *subject, *reason)
		} else {
			record, err = svc.UnfreezeEffects(c.ctx, *scope, *subject, *reason)
		}
		if err != nil {
			return err
		}
		verb := "frozen"
		if !freeze {
			verb = "unfrozen"
		}
		fmt.Fprintf(c.stdout, "effects %s scope=%s subject=%q reason=%q\n",
			verb, record.Scope, record.Subject, record.Reason)
		return nil
	}
}

func (c *cliEnv) cmdEffectsFreezes(args []string) error {
	fs := c.flags("effects-freezes")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	freezes, err := st.ActiveEffectFreezes()
	if err != nil {
		return err
	}
	if len(freezes) == 0 {
		fmt.Fprintln(c.stdout, "no effect freezes in force")
		return nil
	}
	for _, f := range freezes {
		fmt.Fprintf(c.stdout, "frozen scope=%s subject=%q by=%s at=%s reason=%q\n",
			f.Scope, f.Subject, f.Actor, f.At.Format(time.RFC3339), f.Reason)
	}
	return nil
}
