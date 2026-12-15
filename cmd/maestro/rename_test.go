package main

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// Repair: --approval executes exactly the approved rename/release;
// a --member/--to that disagrees is not accepted, never an override.
func TestRenameApprovalNameMismatchRefused(t *testing.T) {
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
	now := time.Now().UTC()
	if _, err := st.RegisterMember(worker.Public(), "wakilmesh/1.14.0", nil, "owner", now); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("worker-a", worker.Fingerprint(), "owner", now); err != nil {
		t.Fatal(err)
	}
	st.Close()

	out := c.mustRun("rename", "--db", c.db, "--member", "worker-a",
		"--to", "worker-b", "--reason", "owner order")
	approvalID := approvalIDFrom(t, out)
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", approvalID, "--reason", "approved")
	if code := c.run("rename", "--db", c.db, "--approval", approvalID,
		"--member", "worker-a", "--to", "worker-z"); code == 0 {
		t.Fatal("rename --approval with mismatched --to executed")
	}
	if code := c.run("rename", "--db", c.db, "--approval", approvalID,
		"--member", "reviewer-a"); code == 0 {
		t.Fatal("rename --approval with mismatched --member executed")
	}
	out = c.mustRun("rename", "--db", c.db, "--approval", approvalID,
		"--member", "worker-a", "--to", "worker-b")
	if !strings.Contains(out, "renamed worker-a -> worker-b") {
		t.Fatalf("rename output: %s", out)
	}

	out = c.mustRun("rename-release", "--db", c.db, "--member", "worker-a",
		"--reason", "second account joins")
	releaseID := approvalIDFrom(t, out)
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", releaseID, "--reason", "approved")
	if code := c.run("rename-release", "--db", c.db, "--approval", releaseID,
		"--member", "worker-b"); code == 0 {
		t.Fatal("rename-release --approval with mismatched --member executed")
	}
	out = c.mustRun("rename-release", "--db", c.db, "--approval", releaseID,
		"--member", "worker-a")
	if !strings.Contains(out, "released worker-a") {
		t.Fatalf("release output: %s", out)
	}
}
