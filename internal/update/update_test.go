package update

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func signedManifest(t *testing.T, key *Key, version string, rollback bool) (Manifest, map[string][]byte) {
	t.Helper()
	files := map[string][]byte{"SKILL.md": []byte("skill " + version), "client": []byte("binary " + version)}
	m, err := NewManifest("skill", version, files, t0, t0.Add(24*time.Hour), rollback)
	if err != nil {
		t.Fatal(err)
	}
	m, err = Sign(key, m)
	if err != nil {
		t.Fatal(err)
	}
	return m, files
}

func TestSignedUpdateVerifyPinAndTamper(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := GenerateKey()
	m, files := signedManifest(t, key, "muse-bridge/1.8.0", false)
	if err := Verify(key.Public(), key.Public().Fingerprint(), m, "muse-bridge/1.7.0", files, t0); err != nil {
		t.Fatalf("valid update rejected: %v", err)
	}
	if err := Verify(other.Public(), key.Public().Fingerprint(), m, "muse-bridge/1.7.0", files, t0); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("wrong key err=%v want pin mismatch", err)
	}
	if err := Verify(key.Public(), other.Public().Fingerprint(), m, "muse-bridge/1.7.0", files, t0); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("wrong pin err=%v want pin mismatch", err)
	}
	files["SKILL.md"] = []byte("tampered")
	if err := Verify(key.Public(), key.Public().Fingerprint(), m, "muse-bridge/1.7.0", files, t0); !errors.Is(err, ErrArtifactMismatch) {
		t.Fatalf("tampered artifact err=%v", err)
	}
	m2, files2 := signedManifest(t, key, "muse-bridge/1.8.0", false)
	m2.Artifacts[0].Size++
	if err := Verify(key.Public(), key.Public().Fingerprint(), m2, "muse-bridge/1.7.0", files2, t0); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered manifest err=%v", err)
	}
}

func TestDowngradeOnlySignedRollbackAndExpiry(t *testing.T) {
	key, _ := GenerateKey()
	down, files := signedManifest(t, key, "muse-bridge/1.7.0", false)
	if err := Verify(key.Public(), key.Public().Fingerprint(), down, "muse-bridge/1.8.0", files, t0); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("downgrade err=%v", err)
	}
	rollback, files := signedManifest(t, key, "muse-bridge/1.7.0", true)
	if err := Verify(key.Public(), key.Public().Fingerprint(), rollback, "muse-bridge/1.8.0", files, t0); err != nil {
		t.Fatalf("signed rollback rejected: %v", err)
	}
	if err := Verify(key.Public(), key.Public().Fingerprint(), rollback, "muse-bridge/1.8.0", files, t0.Add(25*time.Hour)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired err=%v", err)
	}
}

func TestKeyExportImportAndManifestStrictDecode(t *testing.T) {
	key, _ := GenerateKey()
	raw, err := key.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("maestro")) {
		t.Fatal("update key export unexpectedly tied to maestro identity")
	}
	loaded, err := ImportPrivate(raw)
	if err != nil || loaded.Public().Fingerprint() != key.Public().Fingerprint() {
		t.Fatalf("import: %v", err)
	}
	m, _ := signedManifest(t, key, "1.8.0", false)
	encoded, err := EncodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeManifest(append(encoded, []byte(` {}`)...)); err == nil {
		t.Fatal("trailing manifest data accepted")
	}
	if _, err := DecodeManifest([]byte(`{"version":"1.8.0","unknown":1}`)); err == nil {
		t.Fatal("unknown manifest field accepted")
	}
}

