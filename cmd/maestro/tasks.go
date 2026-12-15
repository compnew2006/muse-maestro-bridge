package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// Task lifecycle CLI (Task 7): the maestro agent's surface for
// assignment and recovery. Assign records the task durably and
// sends the sealed envelope; reassign/resume/resolve/cancel are
// the maestro's decisions after decline or stuck note to the maestro, each
// with a recorded reason. A running task cannot be reassigned
// (note to the maestro first) and a never-auto-retry unknown outcome
// blocks reassignment until task-resolve settles it.

func printTask(c *cliEnv, t store.Task) {
	fmt.Fprintf(c.stdout, "%s state=%s mode=%s assignee=%s attempt=%d sensitivity=%s side_effect=%s title=%q",
		t.ID, t.State, t.Mode, t.Assignee, t.Attempt, t.Sensitivity, t.SideEffectClass, t.Title)
	if t.Deadline != nil {
		fmt.Fprintf(c.stdout, " deadline=%s", t.Deadline.Format(time.RFC3339))
	}
	if t.ResultEnvelopeID != "" {
		fmt.Fprintf(c.stdout, " result=%s", t.ResultEnvelopeID)
	}
	if t.AcceptedResultEnvelopeID != "" {
		fmt.Fprintf(c.stdout, " accepted_result=%s", t.AcceptedResultEnvelopeID)
	}
	if t.RepairRounds > 0 {
		fmt.Fprintf(c.stdout, " repair_rounds=%d", t.RepairRounds)
	}
	if t.StuckReason != "" {
		fmt.Fprintf(c.stdout, " stuck=%s", t.StuckReason)
	}
	contract, _ := store.EffectiveContract(t)
	kinds := make([]string, len(contract.RequiredEvidence))
	for i, kind := range contract.RequiredEvidence {
		kinds[i] = string(kind)
	}
	effects := make([]string, len(contract.AllowedEffects))
	for i, effect := range contract.AllowedEffects {
		effects[i] = string(effect)
	}
	fmt.Fprintf(c.stdout, " context_handle=%s required_evidence=%s allowed_effects=%s time_budget_seconds=%d",
		contract.ContextHandle, strings.Join(kinds, ","),
		strings.Join(effects, ","), contract.TimeBudgetSeconds)
	fmt.Fprintf(c.stdout, " plan_revision=%d classification=%q sensitive_actions=%s owner_approval=%s",
		t.PlanRevision, t.ClassificationReason,
		strings.Join(sensitiveActionNames(t.SensitiveActions), ","), t.OwnerApprovalState)
	if t.OwnerApprovalID != "" {
		fmt.Fprintf(c.stdout, " approval=%s", t.OwnerApprovalID)
	}
	if t.PausedFrom != "" {
		fmt.Fprintf(c.stdout, " paused_from=%s", t.PausedFrom)
	}
	if t.PauseSource != "" {
		fmt.Fprintf(c.stdout, " pause_source=%s pause_reason=%q", t.PauseSource, t.PauseReason)
	}
	if t.NarrowedScope != "" {
		fmt.Fprintf(c.stdout, " narrowed_scope=%q", t.NarrowedScope)
	}
	fmt.Fprintln(c.stdout)
}

