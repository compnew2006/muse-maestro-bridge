package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

type cli struct {
	t      *testing.T
	dir    string
	db     string
	ident  string
	env    map[string]string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := t.TempDir()
	return &cli{
		t: t, dir: dir,
		db:    filepath.Join(dir, "maestro.db"),
		ident: filepath.Join(dir, "maestro-identity.json"),
		env:   map[string]string{},
	}
}

func (c *cli) run(args ...string) int {
	c.stdout.Reset()
	c.stderr.Reset()
	return runContext(context.Background(), args, &c.stdout, &c.stderr,
		func(key string) string { return c.env[key] })
}

func (c *cli) mustRun(args ...string) string {
	c.t.Helper()
	if code := c.run(args...); code != 0 {
		c.t.Fatalf("%v: exit %d stderr=%s", args, code, c.stderr.String())
	}
	return c.stdout.String()
}

func approvalIDFrom(t *testing.T, out string) string {
	t.Helper()
	for _, field := range strings.Fields(out) {
		field = strings.Trim(field, ".,;")
		if strings.HasPrefix(field, "appr-") {
			return field
		}
	}
	t.Fatalf("no approval id in output: %s", out)
	return ""
}

func (c *cli) init() string {
	return c.mustRun("init", "--db", c.db, "--identity", c.ident)
}

func TestInitInviteMembersAnchorAuditVerify(t *testing.T) {
	c := newCLI(t)
	out := c.init()
	if !strings.Contains(out, "fingerprint:") {
		t.Fatalf("init output lacks fingerprint: %s", out)
	}
	info, err := os.Stat(c.ident)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("identity file permissions: %v %v", info, err)
	}
	// Init keeps the existing file instead of overwriting an existing identity.
	if code := c.run("init", "--db", c.db, "--identity", c.ident); code == 0 {
		t.Fatal("second init overwrote identity")
	}
	out = c.mustRun("invite", "--db", c.db, "--member", "worker-a", "--role", "worker",
		"--reason", "new worker joins")
	if !strings.Contains(out, "waits for owner approval") {
		t.Fatalf("invite issued without owner gate: %s", out)
	}
	approvalID := approvalIDFrom(t, out)
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", approvalID, "--reason", "owner approved invite")
	out = c.mustRun("invite", "--db", c.db, "--approval", approvalID)
	var secret string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "invite: ") {
			secret = strings.TrimSpace(strings.TrimPrefix(line, "invite: "))
		}
	}
	if secret == "" {
		t.Fatalf("invite output lacks secret line: %s", out)
	}
	raw, err := os.ReadFile(c.db)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("invite secret rests in the database")
	}
	out = c.mustRun("members", "--db", c.db)
	if !strings.Contains(out, "maestro") || !strings.Contains(out, "confirmed") {
		t.Fatalf("members output: %s", out)
	}
	out = c.mustRun("anchor", "--db", c.db)
	if !strings.Contains(out, `"seq"`) || !strings.Contains(out, `"hash"`) {
		t.Fatalf("anchor output: %s", out)
	}
	c.mustRun("audit-verify", "--db", c.db)
	if code := c.run("audit-verify", "--db", c.db,
		"--anchor", "1:"+strings.Repeat("0", 64)); code == 0 {
		t.Fatal("wrong anchor verified via CLI")
	}
}