// Even a validly signed manifest is not accepted when it names no
// artifacts or never expires, and an unparseable installed
// version fails closed instead of skipping the downgrade check.
func TestVerifyRejectsEmptyNoExpiryAndUnparseableCurrent(t *testing.T) {
	key, _ := GenerateKey()
	pub, fp := key.Public(), key.Public().Fingerprint()

	empty, err := Sign(key, Manifest{
		Version: "muse-bridge/1.8.0", Kind: "skill",
		IssuedAt: t0, ExpiresAt: t0.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, fp, empty, "muse-bridge/1.7.0", map[string][]byte{}, t0); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("empty-artifact manifest err=%v want ErrInvalidManifest", err)
	}

	files := map[string][]byte{"SKILL.md": []byte("skill")}
	if _, err := NewManifest("skill", "muse-bridge/1.8.0", files, t0, time.Time{}, false); err == nil {
		t.Fatal("NewManifest accepted zero expiry")
	}
	m, err := NewManifest("skill", "muse-bridge/1.8.0", files, t0, t0.Add(24*time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	m.ExpiresAt = time.Time{}
	m, err = Sign(key, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, fp, m, "muse-bridge/1.7.0", files, t0); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("no-expiry manifest err=%v want ErrInvalidManifest", err)
	}

	forward, forwardFiles := signedManifest(t, key, "muse-bridge/1.8.0", false)
	for _, current := range []string{"garbage", "muse-bridge/latest", "1.8"} {
		if err := Verify(pub, fp, forward, current, forwardFiles, t0); !errors.Is(err, ErrDowngrade) {
			t.Fatalf("unparseable current %q err=%v want ErrDowngrade (fail closed)", current, err)
		}
	}
	// Fresh install (no current) still passes, and a signed
	// rollback — the authorized downgrade path — is not blocked
	// by an unparseable current version.
	if err := Verify(pub, fp, forward, "", forwardFiles, t0); err != nil {
		t.Fatalf("fresh install rejected: %v", err)
	}
	rollback, rollbackFiles := signedManifest(t, key, "muse-bridge/1.7.0", true)
	if err := Verify(pub, fp, rollback, "garbage", rollbackFiles, t0); err != nil {
		t.Fatalf("signed rollback with unparseable current rejected: %v", err)
	}
}

// Rename transition: a wakilmesh manifest verifies over a legacy
// muse-bridge current version, and replaying the legacy version
// after the wakilmesh floor is a downgrade.
func TestSignedUpdateCrossesRename(t *testing.T) {
	key, _ := GenerateKey()
	m, files := signedManifest(t, key, "wakilmesh/1.11.0", false)
	if err := Verify(key.Public(), key.Public().Fingerprint(), m, "muse-bridge/1.10.0", files, t0); err != nil {
		t.Fatalf("cross-rename update rejected: %v", err)
	}
	replay, replayFiles := signedManifest(t, key, "muse-bridge/1.10.0", false)
	if err := Verify(key.Public(), key.Public().Fingerprint(), replay, "wakilmesh/1.11.0", replayFiles, t0); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("legacy replay err=%v want downgrade", err)
	}
	transitional, transFiles := signedManifest(t, key, "muse-bridge/1.11.0", false)
	if err := Verify(key.Public(), key.Public().Fingerprint(), transitional, "muse-bridge/1.10.0", transFiles, t0); err != nil {
		t.Fatalf("transitional manifest rejected: %v", err)
	}
}

// The broadcast gate verifies the published manifest without
// artifact files; a forged manifest with a copied fingerprint
// and a junk signature must fail there, not at the member.
func TestVerifyManifestRejectsForged(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	m, _ := signedManifest(t, key, "wakilmesh/1.24.0", false)
	if err := VerifyManifest(key.Public(), key.Public().Fingerprint(), m, t0); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	forged := m
	forged.Signature = []byte{1}
	if err := VerifyManifest(key.Public(), key.Public().Fingerprint(), forged, t0); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("forged err=%v want bad signature", err)
	}
	empty := m
	empty.Artifacts = []Artifact{{Name: "SKILL.md", SHA256: "", Size: 0}}
	if err := VerifyManifest(key.Public(), key.Public().Fingerprint(), empty, t0); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("empty artifact err=%v want invalid manifest", err)
	}
}