func (c *cliEnv) cmdTaskAssign(args []string) error {
	fs := c.flags("task-assign")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task-id", "", "task id (default: generated; reuse with same brief = retry)")
	member := fs.String("member", "", "named assignee (default assignment mode)")
	available := fs.Bool("available", false, "put in the available queue instead of naming a member")
	candidates := fs.String("candidates", "", "comma-separated eligible members for --available (default: any)")
	title := fs.String("title", "", "task title")
	goal := fs.String("goal", "", "what done looks like")
	scopeOfWork := fs.String("scope-of-work", "", "bounds of the work")
	deliverable := fs.String("deliverable", "", "what the result must contain")
	sensitivity := fs.String("sensitivity", "normal", "normal|large|sensitive (reviewers: 1/2/2; sensitive waits for owner approval)")
	classification := fs.String("classification-reason", "", "why this classification (required, recorded)")
	sensitiveActions := fs.String("sensitive-actions", "", "comma-separated approved-list actions: money,secrets_permissions,irreversible_delete_overwrite,external_send_publish,production_settings_deploy,disclosure_legal_commitment,never_auto_retry_unresolved")
	sideEffect := fs.String("side-effect", "repeatable", "repeatable|idempotent-keyed|never-auto-retry")
	deadline := fs.String("deadline", "", "optional RFC3339 deadline")
	contextHandle := fs.String("context-handle", "", "contract context handle (default: ctx-<task-id>)")
	fileScope := fs.String("file-scope", "", "contract file scope, comma-separated (default: scope_of_work)")
	tools := fs.String("tools", "", "contract tools, comma-separated (default: exec,read,write)")
	timeBudget := fs.Int("time-budget-seconds", 0, "contract time budget in seconds (default: 14400)")
	allowedActions := fs.String("allowed-actions", "", "contract allowed actions, comma-separated (default: read,test,write)")
	requiredEvidence := fs.String("required-evidence", "", "contract required evidence kinds, comma-separated: tests_passed,file_checksum,source_confirmed,qualified_review,execution_receipt (default: execution_receipt)")
	allowedEffects := fs.String("allowed-effects", "", "contract effect types the task may propose, comma-separated: external_send,external_publish,spend,delete_overwrite,settings_change,disclose,internal_write,read_only (default: read_only,internal_write; a sensitive effect parks the task at the owner gate)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *available == (*member != "") {
		return fmt.Errorf("exactly one of --member or --available is required")
	}
	var candidateList []string
	if *candidates != "" {
		for _, name := range strings.Split(*candidates, ",") {
			if name = strings.TrimSpace(name); name != "" {
				candidateList = append(candidateList, name)
			}
		}
	}
	var actions []task.SensitiveAction
	if *sensitiveActions != "" {
		for _, name := range strings.Split(*sensitiveActions, ",") {
			if name = strings.TrimSpace(name); name != "" {
				actions = append(actions, task.SensitiveAction(name))
			}
		}
	}
	split := func(value string) []string {
		var out []string
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				out = append(out, entry)
			}
		}
		return out
	}
	var evidence []task.EvidenceKind
	for _, kind := range split(*requiredEvidence) {
		evidence = append(evidence, task.EvidenceKind(kind))
	}
	var effects []task.EffectType
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "allowed-effects" {
			// Flag present, even empty: an explicit declaration
			// FillContract must judge, not silently widen.
			effects = []task.EffectType{}
		}
	})
	for _, effect := range split(*allowedEffects) {
		effects = append(effects, task.EffectType(effect))
	}
	// Declared contract fields win; the maestro fills the rest
	// from the default, so the assignment always carries one.
	contract := &task.Contract{
		ContextHandle: *contextHandle, FileScope: split(*fileScope),
		Tools: split(*tools), TimeBudgetSeconds: *timeBudget,
		AllowedActions: split(*allowedActions), RequiredEvidence: evidence,
		AllowedEffects: effects,
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	created, err := svc.AssignTask(c.ctx, maestro.AssignTaskParams{
		TaskID: *taskID, Member: *member, Candidates: candidateList,
		Assign: task.Assign{
			Title: *title, Goal: *goal, ScopeOfWork: *scopeOfWork,
			Sensitivity:          task.Sensitivity(*sensitivity),
			ClassificationReason: *classification,
			SensitiveActions:     actions,
			SideEffectClass:      task.SideEffectClass(*sideEffect),
			Deliverable:          *deliverable, Deadline: *deadline,
			Contract: contract,
		},
	})
	if err != nil {
		return err
	}
	printTask(c, created)
	// Named assignment queues durably for an absent member by
	// design; say so instead of letting it look dispatched.
	// Available-queue assignment already dispatches to present
	// members only.
	if *member != "" {
		if rows, err := svc.Presence(); err == nil {
			for _, row := range rows {
				if row.Member.Name == *member && row.State != maestro.PresencePresent {
					fmt.Fprintf(c.stderr,
						"note: %s is %s (last seen %s); named task queues durably and delivers on return — use --available to dispatch to a present member instead\n",
						*member, row.State, formatAge(row.SeenAge))
				}
			}
		}
	}
	return nil
}

