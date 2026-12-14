package client_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/client"
	"wakilmesh/internal/protocol"
)

// Client rename: same keys, token file untouched, announce under
// the new name, and mail sealed to the previous name still opens
// when the relay delivers it to the new mailbox name.
func TestClientRenameAnnouncesAndOpensOldNameMail(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	oldPub := f.workerPublic()
	tokenBefore, err := os.ReadFile(filepath.Join(f.dir, "mailbox.token"))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate the D1 mailbox rename: the same token now
	// resolves to worker-b (token hash row moved, token itself
	// unchanged).
	f.mailbox.mu.Lock()
	for token, member := range f.mailbox.tokens {
		if member == "worker-a" {
			f.mailbox.tokens[token] = "worker-b"
		}
	}
	f.mailbox.mu.Unlock()

	if _, _, err := f.client.Rename("somebody-else", "worker-b"); err == nil {
		t.Fatal("rename with wrong expected name accepted")
	}
	oldFP, newFP, err := f.client.Rename("worker-a", "worker-b")
	if err != nil {
		t.Fatal(err)
	}
	if oldFP == newFP || f.client.Member() != "worker-b" ||
		f.client.PreviousMember() != "worker-a" {
		t.Fatalf("member=%s previous=%s oldFP=%s newFP=%s",
			f.client.Member(), f.client.PreviousMember(), oldFP, newFP)
	}
	newPub := f.workerPublic()
	if newPub.Member != "worker-b" ||
		string(newPub.SigningPublicKey) != string(oldPub.SigningPublicKey) ||
		string(newPub.EncryptionPublicKey) != string(oldPub.EncryptionPublicKey) {
		t.Fatalf("keys moved: old %+v new %+v", oldPub, newPub)
	}
	tokenAfter, err := os.ReadFile(filepath.Join(f.dir, "mailbox.token"))
	if err != nil || string(tokenAfter) != string(tokenBefore) {
		t.Fatalf("token file changed: err=%v", err)
	}
	status, err := f.client.Status()
	if err != nil || status.Member != "worker-b" || status.PreviousMember != "worker-a" ||
		!status.Joined {
		t.Fatalf("status = %+v err=%v", status, err)
	}

	// Announce goes out under the new name with the new
	// fingerprint.
	if err := f.client.Announce(context.Background()); err != nil {
		t.Fatal(err)
	}
	announces := f.mailbox.envelopesFor(t, "maestro")
	found := false
	for _, env := range announces {
		if env.Type != protocol.MessageMemberAnnounce || env.Encrypted {
			continue
		}
		payload, err := protocol.ParseAnnounce(env)
		if err != nil {
			t.Fatal(err)
		}
		if env.From == "worker-b" && payload.Fingerprint == newFP {
			found = true
		}
	}
	if !found {
		t.Fatal("no announce under worker-b with the new fingerprint")
	}

	// Mail sealed to worker-a before the rename, forwarded by
	// the maestro to the worker-b mailbox row, still opens.
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "m-old-name", IdempotencyKey: "m-old-name", From: "maestro", To: "worker-a",
		Type: protocol.MessageEscalate, Scope: protocol.ScopePairwise,
		Payload: []byte(`{"kind":"notice","detail":"queued before rename"}`), SentAt: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(f.maestro, oldPub); err != nil {
		t.Fatal(err)
	}
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	f.mailbox.insert("maestro.m-old-name", "maestro", "worker-b", string(wire))
	result, err := f.client.PollOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 1 {
		t.Fatalf("poll result = %+v, want old-name mail accepted", result)
	}
	item, ok := f.queueByID("m-old-name")
	if !ok || !strings.Contains(string(item.Payload), "queued before rename") {
		t.Fatalf("queued old-name mail = %+v ok=%v", item, ok)
	}
}

// A crash between the database move and the identity-file
// replace completes on the next Open instead of stranding the
// member with a mismatched pair.
func TestClientRenameInterruptedCompletesOnOpen(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	if _, _, err := f.client.Rename("worker-a", "worker-b"); err != nil {
		t.Fatal(err)
	}
	// Rewind the identity file to the old name (same keys), as a
	// crash before the replace would leave it.
	raw, err := os.ReadFile(filepath.Join(f.dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	identity, err := protocol.ImportIdentity(raw)
	if err != nil {
		t.Fatal(err)
	}
	oldIdentity, err := identity.Renamed("worker-a")
	if err != nil {
		t.Fatal(err)
	}
	exported, err := oldIdentity.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "identity.json"), exported, 0o600); err != nil {
		t.Fatal(err)
	}
	f.client.Close()

	reopened, err := client.Open(
		filepath.Join(f.dir, "client.db"), filepath.Join(f.dir, "identity.json"),
		client.Options{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Member() != "worker-b" || reopened.PreviousMember() != "worker-a" {
		t.Fatalf("reopened member=%s previous=%s", reopened.Member(), reopened.PreviousMember())
	}
	if pub := f.workerPublic(); pub.Member != "worker-b" {
		t.Fatalf("identity file member = %s, want worker-b", pub.Member)
	}
}

// Peer rename re-pins the same keys under the new name, gated on
// the new fingerprint from the owner channel.
func TestClientPeerRename(t *testing.T) {
	f := newFixture(t, nil)
	peer := mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	if err := f.client.AddPeer(peer.Public(), peer.Fingerprint(), false); err != nil {
		t.Fatal(err)
	}
	renamed, err := peer.Renamed("reviewer-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.client.RenamePeer("reviewer-a", "reviewer-b", peer.Fingerprint()); err == nil {
		t.Fatal("peer rename with the old fingerprint accepted")
	}
	if err := f.client.RenamePeer("reviewer-a", "reviewer-b", renamed.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	peers, err := f.client.Peers()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range peers {
		if p.Identity.Member == "reviewer-b" && p.Fingerprint == renamed.Fingerprint() {
			found = true
		}
		if p.Identity.Member == "reviewer-a" {
			t.Fatal("old peer pin still present")
		}
	}
	if !found {
		t.Fatalf("peers = %+v", peers)
	}
}
