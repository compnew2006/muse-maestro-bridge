package protocol

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestIdentityKeysSeparateAndFingerprintCoversBoth(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	pub := alice.Public()
	if len(pub.SigningPublicKey) != ed25519.PublicKeySize {
		t.Fatalf("signing key len = %d", len(pub.SigningPublicKey))
	}
	if len(pub.EncryptionPublicKey) != 32 {
		t.Fatalf("encryption key len = %d", len(pub.EncryptionPublicKey))
	}
	if bytes.Equal(pub.SigningPublicKey, pub.EncryptionPublicKey) {
		t.Fatal("signing and encryption keys must be separate")
	}
	fp, err := pub.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if fp != alice.Fingerprint() {
		t.Fatalf("fingerprint mismatch %q vs %q", fp, alice.Fingerprint())
	}
	if !strings.Contains(fp, "-") || len(strings.ReplaceAll(fp, "-", "")) != 64 {
		t.Fatalf("fingerprint format = %q, want grouped 64 hex", fp)
	}

	changedSigning := pub
	changedSigning.SigningPublicKey = append([]byte(nil), pub.SigningPublicKey...)
	changedSigning.SigningPublicKey[0] ^= 0xff
	if fp2, _ := changedSigning.Fingerprint(); fp2 == fp {
		t.Fatal("fingerprint ignores signing key")
	}
	changedEncryption := pub
	changedEncryption.EncryptionPublicKey = append([]byte(nil), pub.EncryptionPublicKey...)
	changedEncryption.EncryptionPublicKey[0] ^= 0xff
	if fp2, _ := changedEncryption.Fingerprint(); fp2 == fp {
		t.Fatal("fingerprint ignores encryption key")
	}
	renamed := pub
	renamed.Member = "alice-2"
	if fp2, _ := renamed.Fingerprint(); fp2 == fp {
		t.Fatal("fingerprint ignores member binding")
	}

	wire, err := json.Marshal(pub)
	if err != nil {
		t.Fatal(err)
	}
	var decoded PublicIdentity
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if fp2, err := decoded.Fingerprint(); err != nil || fp2 != fp {
		t.Fatalf("public round trip fingerprint = %q, %v", fp2, err)
	}
}

func TestIdentityPrivateExportImportRoundTrip(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleReviewer)
	exported, err := alice.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := ImportIdentity(exported)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Member() != "alice" || restored.Role() != RoleReviewer ||
		restored.Fingerprint() != alice.Fingerprint() {
		t.Fatalf("restored identity mismatch: %s %s %s", restored.Member(), restored.Role(), restored.Fingerprint())
	}
	// Restored identity can sign and decrypt as the original.
	maestro := mustIdentity(t, "maestro", RoleMaestro)
	env := mustEnvelope(t, "maestro", "alice", MessageTaskAssign, `{"job":1}`)
	if err := env.Seal(maestro, alice.Public()); err != nil {
		t.Fatal(err)
	}
	plain, err := env.OpenPayload(restored)
	if err != nil || string(plain) != `{"job":1}` {
		t.Fatalf("restored decrypt = %q, %v", plain, err)
	}
	if _, err := ImportIdentity([]byte(`{"v":99}`)); err == nil {
		t.Fatal("ImportIdentity accepted bad version")
	}
	tampered := bytes.Replace(exported, []byte(`"alice"`), []byte(`"mallory"`), 1)
	if _, err := ImportIdentity(tampered); err == nil {
		t.Fatal("ImportIdentity accepted member/key mismatch")
	}
}

func TestGenerateIdentityRejectsBadMemberAndRole(t *testing.T) {
	if _, err := GenerateIdentity("", RoleWorker); err == nil {
		t.Fatal("empty member accepted")
	}
	if _, err := GenerateIdentity("alice", Role("owner")); err == nil {
		t.Fatal("owner role accepted: owner is not a bridge member")
	}
}

