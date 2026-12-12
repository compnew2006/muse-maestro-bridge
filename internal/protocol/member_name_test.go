package protocol

import (
	"strings"
	"testing"
	"time"
)

// Member names double as mailbox member names, so they must fit the
// mailbox shape: lowercase letters, digits, and hyphens, 1..64
// bytes, starting with a letter or digit. A name outside that shape
// can register but can never receive relayed mail.
func TestValidMemberNameMailboxShape(t *testing.T) {
	for _, name := range []string{"maestro", "worker-a", "member-b", "a", "w0-1", strings.Repeat("a", 64)} {
		if !ValidMemberName(name) {
			t.Errorf("ValidMemberName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"", "Worker-A", "worker_a", "worker.a", "-worker", "worker a",
		"worker:a", strings.Repeat("a", 65),
	} {
		if ValidMemberName(name) {
			t.Errorf("ValidMemberName(%q) = true, want false", name)
		}
	}
}

func TestMemberNameEnforcedAtIdentityInviteAndEnvelope(t *testing.T) {
	if _, err := GenerateIdentity("Worker_A", RoleWorker); err == nil {
		t.Fatal("identity generated with mailbox-incompatible name")
	}
	invites := NewInviteStore()
	if _, err := invites.Issue("Worker_A", RoleWorker, time.Hour, time.Now()); err == nil {
		t.Fatal("invite issued for mailbox-incompatible name")
	}
	// Envelope IDs keep the wider shape (task:1 is a valid ID); the
	// sender/recipient member names do not.
	env, err := NewEnvelope(EnvelopeParams{
		ID: "task:1", IdempotencyKey: "task:1", From: "worker-a", To: "reviewer-a",
		Type: MessageTaskResult, TaskID: "task:1", Scope: ScopePairwise,
		Payload: []byte("x"), SentAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("envelope with id task:1 rejected: %v", err)
	}
	if env.ID != "task:1" {
		t.Fatalf("envelope id changed: %q", env.ID)
	}
	if _, err := NewEnvelope(EnvelopeParams{
		ID: "m-1", IdempotencyKey: "m-1", From: "Worker_A", To: "reviewer-a",
		Type: MessageTaskResult, TaskID: "task-1", Scope: ScopePairwise,
		Payload: []byte("x"), SentAt: time.Now(),
	}); err == nil {
		t.Fatal("envelope from mailbox-incompatible member accepted")
	}
	if _, err := NewEnvelope(EnvelopeParams{
		ID: "m-1", IdempotencyKey: "m-1", From: "worker-a", To: "Reviewer_A",
		Type: MessageTaskResult, TaskID: "task-1", Scope: ScopePairwise,
		Payload: []byte("x"), SentAt: time.Now(),
	}); err == nil {
		t.Fatal("envelope to mailbox-incompatible member accepted")
	}
}
