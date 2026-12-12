package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestInviteRedeemOnceBoundToMemberAndRole(t *testing.T) {
	store := NewInviteStore()
	issued, err := store.Issue("alice", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if issued.Secret == "" || issued.Member != "alice" || issued.Role != RoleWorker ||
		!issued.ExpiresAt.Equal(testTime.Add(time.Hour)) {
		t.Fatalf("issued = %+v", issued)
	}
	if _, err := store.Redeem("wrong-secret", testTime); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("wrong secret err = %v, want ErrInviteInvalid", err)
	}
	claim, err := store.Redeem(issued.Secret, testTime.Add(time.Minute))
	if err != nil {
		t.Fatalf("Redeem after wrong attempt: %v", err)
	}
	if claim.Member != "alice" || claim.Role != RoleWorker {
		t.Fatalf("claim = %+v", claim)
	}
	if _, err := store.Redeem(issued.Secret, testTime.Add(2*time.Minute)); !errors.Is(err, ErrInviteUsed) {
		t.Fatalf("reuse err = %v, want ErrInviteUsed", err)
	}
}

func TestInviteExpiryRevokeAndReissue(t *testing.T) {
	store := NewInviteStore()
	alice, err := store.Issue("alice", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := store.Issue("bob", RoleReviewer, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Redeem(alice.Secret, testTime.Add(time.Hour)); !errors.Is(err, ErrInviteExpired) {
		t.Fatalf("at-expiry err = %v, want ErrInviteExpired", err)
	}
	// Revoking alice must not affect bob.
	if !store.Revoke("alice") {
		t.Fatal("Revoke(alice) = false")
	}
	if _, err := store.Redeem(bob.Secret, testTime.Add(time.Minute)); err != nil {
		t.Fatalf("bob redeem after alice revoke: %v", err)
	}

	// Reissuing for a member revokes the previous unconsumed invite.
	first, err := store.Issue("carol", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Issue("carol", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Redeem(first.Secret, testTime); !errors.Is(err, ErrInviteRevoked) {
		t.Fatalf("superseded invite err = %v, want ErrInviteRevoked", err)
	}
	if _, err := store.Redeem(second.Secret, testTime); err != nil {
		t.Fatalf("current invite redeem: %v", err)
	}
}

func TestInviteIssueValidation(t *testing.T) {
	store := NewInviteStore()
	for name, issue := range map[string]func() error{
		"empty member": func() error { _, err := store.Issue("", RoleWorker, time.Hour, testTime); return err },
		"bad role":     func() error { _, err := store.Issue("alice", Role("owner"), time.Hour, testTime); return err },
		"zero ttl":     func() error { _, err := store.Issue("alice", RoleWorker, 0, testTime); return err },
		"ttl too long": func() error {
			_, err := store.Issue("alice", RoleWorker, MaxInviteTTL+time.Second, testTime)
			return err
		},
	} {
		if err := issue(); err == nil {
			t.Errorf("%s: Issue succeeded, want error", name)
		}
	}
}

func TestInviteSnapshotStoresHashOnlyAndRestoresUsedState(t *testing.T) {
	store := NewInviteStore()
	issued, err := store.Issue("alice", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Redeem(issued.Secret, testTime); err != nil {
		t.Fatal(err)
	}
	snapshot := store.Snapshot()
	wire, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte(issued.Secret)) {
		t.Fatal("snapshot contains invite secret")
	}
	restored, err := RestoreInviteStore(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.Redeem(issued.Secret, testTime); !errors.Is(err, ErrInviteUsed) {
		t.Fatalf("restored reuse err = %v, want ErrInviteUsed", err)
	}
}

func TestConcurrentInviteRedeemExactlyOnce(t *testing.T) {
	store := NewInviteStore()
	issued, err := store.Issue("alice", RoleWorker, time.Hour, testTime)
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	successes := make(chan struct{}, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.Redeem(issued.Secret, testTime); err == nil {
				successes <- struct{}{}
			}
		}()
	}
	wg.Wait()
	close(successes)
	count := 0
	for range successes {
		count++
	}
	if count != 1 {
		t.Fatalf("successful redeems = %d, want exactly 1", count)
	}
}