func TestAnnounceIsSelfSignedWithFingerprint(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	env, err := NewAnnounceEnvelope(alice, "maestro", "env-announce", "idem-announce", "skill-1.0.0", nil, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if env.Type != MessageMemberAnnounce || env.From != "alice" {
		t.Fatalf("announce envelope = %+v", env)
	}
	payload, err := ParseAnnounce(env)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Identity.Member != "alice" || payload.SkillVersion != "skill-1.0.0" ||
		payload.Fingerprint != alice.Fingerprint() {
		t.Fatalf("announce payload = %+v", payload)
	}

	tampered := env
	tampered.Payload = bytes.Replace(env.Payload, []byte("skill-1.0.0"), []byte("skill-9.9.9"), 1)
	if _, err := ParseAnnounce(tampered); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered announce err = %v, want ErrBadSignature", err)
	}
	notAnnounce := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	if err := notAnnounce.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAnnounce(notAnnounce); err == nil {
		t.Fatal("heartbeat parsed as announce")
	}
}

func TestRegistryConfirmationDuplicateAndRevoke(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	impostor := mustIdentity(t, "alice", RoleWorker)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	if reg.IsConfirmed("alice") {
		t.Fatal("new member confirmed before owner fingerprint check")
	}
	if err := reg.ConfirmFingerprint("alice", impostor.Fingerprint()); err == nil {
		t.Fatal("wrong fingerprint confirmed")
	}
	if err := reg.ConfirmFingerprint("alice", alice.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	if !reg.IsConfirmed("alice") {
		t.Fatal("member not confirmed after fingerprint match")
	}
	// Same identity re-registering is idempotent; different keys under
	// the same name are a silent-replacement attempt and must fail.
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatalf("re-register same: %v", err)
	}
	if err := reg.Register(impostor.Public()); err == nil {
		t.Fatal("different keys registered under existing member")
	}
	if got, ok := reg.Lookup("alice"); !ok || got.Member != "alice" {
		t.Fatalf("Lookup = %+v, %v", got, ok)
	}
	if !reg.Revoke("alice") || !reg.IsRevoked("alice") || reg.IsConfirmed("alice") {
		t.Fatal("revoke state wrong")
	}
	if err := reg.Register(alice.Public()); err == nil {
		t.Fatal("revoked identity re-registered without new invite flow")
	}
}

func TestRotationSignedByOldKeyAndRegistryApplies(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	if err := reg.ConfirmFingerprint("alice", alice.Fingerprint()); err != nil {
		t.Fatal(err)
	}

	rotated, stmt, err := RotateIdentity(alice, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Member() != "alice" || rotated.Fingerprint() == alice.Fingerprint() {
		t.Fatal("rotation did not produce a new identity for same member")
	}
	if err := VerifyRotation(alice.Public(), stmt); err != nil {
		t.Fatalf("VerifyRotation: %v", err)
	}
	other := mustIdentity(t, "other", RoleWorker)
	if err := VerifyRotation(other.Public(), stmt); err == nil {
		t.Fatal("rotation verified against wrong old identity")
	}
	tampered := stmt
	tampered.Identity = other.Public()
	tampered.Identity.Member = "alice"
	if err := VerifyRotation(alice.Public(), tampered); err == nil {
		t.Fatal("tampered rotation verified")
	}

	if err := reg.ApplyRotation(stmt); err != nil {
		t.Fatalf("ApplyRotation: %v", err)
	}
	if reg.IsConfirmed("alice") {
		t.Fatal("rotated identity confirmed without owner re-check")
	}
	recv := NewReceiver(reg)
	oldEnv := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	oldEnv.ID, oldEnv.IdempotencyKey = "env-old", "idem-old"
	if err := oldEnv.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, err := recv.Accept(oldEnv); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("old-key envelope err = %v, want ErrBadSignature", err)
	}
	newEnv := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	newEnv.ID, newEnv.IdempotencyKey = "env-new", "idem-new"
	if err := newEnv.Sign(rotated); err != nil {
		t.Fatal(err)
	}
	if dup, err := recv.Accept(newEnv); err != nil || dup {
		t.Fatalf("new-key Accept = %v, %v", dup, err)
	}
}

