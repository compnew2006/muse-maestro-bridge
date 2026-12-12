package main

import (
	"fmt"
	"strings"
	"time"

	"muse-maestro-bridge/internal/maestro"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Task lifecycle CLI (Task 7): the maestro agent's surface for
// assignment and recovery. Assign records the task durably and
// sends the sealed envelope; reassign/resume/resolve/cancel are
// the maestro's decisions after decline or stuck escalation, each
// with a recorded reason. A running task cannot be reassigned
// (escalation first) and a never-auto-retry unknown outcome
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
	if t.StuckReason != "" {
		fmt.Fprintf(c.stdout, " stuck=%s", t.StuckReason)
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
	sensitivity := fs.String("sensitivity", "normal", "normal|sensitive")
	sideEffect := fs.String("side-effect", "repeatable", "repeatable|idempotent-keyed|never-auto-retry")
	deadline := fs.String("deadline", "", "optional RFC3339 deadline")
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
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	created, err := svc.AssignTask(c.ctx, maestro.AssignTaskParams{
		TaskID: *taskID, Member: *member, Candidates: candidateList,
		Assign: task.Assign{
			Title: *title, Goal: *goal, ScopeOfWork: *scopeOfWork,
			Sensitivity:     task.Sensitivity(*sensitivity),
			SideEffectClass: task.SideEffectClass(*sideEffect),
			Deliverable:     *deliverable, Deadline: *deadline,
		},
	})
	if err != nil {
		return err
	}
	printTask(c, created)
	return nil
}

func (c *cliEnv) cmdTasks(args []string) error {
	fs := c.flags("tasks")
	dbPath := c.dbFlag(fs)
	state := fs.String("state", "", "only this state (available|assigned|running|awaiting_review|accepted|awaiting_assignment|stuck|outcome_unknown|outcome_resolved|cancelled)")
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

func (c *cliEnv) cmdTaskAcceptResult(args []string) error {
	fs := c.flags("task-accept-result")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	envelope := fs.String("envelope", "", "pending result envelope id (first accepted wins)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	updated, err := svc.RecordAcceptedResult(*taskID, *envelope, "maestro")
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
