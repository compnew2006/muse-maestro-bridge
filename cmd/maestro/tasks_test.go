package main

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// Task CLI: assign named + available, list/show, reassign, cancel,
// stuck check, and the never-auto-retry resolve gate surface.
func TestTaskCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	st, err := store.Open(c.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worker-a", "reviewer-a"} {
		role := protocol.RoleWorker
		if name == "reviewer-a" {
			role = protocol.RoleReviewer
		}
		id, err := protocol.GenerateIdentity(name, role)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RegisterMember(id.Public(), "skill-1", nil, "owner", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := st.ConfirmFingerprint(name, id.Fingerprint(), "owner", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	assign := func(extra ...string) string {
		args := []string{"task-assign", "--db", c.db, "--identity", c.ident,
			"--title", "Report", "--goal", "correct totals",
			"--scope-of-work", "read only", "--deliverable", "summary with evidence",
			"--classification-reason", "routine audit"}
		return c.mustRun(append(args, extra...)...)
	}
	out := assign("--task-id", "task-1", "--member", "worker-a")
	if !strings.Contains(out, "task-1 state=assigned") || !strings.Contains(out, "assignee=worker-a") {
		t.Fatalf("assign output: %s", out)
	}
	// Retry same ID + brief: same task, no error.
	out = assign("--task-id", "task-1", "--member", "worker-a")
	if !strings.Contains(out, "task-1 state=assigned") {
		t.Fatalf("assign retry output: %s", out)
	}
	// Available queue: both members were just seen, so it dispatches.
	out = assign("--task-id", "task-2", "--available", "--candidates", "worker-a,reviewer-a")
	if !strings.Contains(out, "task-2 state=assigned") {
		t.Fatalf("available assign output: %s", out)
	}
	out = c.mustRun("tasks", "--db", c.db)
	if !strings.Contains(out, "task-1") || !strings.Contains(out, "task-2") {
		t.Fatalf("tasks output: %s", out)
	}
	out = c.mustRun("task-show", "--db", c.db, "--task", "task-1")
	if !strings.Contains(out, "task-1 state=assigned") {
		t.Fatalf("task-show output: %s", out)
	}
	out = c.mustRun("task-reassign", "--db", c.db, "--identity", c.ident,
		"--task", "task-1", "--member", "reviewer-a", "--reason", "load balance")
	if !strings.Contains(out, "assignee=reviewer-a") || !strings.Contains(out, "attempt=2") {
		t.Fatalf("reassign output: %s", out)
	}
	out = c.mustRun("task-cancel", "--db", c.db, "--identity", c.ident,
		"--task", "task-2", "--reason", "no longer needed")
	if !strings.Contains(out, "state=cancelled") {
		t.Fatalf("cancel output: %s", out)
	}
	out = c.mustRun("task-check-stuck", "--db", c.db, "--identity", c.ident)
	if !strings.Contains(out, "no stuck tasks") {
		t.Fatalf("check-stuck output: %s", out)
	}
	out = c.mustRun("task-dispatch", "--db", c.db, "--identity", c.ident)
	if !strings.Contains(out, "dispatched 0") {
		t.Fatalf("dispatch output: %s", out)
	}
	// Resolve on a task whose outcome is not unknown is not accepted.
	if code := c.run("task-resolve", "--db", c.db, "--identity", c.ident,
		"--task", "task-1", "--resolution", "happened", "--reason", "x"); code == 0 {
		t.Fatal("resolve of non-unknown outcome accepted via CLI")
	}
	// Assign requires exactly one of --member/--available.
	if code := c.run("task-assign", "--db", c.db, "--identity", c.ident,
		"--title", "x", "--goal", "y", "--scope-of-work", "z", "--deliverable", "d"); code == 0 {
		t.Fatal("assign without member/available accepted via CLI")
	}
}

// ADR-0009: --allowed-effects="" is an explicit empty declaration
// and is not accepted, not silently widened to the default.
func TestTaskAssignExplicitEmptyAllowedEffectsRefused(t *testing.T) {
	c := newCLI(t)
	c.init()
	if code := c.run("task-assign", "--db", c.db, "--identity", c.ident,
		"--title", "x", "--goal", "y", "--scope-of-work", "z",
		"--deliverable", "d", "--classification-reason", "routine",
		"--member", "worker-a", "--allowed-effects", ""); code == 0 {
		t.Fatal("explicit empty --allowed-effects accepted via CLI")
	}
}

// Phase 3 CLI: owner freeze/unfreeze round-trip and listing.
func TestEffectsFreezeCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	out := c.mustRun("effects-freezes", "--db", c.db)
	if !strings.Contains(out, "no effect freezes") {
		t.Fatalf("freezes output = %s", out)
	}
	out = c.mustRun("effects-freeze", "--db", c.db, "--identity", c.ident,
		"--scope", "global", "--reason", "incident")
	if !strings.Contains(out, "effects frozen scope=global") {
		t.Fatalf("freeze output = %s", out)
	}
	out = c.mustRun("effects-freezes", "--db", c.db)
	if !strings.Contains(out, "frozen scope=global") || !strings.Contains(out, "incident") {
		t.Fatalf("freezes after freeze = %s", out)
	}
	if code := c.run("effects-freeze", "--db", c.db, "--identity", c.ident,
		"--scope", "member", "--subject", "nobody", "--reason", "hold"); code == 0 {
		t.Fatal("freeze of unknown member succeeded")
	}
	out = c.mustRun("effects-unfreeze", "--db", c.db, "--identity", c.ident,
		"--scope", "global", "--reason", "resolved")
	if !strings.Contains(out, "effects unfrozen scope=global") {
		t.Fatalf("unfreeze output = %s", out)
	}
	out = c.mustRun("effects-freezes", "--db", c.db)
	if !strings.Contains(out, "no effect freezes") {
		t.Fatalf("freezes after unfreeze = %s", out)
	}
}