// Regression (PR #6 review): a worker holding its own old signing key
// must not rotate itself into the maestro role. The statement below is
// validly signed by the old key; only the role differs, so rejection
// must come from the role-preservation rule, not the signature.
func TestRotationCannotChangeRole(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	if err := reg.ConfirmFingerprint("alice", alice.Fingerprint()); err != nil {
		t.Fatal(err)
	}

	for _, role := range []Role{RoleMaestro, RoleReviewer} {
		escalated := mustIdentity(t, "alice", role)
		stmt := RotationStatement{
			Member:              "alice",
			PreviousFingerprint: alice.Fingerprint(),
			Identity:            escalated.Public(),
			Fingerprint:         escalated.Fingerprint(),
			IssuedAt:            testTime,
		}
		stmt.Signature = ed25519.Sign(alice.signingKey, stmt.canonical())
		if err := VerifyRotation(alice.Public(), stmt); err == nil {
			t.Fatalf("VerifyRotation accepted worker -> %s rotation", role)
		}
		if err := reg.ApplyRotation(stmt); err == nil {
			t.Fatalf("ApplyRotation accepted worker -> %s rotation", role)
		}
		got, ok := reg.Lookup("alice")
		if !ok || got.Role != RoleWorker {
			t.Fatalf("registry role after rejected rotation = %q, %v; want worker", got.Role, ok)
		}
		// The escalated keys must not gain owner.override authority.
		recv := NewReceiver(reg)
		override := mustEnvelope(t, "alice", "bob", MessageOwnerOverride, `{"stop":true}`)
		if err := override.Sign(escalated); err != nil {
			t.Fatal(err)
		}
		if _, err := recv.Accept(override); err == nil {
			t.Fatalf("owner.override accepted from worker rotated to %s", role)
		}
	}
}

// Regression (PR #6 review): the identity fingerprint deliberately
// excludes the role, so export/import integrity must cover it some
// other way; editing only the role in an exported identity must fail.
func TestImportIdentityRejectsRoleTamper(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleReviewer)
	exported, err := alice.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(exported, []byte(`"role":"reviewer"`), []byte(`"role":"maestro"`), 1)
	if bytes.Equal(tampered, exported) {
		t.Fatal("role field not found in export; test is not exercising tamper")
	}
	if _, err := ImportIdentity(tampered); err == nil {
		t.Fatal("ImportIdentity accepted role tampered reviewer -> maestro")
	}
}

func TestParseAnnounceRejectsTrailingData(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	for _, trailing := range []string{` {}`, `}`, ` garbage`} {
		env, err := NewAnnounceEnvelope(alice, "maestro", "env-announce", "idem-announce", "skill-1", nil, testTime)
		if err != nil {
			t.Fatal(err)
		}
		env.Payload = append(env.Payload, trailing...)
		// Re-sign so rejection must come from the parser, not the
		// signature check.
		if err := env.Sign(alice); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseAnnounce(env); err == nil {
			t.Fatalf("ParseAnnounce accepted trailing data %q after JSON payload", trailing)
		}
	}
}

