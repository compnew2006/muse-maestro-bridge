package main

import (
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

func TestPresenceAndChatOpenCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	// Register a worker directly on the roster (join flow is
	// covered elsewhere); presence must show it with thresholds.
	st, err := store.Open(c.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := protocol.GenerateIdentity("worker-a", protocol.RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.RegisterMember(worker.Public(), protocol.CurrentSkillVersion, nil, "owner", now); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("worker-a", worker.Fingerprint(), "owner", now); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchHeartbeat("worker-a", protocol.CurrentSkillVersion, now); err != nil {
		t.Fatal(err)
	}
	st.Close()

	out := c.mustRun("presence", "--db", c.db)
	for _, want := range []string{
		"presence thresholds:", "present = seen within 15m0s",
		"worker-a presence=present role=worker confirmed",
		"last_heartbeat=", "last_announce=never", "running_tasks=none",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("presence output lacks %q:\n%s", want, out)
		}
	}

	out = c.mustRun("chat-open", "--db", c.db, "--identity", c.ident,
		"--member", "worker-a", "--topic", "PrintFlow pricing",
		"--purpose", "verify the 9 formulas", "--task", "task-1",
		"--idempotency-key", "chat-cli-1")
	if !strings.Contains(out, "chat.open to worker-a") {
		t.Fatalf("chat-open output: %s", out)
	}
	out = c.mustRun("chat-open", "--db", c.db, "--identity", c.ident,
		"--member", "worker-a", "--topic", "PrintFlow pricing",
		"--purpose", "verify the 9 formulas", "--task", "task-1",
		"--idempotency-key", "chat-cli-1")
	if !strings.Contains(out, "duplicate") {
		t.Fatalf("chat-open retry output: %s", out)
	}
	if code := c.run("chat-open", "--db", c.db, "--identity", c.ident,
		"--member", "worker-a", "--topic", "t"); code == 0 {
		t.Fatal("chat-open without purpose accepted")
	}
	if code := c.run("chat-open", "--db", c.db, "--identity", c.ident,
		"--member", "nobody", "--topic", "t", "--purpose", "p"); code == 0 {
		t.Fatal("chat-open to unknown member accepted")
	}
}
