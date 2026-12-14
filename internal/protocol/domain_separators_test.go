package protocol

import (
	"encoding/hex"
	"testing"
)

// Golden vectors pinning the cryptographic domain separators.
//
// The project was renamed Muse–Muse Bridge -> WakilMesh on
// 2026-12-14, but the domain-separator strings
// ("muse-maestro-bridge/…/v1") are wire/persisted format, not
// branding: identity fingerprints the owner confirmed, sealed
// envelopes, invite hashes, audit-chain links, and signed update
// manifests all hash over them. Renaming them breaks every live
// member on upgrade (identity files stop loading, pinned
// fingerprints change, queued mail becomes undecryptable). They
// stay as a deliberate compatibility item, like the
// ~/.muse-bridge state path and the mailbox name. If a future
// rename sweep touches them, these vectors fail.
func TestDomainSeparatorGoldenVectors(t *testing.T) {
	signing := make([]byte, 32)
	encryption := make([]byte, 32)
	for i := range signing {
		signing[i] = byte(i)
		encryption[i] = byte(32 + i)
	}
	pub := PublicIdentity{
		Member:              "golden",
		Role:                RoleWorker,
		SigningPublicKey:    signing,
		EncryptionPublicKey: encryption,
	}
	fp, err := pub.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	const wantFP = "A80A-0953-81DB-D5DD-A10A-FBAC-2C62-42AD-5BA5-9852-7715-35C7-51EB-78F6-29C2-587D"
	if fp != wantFP {
		t.Fatalf("fingerprint=%s want %s (domain separator changed?)", fp, wantFP)
	}
	gotInvite := hex.EncodeToString(HashInviteSecret("golden-secret"))
	const wantInvite = "bbcf06ab9bede5aeb25a6e23afa8c7e4bb8bbb886a4a00ba8dc459b1ea19512a"
	if gotInvite != wantInvite {
		t.Fatalf("invite hash=%s want %s (domain separator changed?)", gotInvite, wantInvite)
	}
}
