package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

// Project CLI: create from a strict spec (only roots activate),
// list/show roll-up, checkpoint, resume, cancel; a cyclic or
// malformed spec is refused whole.
func TestProjectCLI(t *testing.T) {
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

	assign := func(title string) string {
		return `{"title":"` + title + `","goal":"g","scope_of_work":"bounded",` +
			`"sensitivity":"normal","classification_reason":"routine",` +
			`"sensitive_actions":[],"side_effect_class":"repeatable",` +
			`"deliverable":"result with evidence"}`
	}
	spec := `{"project_id":"proj-1","title":"Chain","goal":"ship","steps":[` +
		`{"step_id":"a","member":"worker-a","depends_on":[],"assign":` + assign("Step a") + `},` +
		`{"step_id":"b","member":"worker-a","depends_on":["a"],"assign":` + assign("Step b") + `}` +
		`]}`
	specPath := filepath.Join(c.dir, "project.json")
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	out := c.mustRun("project-create", "--db", c.db, "--identity", c.ident,
		"--spec", specPath)
	if !strings.Contains(out, "proj-1 state=active accepted=0/2") ||
		!strings.Contains(out, "step a state=started") ||
		!strings.Contains(out, "step b state=pending") ||
		!strings.Contains(out, "checkpoint seq=1 kind=created") {
		t.Fatalf("project-create output:\n%s", out)
	}
	// Retry with the same spec: same project, no duplicate.
	out = c.mustRun("project-create", "--db", c.db, "--identity", c.ident,
		"--spec", specPath)
	if !strings.Contains(out, "proj-1 state=active") {
		t.Fatalf("project-create retry output:\n%s", out)
	}
	out = c.mustRun("projects", "--db", c.db)
	if !strings.Contains(out, "proj-1") || !strings.Contains(out, "percent=0") {
		t.Fatalf("projects output:\n%s", out)
	}
	out = c.mustRun("project-checkpoint", "--db", c.db, "--identity", c.ident,
		"--project", "proj-1", "--detail", "owner asked")
	if !strings.Contains(out, "kind=manual accepted=0/2") {
		t.Fatalf("project-checkpoint output:\n%s", out)
	}
	out = c.mustRun("project-resume", "--db", c.db, "--identity", c.ident,
		"--project", "proj-1")
	if !strings.Contains(out, "proj-1 state=active") ||
		strings.Contains(out, "started step=") {
		t.Fatalf("project-resume output:\n%s", out)
	}
	out = c.mustRun("project-show", "--db", c.db, "--project", "proj-1")
	if !strings.Contains(out, "step b state=pending") ||
		!strings.Contains(out, "kind=manual") {
		t.Fatalf("project-show output:\n%s", out)
	}
	// Cyclic spec refused whole.
	cyclic := strings.Replace(spec, `"depends_on":[]`, `"depends_on":["b"]`, 1)
	cyclic = strings.Replace(cyclic, `"project_id":"proj-1"`, `"project_id":"proj-cycle"`, 1)
	if err := os.WriteFile(specPath, []byte(cyclic), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.run("project-create", "--db", c.db, "--identity", c.ident,
		"--spec", specPath); code == 0 {
		t.Fatal("cyclic project accepted via CLI")
	}
	// Unknown spec field refused (strict shape).
	if err := os.WriteFile(specPath,
		[]byte(strings.Replace(spec, `"goal":"ship"`, `"goal":"ship","surprise":true`, 1)),
		0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.run("project-create", "--db", c.db, "--identity", c.ident,
		"--spec", specPath); code == 0 {
		t.Fatal("spec with unknown field accepted via CLI")
	}
	out = c.mustRun("project-cancel", "--db", c.db, "--identity", c.ident,
		"--project", "proj-1", "--reason", "no longer needed")
	if !strings.Contains(out, "proj-1 state=cancelled") ||
		!strings.Contains(out, "kind=cancelled") {
		t.Fatalf("project-cancel output:\n%s", out)
	}
	// The in-flight step task was cancelled through its record.
	out = c.mustRun("task-show", "--db", c.db, "--task", "proj-1:a")
	if !strings.Contains(out, "state=cancelled") {
		t.Fatalf("step task after project cancel:\n%s", out)
	}
}
