package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wakilmesh/internal/store"
)

// Task 13 CLI: update keygen/sign/verify round-trip, invite
// revocation, and operating limits show/set.
func TestHardeningCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	keyPath := filepath.Join(c.dir, "update-key.json")
	out := c.mustRun("update-keygen", "--update-key", keyPath)
	if !strings.Contains(out, "fingerprint:") {
		t.Fatalf("keygen output: %s", out)
	}
	info, err := os.Stat(keyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("update key permissions: %v %v", info, err)
	}
	if code := c.run("update-keygen", "--update-key", keyPath); code == 0 {
		t.Fatal("second keygen overwrote update key")
	}
	pubOut := c.mustRun("update-public", "--update-key", keyPath)
	pubFile := filepath.Join(c.dir, "update-public.json")
	if err := os.WriteFile(pubFile, []byte(pubOut), 0o644); err != nil {
		t.Fatal(err)
	}
	var fingerprint string
	for _, line := range strings.Split(c.stderr.String(), "\n") {
		if strings.HasPrefix(line, "fingerprint: ") {
			fingerprint = strings.TrimPrefix(line, "fingerprint: ")
		}
	}
	if fingerprint == "" {
		t.Fatalf("no fingerprint in stderr: %s", c.stderr.String())
	}
	skillFile := filepath.Join(c.dir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("skill 1.8"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestFile := filepath.Join(c.dir, "manifest.json")
	c.mustRun("update-sign", "--update-key", keyPath, "--kind", "skill",
		"--version", "muse-bridge/1.10.0", "--artifact", "SKILL.md="+skillFile,
		"--out", manifestFile)
	out = c.mustRun("update-verify", "--update-public-file", pubFile,
		"--update-fingerprint", fingerprint, "--manifest", manifestFile,
		"--current", "muse-bridge/1.7.0", "--artifact", "SKILL.md="+skillFile)
	if !strings.Contains(out, "update verified") {
		t.Fatalf("verify output: %s", out)
	}
	// Changed after signing artifact fails verification.
	if err := os.WriteFile(skillFile, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := c.run("update-verify", "--update-public-file", pubFile,
		"--update-fingerprint", fingerprint, "--manifest", manifestFile,
		"--artifact", "SKILL.md="+skillFile); code == 0 {
		t.Fatal("changed artifact verified")
	}

	// Limits show/set.
	out = c.mustRun("limits", "--db", c.db)
	if !strings.Contains(out, "max_members") {
		t.Fatalf("limits output: %s", out)
	}
	out = c.mustRun("limits", "--db", c.db, "--set", "--max-members", "4",
		"--max-active-tasks", "20")
	if !strings.Contains(out, `"max_members": 4`) || !strings.Contains(out, `"max_active_tasks": 20`) {
		t.Fatalf("limits set output: %s", out)
	}
	// Sequential partial --set seeds from the stored limits: a
	// later one-flag set must not reset the rest to defaults.
	out = c.mustRun("limits", "--db", c.db, "--set", "--max-members", "5")
	if !strings.Contains(out, `"max_members": 5`) ||
		!strings.Contains(out, `"max_active_tasks": 20`) ||
		!strings.Contains(out, `"max_queued_per_member": 1000`) {
		t.Fatalf("partial limits set reset stored values: %s", out)
	}
	out = c.mustRun("limits", "--db", c.db, "--set", "--max-active-projects", "7")
	if !strings.Contains(out, `"max_members": 5`) ||
		!strings.Contains(out, `"max_active_tasks": 20`) ||
		!strings.Contains(out, `"max_active_projects": 7`) {
		t.Fatalf("second partial limits set reset stored values: %s", out)
	}

	// Invite then revoke: revoked invite cannot join (store-level
	// drill covers redemption; here the CLI surface).
	out = c.mustRun("invite", "--db", c.db, "--member", "worker-a", "--role", "worker",
		"--reason", "launch")
	approvalID := approvalIDFrom(t, out)
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", approvalID, "--reason", "owner approved")
	c.mustRun("invite", "--db", c.db, "--approval", approvalID)
	out = c.mustRun("invite-revoke", "--db", c.db, "--member", "worker-a",
		"--reason", "suspected leak")
	if !strings.Contains(out, "revoked") {
		t.Fatalf("invite-revoke output: %s", out)
	}
	out = c.mustRun("invite-revoke", "--db", c.db, "--member", "worker-a",
		"--reason", "again")
	if !strings.Contains(out, "no live invite") {
		t.Fatalf("second invite-revoke output: %s", out)
	}
	// The CLI reason reaches the audit log, not just stdout.
	st, err := store.Open(c.db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	entries, err := st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Kind == "invite.revoked" && e.Subject == "worker-a" &&
			strings.Contains(e.Detail, `"reason":"suspected leak"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("invite.revoked audit entry with CLI reason missing")
	}
}