func (c *cliEnv) cmdTasks(args []string) error {
	fs := c.flags("tasks")
	dbPath := c.dbFlag(fs)
	state := fs.String("state", "", "only this state (available|assigned|running|awaiting_review|awaiting_tiebreak|repair|noted to the maestro_owner|rejected|accepted|awaiting_assignment|stuck|outcome_unknown|outcome_resolved|awaiting_owner_approval|paused_owner|cancelled)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	tasks, err := st.ListTasks(store.TaskState(*state))
	if err != nil {
		return err
	}
	if total, err := st.CountFalseCommits(""); err == nil && total > 0 {
		fmt.Fprintf(c.stdout, "false_commits=%d (completion claims returned by the verification gate; see task-show)\n", total)
	}
	if total, err := st.CountHonestErrors(""); err == nil && total > 0 {
		fmt.Fprintf(c.stdout, "honest_errors=%d (honest structured errors returned by the gate; not false commits)\n", total)
	}
	if len(tasks) == 0 {
		fmt.Fprintln(c.stdout, "no tasks")
		return nil
	}
	for _, t := range tasks {
		printTask(c, t)
	}
	return nil
}

func (c *cliEnv) cmdTaskShow(args []string) error {
	fs := c.flags("task-show")
	dbPath := c.dbFlag(fs)
	taskID := fs.String("task", "", "task id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	t, found, err := st.GetTask(*taskID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("task %q not found", *taskID)
	}
	printTask(c, t)
	fmt.Fprintf(c.stdout, "candidates=%s excluded=%s past_assignees=%s\n",
		strings.Join(t.Candidates, ","), strings.Join(t.Excluded, ","),
		strings.Join(t.PastAssignees, ","))
	results, err := st.TaskResults(*taskID)
	if err != nil {
		return err
	}
	for _, rec := range results {
		fmt.Fprintf(c.stdout, "result %s from=%s disposition=%s at=%s\n",
			rec.EnvelopeID, rec.From, rec.Disposition, rec.At.Format(time.RFC3339))
	}
	falseCommits, err := st.FalseCommits(*taskID)
	if err != nil {
		return err
	}
	falseCount, honestCount := 0, 0
	for _, commit := range falseCommits {
		if commit.Honest {
			honestCount++
		} else {
			falseCount++
		}
	}
	fmt.Fprintf(c.stdout, "false_commits=%d honest_errors=%d\n", falseCount, honestCount)
	for _, commit := range falseCommits {
		kind := "false_commit"
		if commit.Honest {
			kind = "honest_error"
		}
		fmt.Fprintf(c.stdout, "%s %s from=%s code=%s detail=%q at=%s\n",
			kind, commit.EnvelopeID, commit.From, commit.Code, commit.Detail,
			commit.At.Format(time.RFC3339))
	}
	rounds, err := st.ReviewRounds(*taskID)
	if err != nil {
		return err
	}
	for _, detail := range rounds {
		fmt.Fprintf(c.stdout, "review round=%d state=%s required=%d result=%s executor=%s",
			detail.Round.Round, detail.Round.State, detail.Round.Required,
			detail.Round.ResultEnvelopeID, detail.Round.Executor)
		if detail.Round.DecidedBy != "" {
			fmt.Fprintf(c.stdout, " decided_by=%s decision=%s",
				detail.Round.DecidedBy, detail.Round.Decision)
		}
		fmt.Fprintln(c.stdout)
		for _, seat := range detail.Assignments {
			fmt.Fprintf(c.stdout, "  reviewer=%s verdict=%s\n", seat.Reviewer, seat.Verdict)
		}
	}
	approvals, err := st.ListApprovals("")
	if err != nil {
		return err
	}
	for _, req := range approvals {
		if req.TaskID == *taskID {
			fmt.Fprintf(c.stdout, "approval ")
			printApproval(c, req)
		}
	}
	events, err := st.OverrideEvents(*taskID)
	if err != nil {
		return err
	}
	for _, ev := range events {
		fmt.Fprintf(c.stdout, "override %s source=%s action=%s actor=%s outcome=%s detail=%q\n",
			ev.ID, ev.Source, ev.Action, ev.Actor, ev.Outcome, ev.Detail)
	}
	return nil
}

func (c *cliEnv) cmdTaskReassign(args []string) error {
	fs := c.flags("task-reassign")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	member := fs.String("member", "", "new assignee")
	reason := fs.String("reason", "", "why (recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.ReassignTask(c.ctx, *taskID, *member, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdTaskResume(args []string) error {
	fs := c.flags("task-resume")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	reason := fs.String("reason", "", "why (recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.ResumeTask(*taskID, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdTaskResolve(args []string) error {
	fs := c.flags("task-resolve")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	resolution := fs.String("resolution", "", "happened|did_not_happen")
	reason := fs.String("reason", "", "evidence for the resolution (recorded)")
	actor := fs.String("actor", "maestro", "who resolved it (maestro|owner)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.ResolveOutcome(*taskID, store.OutcomeResolution(*resolution), *actor, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdTaskCancel(args []string) error {
	fs := c.flags("task-cancel")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	reason := fs.String("reason", "", "why (recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.CancelTask(c.ctx, *taskID, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

// Review CLI (Task 8): review-open dispatches the quorum the
// sensitivity requires (auto-selected unless --reviewers names the
// seats), review-decide is the maestro tie-break or the owner's
// decision on a repair-cap note to the maestro, and task-raise-sensitivity
// records a member raising the classification (widening an open
// round's quorum). There is no direct accept command: a result
// wins only through a completed round.
func (c *cliEnv) cmdReviewOpen(args []string) error {
	fs := c.flags("review-open")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id with a result awaiting review")
	reviewers := fs.String("reviewers", "", "comma-separated reviewer seats (default: auto-select eligible)")
	criteria := fs.String("criteria", "", "review criteria (default: from the task brief)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var seats []string
	if *reviewers != "" {
		for _, name := range strings.Split(*reviewers, ",") {
			if name = strings.TrimSpace(name); name != "" {
				seats = append(seats, name)
			}
		}
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	detail, err := svc.DispatchReview(c.ctx, *taskID, seats, *criteria)
	if err != nil {
		return err
	}
	names := make([]string, len(detail.Assignments))
	for i, seat := range detail.Assignments {
		names[i] = seat.Reviewer
	}
	fmt.Fprintf(c.stdout, "task %s review round=%d state=%s required=%d reviewers=%s result=%s\n",
		detail.Round.TaskID, detail.Round.Round, detail.Round.State,
		detail.Round.Required, strings.Join(names, ","), detail.Round.ResultEnvelopeID)
	return nil
}

func (c *cliEnv) cmdReviewDecide(args []string) error {
	fs := c.flags("review-decide")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	decision := fs.String("decision", "", "accept|repair|reject")
	reason := fs.String("reason", "", "why (recorded)")
	actor := fs.String("actor", "maestro", "who decides (maestro tie-break | owner on note to the maestro)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.DecideReview(c.ctx, *taskID, task.Verdict(*decision), *actor, *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

// cmdReviewOwnerClose is the owner's exception close for a
// pending result no reviewer quorum can structurally judge
// (executor is the only reviewer, say): accept|reject with a
// recorded reason. The store does not accept it when a quorum is
// structurally available, a decidable round exists, or a verdict
// is already recorded — it is not a shortcut around review.
func (c *cliEnv) cmdReviewOwnerClose(args []string) error {
	fs := c.flags("review-owner-close")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id with a result awaiting review")
	decision := fs.String("decision", "", "accept|reject (repair is not an owner exception)")
	reason := fs.String("reason", "", "why (recorded, required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *taskID == "" {
		return fmt.Errorf("--task is required")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.OwnerExceptionClose(c.ctx, *taskID, task.Verdict(*decision), *reason)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdReviewReplaceSeat(args []string) error {
	fs := c.flags("review-replace-seat")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	oldSeat := fs.String("old", "", "seated reviewer who vanished/was revoked")
	newSeat := fs.String("new", "", "eligible replacement reviewer")
	reason := fs.String("reason", "", "why (recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	detail, err := svc.ReplaceReviewer(c.ctx, *taskID, *oldSeat, *newSeat, *reason)
	if err != nil {
		return err
	}
	names := make([]string, len(detail.Assignments))
	for i, seat := range detail.Assignments {
		names[i] = seat.Reviewer
	}
	fmt.Fprintf(c.stdout, "task %s review round=%d reviewers=%s (seat %s -> %s)\n",
		detail.Round.TaskID, detail.Round.Round, strings.Join(names, ","), *oldSeat, *newSeat)
	return nil
}

func (c *cliEnv) cmdTaskRaiseSensitivity(args []string) error {
	fs := c.flags("task-raise-sensitivity")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	actor := fs.String("actor", "", "member raising the classification")
	reason := fs.String("reason", "", "why (recorded)")
	sensitiveActions := fs.String("sensitive-actions", "", "comma-separated listed actions the raise discovered; a new one reopens the owner gate even after an earlier approval")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var actions []task.SensitiveAction
	if *sensitiveActions != "" {
		for _, name := range strings.Split(*sensitiveActions, ",") {
			if name = strings.TrimSpace(name); name != "" {
				actions = append(actions, task.SensitiveAction(name))
			}
		}
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.RaiseSensitivityWithActions(c.ctx, *taskID, *actor, *reason, actions)
	if err != nil {
		return err
	}
	printTask(c, updated)
	return nil
}

func (c *cliEnv) cmdTaskDispatch(args []string) error {
	fs := c.flags("task-dispatch")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	dispatched, err := svc.DispatchAvailable(c.ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "dispatched %d task(s)\n", dispatched)
	return nil
}

func (c *cliEnv) cmdTaskCheckStuck(args []string) error {
	fs := c.flags("task-check-stuck")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	escalated, err := svc.CheckStuck(c.ctx)
	if err != nil {
		return err
	}
	if len(escalated) == 0 {
		fmt.Fprintln(c.stdout, "no stuck tasks")
		return nil
	}
	for _, t := range escalated {
		printTask(c, t)
	}
	return nil
}

// cmdTaskEffects lists one task's effect log: every proposal, the
// monitor's decision and rule, and confirmation state (ADR-0009).
func (c *cliEnv) cmdTaskEffects(args []string) error {
	fs := c.flags("task-effects")
	dbPath := c.dbFlag(fs)
	taskID := fs.String("task", "", "task id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *taskID == "" {
		return fmt.Errorf("--task is required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	effects, err := st.Effects(*taskID)
	if err != nil {
		return err
	}
	if len(effects) == 0 {
		fmt.Fprintf(c.stdout, "no effects recorded for task %s\n", *taskID)
		return nil
	}
	for _, e := range effects {
		fmt.Fprintf(c.stdout, "effect %d type=%s decision=%s code=%s target=%q key=%s from=%s confirmed=%v approval=%s approval_state=%s at=%s rule=%q\n",
			e.ID, e.EffectType, e.Decision, e.Code, e.Target,
			e.IdempotencyKey, e.From, e.Confirmed,
			e.ApprovalID, e.ApprovalState,
			e.At.Format(time.RFC3339), e.Rule)
	}
	return nil
}