func TestRoleRevokeQueueAlertsRetention(t *testing.T) {
	c := newCLI(t)
	c.init()
	// Register a worker directly in the store (join flow is covered
	// in internal/maestro tests).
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
	st.Close()

	if code := c.run("confirm", "--db", c.db, "--member", "worker-a",
		"--fingerprint", "AAAA-BBBB"); code == 0 {
		t.Fatal("wrong fingerprint confirmed via CLI")
	}
	c.mustRun("confirm", "--db", c.db, "--member", "worker-a",
		"--fingerprint", worker.Fingerprint())
	out := c.mustRun("role", "--db", c.db, "--member", "worker-a",
		"--role", "reviewer", "--reason", "review load")
	if !strings.Contains(out, "waits for owner approval") {
		t.Fatalf("role changed without owner gate: %s", out)
	}
	approvalID := approvalIDFrom(t, out)
	out = c.mustRun("members", "--db", c.db)
	if strings.Contains(out, "worker-a role=reviewer") {
		t.Fatalf("role moved before approval: %s", out)
	}
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", approvalID, "--reason", "owner approved role")
	c.mustRun("role", "--db", c.db, "--approval", approvalID)
	out = c.mustRun("members", "--db", c.db)
	if !strings.Contains(out, "worker-a") || !strings.Contains(out, "reviewer") {
		t.Fatalf("members after role change: %s", out)
	}
	// Send without a mailbox configured: durably queued, visible.
	out = c.mustRun("send", "--db", c.db, "--identity", c.ident,
		"--to", "worker-a", "--type", "escalate", "--task", "task-1",
		"--payload", `{"kind":"notice","detail":"x"}`, "--idempotency-key", "cli-task-1")
	if !strings.Contains(out, "queued") {
		t.Fatalf("send output: %s", out)
	}
	// Resend with the same key and content: duplicate, no second copy.
	out = c.mustRun("send", "--db", c.db, "--identity", c.ident,
		"--to", "worker-a", "--type", "escalate", "--task", "task-1",
		"--payload", `{"kind":"notice","detail":"x"}`, "--idempotency-key", "cli-task-1")
	if !strings.Contains(out, "duplicate") || !strings.Contains(out, "no second copy") {
		t.Fatalf("resend output: %s", out)
	}
	// Same key with different content is not accepted.
	if code := c.run("send", "--db", c.db, "--identity", c.ident,
		"--to", "worker-a", "--type", "escalate", "--task", "task-1",
		"--payload", `{"kind":"notice","detail":"y"}`, "--idempotency-key", "cli-task-1"); code == 0 {
		t.Fatal("same idempotency key with different payload accepted via CLI")
	}
	out = c.mustRun("queue", "--db", c.db, "--member", "worker-a")
	if strings.Count(out, "escalate") != 1 {
		t.Fatalf("queue output after resend/conflict, want exactly one copy: %s", out)
	}
	out = c.mustRun("alerts", "--db", c.db)
	if !strings.Contains(out, "no open alerts") {
		t.Fatalf("alerts output: %s", out)
	}
	out = c.mustRun("retention", "--db", c.db)
	if !strings.Contains(out, "waits for owner approval") {
		t.Fatalf("manual retention ran without owner gate: %s", out)
	}
	retentionApproval := approvalIDFrom(t, out)
	c.mustRun("owner-approve", "--db", c.db, "--identity", c.ident,
		"--approval", retentionApproval, "--reason", "owner approved retention")
	out = c.mustRun("retention", "--db", c.db, "--approval", retentionApproval)
	if !strings.Contains(out, "deleted 0") {
		t.Fatalf("zero retention output: %s", out)
	}
	c.mustRun("revoke", "--db", c.db, "--member", "worker-a", "--reason", "test done")
	out = c.mustRun("members", "--db", c.db)
	if !strings.Contains(out, "revoked") {
		t.Fatalf("members after revoke: %s", out)
	}
}

func TestBackupRestoreCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	backup := filepath.Join(c.dir, "backup.db")
	out := c.mustRun("backup", "--db", c.db, "--out", backup)
	if !strings.Contains(out, "sha256") {
		t.Fatalf("backup output: %s", out)
	}
	dest := filepath.Join(c.dir, "restored")
	out = c.mustRun("restore", "--backup", backup, "--dest-dir", dest)
	if !strings.Contains(out, "restored") {
		t.Fatalf("restore output: %s", out)
	}
	c.mustRun("audit-verify", "--db", filepath.Join(dest, "maestro.db"))
	if code := c.run("restore", "--backup", backup, "--dest-dir", dest); code == 0 {
		t.Fatal("restore overwrote existing database via CLI")
	}
}

func TestPollRequiresMailboxAndUsageErrors(t *testing.T) {
	c := newCLI(t)
	c.init()
	if code := c.run("poll", "--db", c.db, "--identity", c.ident); code == 0 {
		t.Fatal("poll without mailbox succeeded")
	}
	if code := c.run("nonsense"); code != 2 {
		t.Fatalf("unknown command exit=%d want 2", code)
	}
	if code := c.run(); code != 2 {
		t.Fatalf("no command exit=%d want 2", code)
	}
}

func TestInitAndInviteRejectMailboxIncompatibleNames(t *testing.T) {
	c := newCLI(t)
	if code := c.run("init", "--db", c.db, "--identity", c.ident, "--name", "Worker_A"); code == 0 {
		t.Fatal("init accepted a mailbox-incompatible maestro name")
	}
	// Rejected before any side effect: no orphan identity or database.
	if _, err := os.Stat(c.ident); !os.IsNotExist(err) {
		t.Fatalf("identity file created for rejected init: %v", err)
	}
	if _, err := os.Stat(c.db); !os.IsNotExist(err) {
		t.Fatalf("database created for rejected init: %v", err)
	}
	c.init()
	if code := c.run("invite", "--db", c.db, "--member", "Worker_A", "--role", "worker",
		"--reason", "join"); code == 0 {
		t.Fatal("invite accepted a mailbox-incompatible member name")
	}
	c.mustRun("invite", "--db", c.db, "--member", "worker-a", "--role", "worker",
		"--reason", "join")
}

func TestPublicIdentityExportForClientInstall(t *testing.T) {
	c := newCLI(t)
	c.init()
	out := c.mustRun("public-identity", "--identity", c.ident)
	var pub protocol.PublicIdentity
	if err := json.Unmarshal([]byte(out), &pub); err != nil {
		t.Fatalf("public-identity output is not identity JSON: %v\n%s", err, out)
	}
	if pub.Member != "maestro" || pub.Role != protocol.RoleMaestro {
		t.Fatalf("public identity: %+v", pub)
	}
	fp, err := pub.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.stderr.String(), fp) {
		t.Fatalf("fingerprint not surfaced for pinning: stderr=%s", c.stderr.String())
	}
	if strings.Contains(out, "private") {
		t.Fatal("public identity export mentions private material")
	}
}
