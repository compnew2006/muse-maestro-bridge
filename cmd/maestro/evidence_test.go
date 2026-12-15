package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// Evidence CLI (ADR-0012): export is 0600, does not accept overwrite, and
// is audited; purge waits for the owner gate and executes once.
func TestEvidenceExportAndPurgeCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	st, err := store.Open(c.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := protocol.GenerateIdentity("worker-a", protocol.RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterMember(worker.Public(), "skill-1", nil, "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("worker-a", worker.Fingerprint(), "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	st.Close()
	c.mustRun("task-assign", "--db", c.db, "--identity", c.ident,
		"--task-id", "task-1", "--member", "worker-a",
		"--title", "Report", "--goal", "correct totals",
		"--scope-of-work", "read only", "--deliverable", "summary with evidence",
		"--classification-reason", "routine audit")

	// Purge of a non-terminal task does not accept.
	if code := c.run("evidence-purge", "--db", c.db, "--task", "task-1",
		"--reason", "too early"); code == 0 {
		t.Fatal("purge of assigned task accepted")
	}

	outPath := filepath.Join(c.dir, "exports", "task-1.json")
	out := c.mustRun("evidence-export", "--db", c.db, "--identity", c.ident,
		"--task", "task-1", "--out", outPath)
	if !strings.Contains(out, "exported task task-1") || !strings.Contains(out, "sha256=") {
		t.Fatalf("export output: %s", out)
	}
	info, err := os.Stat(outPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("export permissions: %v %v", info, err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil || !strings.Contains(string(raw), `"correct totals"`) {
		t.Fatalf("export content: %v %s", err, raw)
	}
	// Keeps the existing file instead of overwriting.
	if code := c.run("evidence-export", "--db", c.db, "--identity", c.ident,
		"--task", "task-1", "--out", outPath); code == 0 {
		t.Fatal("export overwrote an existing file")
	}

	// Cancel, then purge through the owner gate.
	c.mustRun("task-cancel", "--db", c.db, "--identity", c.ident,
		"--task", "task-1", "--reason", "owner cancelled")
	out = c.mustRun("evidence-purge", "--db", c.db, "--task", "task-1",
		"--reason", "owner asked to delete content")
	if !strings.Contains(out, "waits for owner approval") {
		t.Fatalf("purge ran without owner gate: %s", out)
	}
	approvalID := approvalIDFrom(t, out)
	if code := c.run("evidence-purge", "--db", c.db, "--approval", approvalID); code == 0 {
		t.Fatal("purge executed on pending approval")
	}
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", approvalID, "--reason", "owner approved purge")
	out = c.mustRun("evidence-purge", "--db", c.db, "--approval", approvalID)
	if !strings.Contains(out, "purged task task-1 evidence") ||
		!strings.Contains(out, "envelope_digest=") {
		t.Fatalf("purge output: %s", out)
	}
	if code := c.run("evidence-purge", "--db", c.db, "--approval", approvalID); code == 0 {
		t.Fatal("purge approval spent twice")
	}
	// Brief content is gone from the record; audit chain intact.
	out = c.mustRun("task-show", "--db", c.db, "--task", "task-1")
	if strings.Contains(out, "correct totals") {
		t.Fatalf("brief content survived purge in task-show: %s", out)
	}
	c.mustRun("audit-verify", "--db", c.db)
}
