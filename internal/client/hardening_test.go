package client_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/update"
)

// Task 13 client hardening: pinned update key, signed-update
// verification with downgrade replay protection, sane limit bounds.

func TestUpdateKeyPinVerifyAndDowngradeReplay(t *testing.T) {
	key, err := update.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := update.GenerateKey()
	f := newFixture(t, func(opts *client.InitOptions) {
		opts.SkillVersion = "muse-bridge/1.7.0"
		opts.UpdatePublic = key.Public()
		opts.UpdateFingerprint = key.Public().Fingerprint()
	})
	status, err := f.client.Status()
	if err != nil || status.UpdateFingerprint != key.Public().Fingerprint() {
		t.Fatalf("status update pin=%q err=%v", status.UpdateFingerprint, err)
	}
	files := map[string][]byte{"SKILL.md": []byte("skill 1.8")}
	m, err := update.NewManifest("skill", "muse-bridge/1.8.0", files, t0, t0.Add(24*time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	m, err = update.Sign(key, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.client.VerifyUpdate(m, files); err != nil {
		t.Fatalf("signed update rejected: %v", err)
	}
	// Replay of an older signed manifest is a downgrade even if
	// the announced skill version was never bumped locally.
	oldFiles := map[string][]byte{"SKILL.md": []byte("skill 1.7")}
	old, _ := update.NewManifest("skill", "muse-bridge/1.7.0", oldFiles, t0, t0.Add(24*time.Hour), false)
	old, _ = update.Sign(key, old)
	if err := f.client.VerifyUpdate(old, oldFiles); !errors.Is(err, update.ErrDowngrade) {
		t.Fatalf("downgrade replay err=%v", err)
	}
	// Unknown-source signer never verifies.
	foreign, _ := update.NewManifest("skill", "muse-bridge/1.10.0", files, t0, t0.Add(24*time.Hour), false)
	foreign, _ = update.Sign(other, foreign)
	if err := f.client.VerifyUpdate(foreign, files); !errors.Is(err, update.ErrPinMismatch) {
		t.Fatalf("foreign signer err=%v", err)
	}
	// Pin replacement requires explicit replace (owner prompt).
	if err := f.client.PinUpdateKey(other.Public(), other.Public().Fingerprint(), false); err == nil {
		t.Fatal("update pin replaced without explicit replace")
	}
	if err := f.client.PinUpdateKey(other.Public(), other.Public().Fingerprint(), true); err != nil {
		t.Fatalf("explicit pin replace: %v", err)
	}
}

func TestInitRejectsUpdatePinMismatchNoFiles(t *testing.T) {
	dir := t.TempDir()
	maestro := mustIdentity(t, "maestro", protocol.RoleMaestro)
	key, _ := update.GenerateKey()
	other, _ := update.GenerateKey()
	_, err := client.Init(client.InitOptions{
		DBPath: filepath.Join(dir, "client.db"), IdentityPath: filepath.Join(dir, "identity.json"),
		TokenPath: filepath.Join(dir, "mailbox.token"), Member: "worker-a", Role: protocol.RoleWorker,
		SkillVersion: protocol.CurrentSkillVersion, MailboxURL: "https://mailbox.example.invalid",
		Maestro: maestro.Public(), MaestroFingerprint: maestro.Fingerprint(),
		UpdatePublic: key.Public(), UpdateFingerprint: other.Public().Fingerprint(),
	})
	if err == nil {
		t.Fatal("update pin mismatch accepted at init")
	}
	for _, name := range []string{"client.db", "identity.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind after rejected init", name)
		}
	}
}

func TestConfigLimitBounds(t *testing.T) {
	f := newFixture(t, nil)
	tooBig := 100000
	if err := f.client.UpdateConfig(client.ConfigUpdate{MaxPending: &tooBig}); err == nil {
		t.Fatal("unbounded max_pending accepted")
	}
	tooMany := 1000
	if err := f.client.UpdateConfig(client.ConfigUpdate{MaxConcurrent: &tooMany}); err == nil {
		t.Fatal("unbounded max_concurrent accepted")
	}
}
