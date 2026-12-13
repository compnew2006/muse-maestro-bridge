package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"muse-maestro-bridge/internal/maestro"
	"muse-maestro-bridge/internal/store"
	"muse-maestro-bridge/internal/task"
)

// Project CLI (Task 11): the maestro agent's surface for long
// multi-step projects. Creation takes a strict JSON spec file —
// the DAG is data the maestro writes once, validated whole before
// anything is recorded:
//
//	{
//	  "project_id": "proj-1", "title": "...", "goal": "...",
//	  "steps": [
//	    {"step_id": "a", "member": "worker-a", "depends_on": [],
//	     "assign": {"title": "...", "goal": "...",
//	       "scope_of_work": "...", "sensitivity": "normal",
//	       "classification_reason": "...", "sensitive_actions": [],
//	       "side_effect_class": "repeatable",
//	       "deliverable": "..."}},
//	    {"step_id": "b", "candidates": ["worker-a"],
//	     "depends_on": ["a"], "assign": {...}}
//	  ]
//	}
//
// A step task is created only after every dependency is
// review-accepted; project-resume is the crash/absence recovery
// pass; project-show prints steps, checkpoints, and the roll-up.

type projectSpec struct {
	ProjectID string            `json:"project_id"`
	Title     string            `json:"title"`
	Goal      string            `json:"goal"`
	Steps     []projectStepSpec `json:"steps"`
}

type projectStepSpec struct {
	StepID     string      `json:"step_id"`
	Member     string      `json:"member,omitempty"`
	Candidates []string    `json:"candidates,omitempty"`
	DependsOn  []string    `json:"depends_on"`
	Assign     task.Assign `json:"assign"`
}

func printProject(c *cliEnv, detail store.ProjectDetail) {
	r := detail.Rollup
	fmt.Fprintf(c.stdout, "%s state=%s accepted=%d/%d percent=%d in_flight=%d ready=%d waiting=%d blocked=%d title=%q\n",
		detail.Project.ID, detail.Project.State, r.Accepted, r.Total,
		r.Percent, r.InFlight, r.Ready, r.Waiting, r.Blocked, detail.Project.Title)
	if len(r.BlockedSteps) > 0 {
		fmt.Fprintf(c.stdout, "blocked_steps=%s\n", strings.Join(r.BlockedSteps, ","))
	}
}

func printProjectDetail(c *cliEnv, detail store.ProjectDetail) {
	printProject(c, detail)
	fmt.Fprintf(c.stdout, "goal=%q created_by=%s created_at=%s\n",
		detail.Project.Goal, detail.Project.CreatedBy,
		detail.Project.CreatedAt.Format(time.RFC3339))
	if detail.Project.CancelledReason != "" {
		fmt.Fprintf(c.stdout, "cancelled_reason=%q\n", detail.Project.CancelledReason)
	}
	for _, step := range detail.Steps {
		fmt.Fprintf(c.stdout, "step %s state=%s task=%s task_state=%s assignee=%s depends_on=%s title=%q\n",
			step.StepID, step.State, step.TaskID, step.TaskState, step.Assignee,
			strings.Join(step.DependsOn, ","), step.Title)
	}
	for _, cp := range detail.Checkpoints {
		fmt.Fprintf(c.stdout, "checkpoint seq=%d kind=%s step=%s accepted=%d/%d actor=%s at=%s",
			cp.Seq, cp.Kind, cp.StepID, cp.AcceptedCount, cp.TotalCount,
			cp.Actor, cp.CreatedAt.Format(time.RFC3339))
		if cp.Detail != "" {
			fmt.Fprintf(c.stdout, " detail=%q", cp.Detail)
		}
		fmt.Fprintln(c.stdout)
	}
}

func (c *cliEnv) cmdProjectCreate(args []string) error {
	fs := c.flags("project-create")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	specPath := fs.String("spec", "", "project spec JSON file (strict; see skill §13)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *specPath == "" {
		return fmt.Errorf("--spec is required")
	}
	raw, err := os.ReadFile(*specPath)
	if err != nil {
		return err
	}
	var spec projectSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return fmt.Errorf("project spec: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("project spec: trailing data after JSON")
	}
	params := maestro.CreateProjectParams{
		ProjectID: spec.ProjectID, Title: spec.Title, Goal: spec.Goal,
	}
	for _, step := range spec.Steps {
		params.Steps = append(params.Steps, maestro.ProjectStepParams{
			StepID: step.StepID, Member: step.Member,
			Candidates: step.Candidates, DependsOn: step.DependsOn,
			Assign: step.Assign,
		})
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	detail, err := svc.CreateProject(c.ctx, params)
	if err != nil {
		return err
	}
	printProjectDetail(c, detail)
	return nil
}

func (c *cliEnv) cmdProjects(args []string) error {
	fs := c.flags("projects")
	dbPath := c.dbFlag(fs)
	state := fs.String("state", "", "only this state (active|completed|cancelled)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	projects, err := st.ListProjects(store.ProjectState(*state))
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		fmt.Fprintln(c.stdout, "no projects")
		return nil
	}
	for _, detail := range projects {
		printProject(c, detail)
	}
	return nil
}

func (c *cliEnv) cmdProjectShow(args []string) error {
	fs := c.flags("project-show")
	dbPath := c.dbFlag(fs)
	projectID := fs.String("project", "", "project id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	detail, found, err := st.GetProject(*projectID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("project %q not found", *projectID)
	}
	printProjectDetail(c, detail)
	return nil
}

func (c *cliEnv) cmdProjectResume(args []string) error {
	fs := c.flags("project-resume")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	projectID := fs.String("project", "", "one project id (default: all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	var results []store.ReconcileResult
	if *projectID != "" {
		result, err := svc.ResumeProject(c.ctx, *projectID)
		if err != nil {
			return err
		}
		results = []store.ReconcileResult{result}
	} else {
		results, err = svc.ResumeProjects(c.ctx)
		if err != nil {
			return err
		}
	}
	if len(results) == 0 {
		fmt.Fprintln(c.stdout, "no projects to resume")
		return nil
	}
	for _, result := range results {
		printProject(c, result.Detail)
		if len(result.NewlyAccepted) > 0 {
			fmt.Fprintf(c.stdout, "newly_accepted=%s\n",
				strings.Join(result.NewlyAccepted, ","))
		}
		for _, step := range result.Started {
			fmt.Fprintf(c.stdout, "started step=%s task=%s\n", step.StepID, step.TaskID)
		}
	}
	return nil
}

func (c *cliEnv) cmdProjectCheckpoint(args []string) error {
	fs := c.flags("project-checkpoint")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	projectID := fs.String("project", "", "project id")
	detailText := fs.String("detail", "", "checkpoint detail (required, recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	cp, err := svc.CheckpointProject(*projectID, *detailText)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "checkpoint project=%s seq=%d kind=%s accepted=%d/%d detail=%q\n",
		*projectID, cp.Seq, cp.Kind, cp.AcceptedCount, cp.TotalCount, cp.Detail)
	return nil
}

func (c *cliEnv) cmdProjectCancel(args []string) error {
	fs := c.flags("project-cancel")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	projectID := fs.String("project", "", "project id")
	reason := fs.String("reason", "", "cancel reason (required, recorded)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	detail, err := svc.CancelProject(c.ctx, *projectID, *reason)
	if err != nil {
		return err
	}
	printProjectDetail(c, detail)
	return nil
}