func TestJoinClaimMustMatchAnnouncement(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	env, err := NewAnnounceEnvelope(alice, "maestro", "env-join", "idem-join", "skill-1", nil, testTime)
	if err != nil {
		t.Fatal(err)
	}
	announce, err := ParseAnnounce(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateJoinClaim(InviteClaim{Member: "alice", Role: RoleWorker}, announce); err != nil {
		t.Fatalf("matching claim: %v", err)
	}
	if err := ValidateJoinClaim(InviteClaim{Member: "bob", Role: RoleWorker}, announce); err == nil {
		t.Fatal("member-mismatched claim accepted")
	}
	if err := ValidateJoinClaim(InviteClaim{Member: "alice", Role: RoleReviewer}, announce); err == nil {
		t.Fatal("role-mismatched claim accepted")
	}
}

func TestWorkerSignedOwnerOverrideRefused(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	maestro := mustIdentity(t, "maestro", RoleMaestro)
	reg := NewRegistry()
	for _, id := range []*Identity{alice, maestro} {
		if err := reg.Register(id.Public()); err != nil {
			t.Fatal(err)
		}
	}
	recv := NewReceiver(reg)
	forged := mustEnvelope(t, "alice", "bob", MessageOwnerOverride, `{"stop":true}`)
	if err := forged.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, err := recv.Accept(forged); err == nil {
		t.Fatal("worker-signed owner.override accepted")
	}
	relayed := mustEnvelope(t, "maestro", "alice", MessageOwnerOverride, `{"stop":true}`)
	if err := relayed.Sign(maestro); err != nil {
		t.Fatal(err)
	}
	if dup, err := recv.Accept(relayed); err != nil || dup {
		t.Fatalf("maestro-relayed override = %v, %v", dup, err)
	}
}

func TestFingerprintIgnoresRoleAndConfirmNormalizesPaste(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	reassigned := alice.Public()
	reassigned.Role = RoleReviewer
	fpWorker, err := alice.Public().Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	fpReviewer, err := reassigned.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if fpWorker != fpReviewer {
		t.Fatal("role reassignment changed the identity fingerprint")
	}
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	pasted := strings.ToLower(strings.ReplaceAll(fpWorker, "-", " "))
	if err := reg.ConfirmFingerprint("alice", pasted); err != nil {
		t.Fatalf("confirm with pasted variant: %v", err)
	}
}

func TestIdempotencyEnvelopeIDDerivation(t *testing.T) {
	maestro := mustIdentity(t, "maestro", RoleMaestro)
	other := mustIdentity(t, "maestro", RoleMaestro)
	derive := func(id *Identity, key string, payload []byte) string {
		return id.IdempotencyEnvelopeID("worker-a", MessageTaskAssign,
			"task-1", ScopePairwise, key, payload)
	}
	base := derive(maestro, "assign-task-1", []byte(`{"work":"x"}`))
	if again := derive(maestro, "assign-task-1", []byte(`{"work":"x"}`)); again != base {
		t.Fatalf("same key+content derived %q then %q", base, again)
	}
	if changed := derive(maestro, "assign-task-1", []byte(`{"work":"y"}`)); changed == base {
		t.Fatal("different payload derived the same envelope ID")
	}
	if changed := derive(maestro, "assign-task-2", []byte(`{"work":"x"}`)); changed == base {
		t.Fatal("different key derived the same envelope ID")
	}
	// Keyed by the signing key: another identity with the same
	// member name derives a different ID, so the travelling ID is
	// not a guessable plain hash of the sealed payload.
	if changed := derive(other, "assign-task-1", []byte(`{"work":"x"}`)); changed == base {
		t.Fatal("different signing key derived the same envelope ID")
	}
	if !validName(base) {
		t.Fatalf("derived ID %q is not a valid envelope ID", base)
	}
}

func TestIdentityRenamedKeepsKeysChangesFingerprint(t *testing.T) {
	id, err := GenerateIdentity("worker-a", RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := id.Renamed("worker-b")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Member() != "worker-b" || renamed.Role() != RoleWorker {
		t.Fatalf("renamed = %s/%s", renamed.Member(), renamed.Role())
	}
	if string(renamed.Public().SigningPublicKey) != string(id.Public().SigningPublicKey) ||
		string(renamed.Public().EncryptionPublicKey) != string(id.Public().EncryptionPublicKey) {
		t.Fatal("keys changed on rename")
	}
	if renamed.Fingerprint() == id.Fingerprint() {
		t.Fatal("fingerprint must change: it covers the name")
	}
	exported, err := renamed.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	imported, err := ImportIdentity(exported)
	if err != nil || imported.Member() != "worker-b" ||
		imported.Fingerprint() != renamed.Fingerprint() {
		t.Fatalf("imported renamed identity: %v", err)
	}
	if _, err := id.Renamed("Bad Name"); err == nil {
		t.Fatal("invalid rename accepted")
	}
}
